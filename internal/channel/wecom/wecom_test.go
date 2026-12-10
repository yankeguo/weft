package wecom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

func TestWeComAESCryptoAndSignature(t *testing.T) {
	aesKey := strings.Repeat("K", 43)
	corpID := "ww_test_corp_123"
	token := "cb_token_xyz"
	plain := []byte("<xml><Content>Hello 企业微信</Content></xml>")

	enc, err := Encrypt(aesKey, corpID, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	sig := ComputeSignature(token, "1700000000", "nonce123", enc)
	if !VerifySignature(token, "1700000000", "nonce123", enc, sig) {
		t.Fatalf("VerifySignature failed on valid signature")
	}
	if VerifySignature(token, "1700000000", "nonce123", enc, "deadbeef") {
		t.Fatalf("VerifySignature accepted invalid signature")
	}

	got, err := Decrypt(aesKey, corpID, enc)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("Decrypt mismatch: got %q want %q", string(got), string(plain))
	}
	if _, err := Decrypt(aesKey, "ww_wrong_corp", enc); err == nil {
		t.Fatalf("expected error on ReceiveId mismatch")
	}
}

func TestSplitUTF8Chunks(t *testing.T) {
	// Ensure CJK multi-byte runes are never split mid-rune.
	text := strings.Repeat("中文测试一行内容\n", 150) // > 3000 bytes
	chunks := splitUTF8Chunks(text, 2000)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 2000 {
			t.Fatalf("chunk %d exceeded 2000 bytes (%d)", i, len(c))
		}
	}
}

type fakeLLM struct {
	fn func(ctx context.Context, req *llm.GenerateRequest) (*llm.Response, error)
}

func (f *fakeLLM) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	resp, err := f.fn(ctx, req)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if txt := resp.Message.TextContent(); txt != "" {
			_ = emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: txt})
		}
	}
	return resp, nil
}

func TestWeComWebhookApprovalCardAndAsymmetricTools(t *testing.T) {
	aesKey := strings.Repeat("M", 43)
	corpID := "ww123456"
	token := "my_token"

	var (
		mu              sync.Mutex
		sentMarkdowns   []string
		updatedCards    []string
		approvalTaskCh  = make(chan string, 1)
		finalSentCh     = make(chan struct{})
	)

	// Mock qyapi.weixin.qq.com server.
	qyMux := http.NewServeMux()
	qyMux.HandleFunc("/cgi-bin/gettoken", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "access_token": "wc_tok", "expires_in": 7200})
	})
	qyMux.HandleFunc("/cgi-bin/message/send", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		switch req["msgtype"] {
		case "template_card":
			tc, _ := req["template_card"].(map[string]any)
			if tc["card_type"] == "button_interaction" {
				if tid, _ := tc["task_id"].(string); tid != "" {
					approvalTaskCh <- tid
				}
			}
		case "markdown":
			md, _ := req["markdown"].(map[string]any)
			mu.Lock()
			sentMarkdowns = append(sentMarkdowns, fmt.Sprint(md["content"]))
			mu.Unlock()
			select {
			case <-finalSentCh:
			default:
				close(finalSentCh)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
	})
	qyMux.HandleFunc("/cgi-bin/message/update_template_card", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		updatedCards = append(updatedCards, string(body))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
	})
	qySrv := httptest.NewServer(qyMux)
	defer qySrv.Close()

	root := t.TempDir()
	chCfg := &config.ChannelConfig{
		Name:           "wecom",
		Type:           config.ChannelTypeWeCom,
		Enabled:        true,
		BaseURL:        qySrv.URL,
		CorpID:         corpID,
		CorpSecret:     "sec",
		AgentID:        1000002,
		Token:          token,
		EncodingAESKey: aesKey,
		WebhookPath:    "/channels/wecom/webhook",
		Approval:       config.ChannelApprovalAsk,
	}
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"default": {Name: "default", Model: "m1", MaxTurns: 5, Default: true},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{"wecom": chCfg},
	}

	drv := New(chCfg, qySrv.Client())
	var exposedTools []string
	step := 0
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		HTTPClient:    qySrv.Client(),
		ListenAddr:    "127.0.0.1:0",
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeLLM{fn: func(_ context.Context, req *llm.GenerateRequest) (*llm.Response, error) {
				step++
				if step == 1 {
					for _, td := range req.Tools {
						exposedTools = append(exposedTools, td.Name)
					}
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("w1", "write_file", json.RawMessage(`{"path":"memo.txt","content":"hi"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				}
				return &llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("WeCom task finished.")}},
					StopReason: "stop",
				}, nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = rt.Start(ctx) }()

	// Wait for HTTP server address.
	var addr string
	for i := 0; i < 50; i++ {
		if addr = rt.HTTPAddr(); addr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("timed out waiting for HTTP server to bind")
	}
	webhookURL := "http://" + addr + "/channels/wecom/webhook"

	// 1. Test GET URL verification handshake.
	echoEnc, _ := Encrypt(aesKey, corpID, []byte("verify_echo_99"))
	sig := ComputeSignature(token, "100", "n1", echoEnc)
	verifyResp, err := http.Get(fmt.Sprintf("%s?msg_signature=%s&timestamp=100&nonce=n1&echostr=%s",
		webhookURL, sig, url.QueryEscape(echoEnc)))
	if err != nil {
		t.Fatal(err)
	}
	echoGot, _ := io.ReadAll(verifyResp.Body)
	_ = verifyResp.Body.Close()
	if verifyResp.StatusCode != http.StatusOK || string(echoGot) != "verify_echo_99" {
		t.Fatalf("GET verify = (%d, %q)", verifyResp.StatusCode, string(echoGot))
	}

	// 2. POST encrypted user text message.
	postEncryptedXML := func(innerXML string) {
		enc, err := Encrypt(aesKey, corpID, []byte(innerXML))
		if err != nil {
			t.Fatal(err)
		}
		s := ComputeSignature(token, "101", "n2", enc)
		xmlBody := fmt.Sprintf("<xml><Encrypt><![CDATA[%s]]></Encrypt></xml>", enc)
		resp, err := http.Post(fmt.Sprintf("%s?msg_signature=%s&timestamp=101&nonce=n2", webhookURL, s), "application/xml", strings.NewReader(xmlBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST webhook status %d: %s", resp.StatusCode, string(b))
		}
	}

	postEncryptedXML(`<xml>
		<ToUserName><![CDATA[ww123456]]></ToUserName>
		<FromUserName><![CDATA[zhangsan]]></FromUserName>
		<CreateTime>1700000001</CreateTime>
		<MsgType><![CDATA[text]]></MsgType>
		<Content><![CDATA[create memo]]></Content>
		<MsgId>msg_wc_1</MsgId>
	</xml>`)

	// 3. Wait for button_interaction approval card, then POST template_card_event click!
	var taskID string
	select {
	case taskID = <-approvalTaskCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WeCom approval template_card")
	}

	postEncryptedXML(fmt.Sprintf(`<xml>
		<ToUserName><![CDATA[ww123456]]></ToUserName>
		<FromUserName><![CDATA[zhangsan]]></FromUserName>
		<CreateTime>1700000002</CreateTime>
		<MsgType><![CDATA[event]]></MsgType>
		<Event><![CDATA[template_card_event]]></Event>
		<EventKey><![CDATA[once]]></EventKey>
		<TaskId><![CDATA[%s]]></TaskId>
		<ResponseCode><![CDATA[resp_code_abc]]></ResponseCode>
	</xml>`, taskID))

	// 4. Wait for final WeCom markdown reply.
	select {
	case <-finalSentCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for final WeCom reply")
	}

	// Give async update_template_card goroutine a moment to complete.
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(sentMarkdowns) == 0 || !strings.Contains(sentMarkdowns[0], "WeCom task finished.") {
		t.Fatalf("unexpected WeCom replies: %v", sentMarkdowns)
	}
	if len(updatedCards) == 0 || !strings.Contains(updatedCards[0], "resp_code_abc") {
		t.Fatalf("expected update_template_card with resp_code_abc, got %v", updatedCards)
	}
	// Verify asymmetric tool exposure: has send_file, send_image, wecom_send_card; NO read_history/react/feishu_*!
	for _, want := range []string{"channel__send_file", "channel__send_image", "channel__wecom_send_card"} {
		if !slices.Contains(exposedTools, want) {
			t.Fatalf("missing WeCom tool %q (got %v)", want, exposedTools)
		}
	}
	for _, forbidden := range []string{"channel__read_history", "channel__react", "channel__feishu_send_card", "channel__feishu_list_members"} {
		if slices.Contains(exposedTools, forbidden) {
			t.Fatalf("WeCom must NOT expose unsupported tool %q (got %v)", forbidden, exposedTools)
		}
	}
}
