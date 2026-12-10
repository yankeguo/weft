package wecom

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

func TestWeComMediaAESCrypto(t *testing.T) {
	// 43-char unpadded Base64 AES-256 key (same format WeCom uses).
	aesKey := strings.Repeat("Q", 43)
	plain := []byte("hello encrypted wecom file content 企业微信")

	enc, err := EncryptMedia(aesKey, plain)
	if err != nil {
		t.Fatalf("EncryptMedia: %v", err)
	}
	got, err := DecryptMedia(aesKey, enc)
	if err != nil {
		t.Fatalf("DecryptMedia: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("DecryptMedia mismatch: got %q want %q", string(got), string(plain))
	}
	// Also accepts padded 44-char Base64.
	got2, err := DecryptMedia(aesKey+"=", enc)
	if err != nil || !bytes.Equal(got2, plain) {
		t.Fatalf("DecryptMedia padded failed: (%q, %v)", string(got2), err)
	}
}

func TestWeComGroupMentionStrippingAndUTF8Chunking(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"@智能助手\u2005汇总今天的日报", "汇总今天的日报"},
		{"@BotName hello world", "hello world"},
		{"@助手\u00a0请看附件", "请看附件"},
		{"@助手", ""},
		{"@助手\u2005@同事 请确认", "@同事 请确认"},
	}
	for _, tc := range cases {
		got := strings.TrimSpace(leadingAtMentionRe.ReplaceAllString(tc.in, ""))
		if got != tc.want {
			t.Fatalf("strip mention(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	long := strings.Repeat("中文行内容\n", 100)
	chunks := splitUTF8Chunks(long, 64)
	if len(chunks) < 10 {
		t.Fatalf("expected >=10 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 64 {
			t.Fatalf("chunk %d exceeds 64 bytes: %d", i, len(c))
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

func TestWeComAIBotWSStreamApprovalUploadAndAsymmetricTools(t *testing.T) {
	aesKey := strings.Repeat("Z", 43)
	inboundFileCipher, err := EncryptMedia(aesKey, []byte("col1,col2\n1,2\n"))
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		subscribedBot  string
		welcomeSent    string
		streamUpdates  []string
		updatedCardReq string
		uploadedData   bytes.Buffer
		sentFileMedia  string
		sentChatTypes  []int
		wsConnCh       = make(chan *websocket.Conn, 1)
		approvalTaskCh = make(chan string, 1)
		finalStreamCh  = make(chan struct{})
		welcomeCh      = make(chan struct{})
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/media/inbound.csv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="sheet.csv"`)
		_, _ = w.Write(inboundFileCipher)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		writeJSON := func(v any) {
			b, _ := json.Marshal(v)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var f wsFrame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			switch f.Cmd {
			case cmdSubscribe:
				var body struct {
					BotID  string `json:"bot_id"`
					Secret string `json:"secret"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				subscribedBot = body.BotID
				mu.Unlock()
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0, "errmsg": "ok"})
				wsConnCh <- conn

			case cmdPing:
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})

			case cmdRespondWelcomeMsg:
				mu.Lock()
				welcomeSent = string(f.Body)
				mu.Unlock()
				select {
				case <-welcomeCh:
				default:
					close(welcomeCh)
				}

			case cmdRespondMsg:
				var body struct {
					MsgType string `json:"msgtype"`
					Stream  struct {
						ID      string `json:"id"`
						Finish  bool   `json:"finish"`
						Content string `json:"content"`
					} `json:"stream"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				streamUpdates = append(streamUpdates, body.Stream.Content)
				mu.Unlock()
				if body.Stream.Finish {
					select {
					case <-finalStreamCh:
					default:
						close(finalStreamCh)
					}
				}

			case cmdRespondUpdateMsg:
				mu.Lock()
				updatedCardReq = string(f.Body)
				mu.Unlock()

			case cmdUploadMediaInit:
				writeJSON(map[string]any{
					"headers": map[string]string{"req_id": f.Headers.ReqID},
					"errcode": 0,
					"body":    map[string]string{"upload_id": "up_1"},
				})

			case cmdUploadMediaChunk:
				var body struct {
					Base64Data string `json:"base64_data"`
				}
				_ = json.Unmarshal(f.Body, &body)
				if b, err := base64.StdEncoding.DecodeString(body.Base64Data); err == nil {
					mu.Lock()
					uploadedData.Write(b)
					mu.Unlock()
				}
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})

			case cmdUploadMediaFinish:
				writeJSON(map[string]any{
					"headers": map[string]string{"req_id": f.Headers.ReqID},
					"errcode": 0,
					"body":    map[string]string{"media_id": "med_999"},
				})

			case cmdSendMsg:
				var body map[string]any
				_ = json.Unmarshal(f.Body, &body)
				if ct, ok := body["chat_type"].(float64); ok {
					mu.Lock()
					sentChatTypes = append(sentChatTypes, int(ct))
					mu.Unlock()
				}
				if body["msgtype"] == "template_card" {
					if tc, ok := body["template_card"].(map[string]any); ok && tc["card_type"] == "button_interaction" {
						if tid, _ := tc["task_id"].(string); tid != "" {
							approvalTaskCh <- tid
						}
					}
				} else if body["msgtype"] == "file" {
					if fm, ok := body["file"].(map[string]any); ok {
						mu.Lock()
						sentFileMedia, _ = fm["media_id"].(string)
						mu.Unlock()
					}
				}
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})
			}
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	root := t.TempDir()
	chCfg := &config.ChannelConfig{
		Name:           "wecom-1",
		Type:           config.ChannelTypeWeCom,
		Enabled:        true,
		WSURL:          wsURL,
		BotID:          "aibot_test_1",
		Secret:         "secret_test_1",
		Agent:          "agent3",
		Approval:       config.ChannelApprovalAsk,
		Streaming:      true,
		WelcomeMessage: "欢迎使用企微 AI 助手！",
	}
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"agent3": {Name: "agent3", Model: "m1", MaxTurns: 5},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{"wecom-1": chCfg},
	}

	drv := New(chCfg, ts.Client())
	var exposedTools []string
	step := 0
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		HTTPClient:    ts.Client(),
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeLLM{fn: func(_ context.Context, req *llm.GenerateRequest) (*llm.Response, error) {
				step++
				switch step {
				case 1:
					for _, td := range req.Tools {
						exposedTools = append(exposedTools, td.Name)
					}
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("t1", "write_file", json.RawMessage(`{"path":"summary.txt","content":"processed csv"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				case 2:
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("t2", "channel__send_file", json.RawMessage(`{"path":"summary.txt"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				default:
					return &llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("WeCom WS streaming done!")}},
						StopReason: "stop",
					}, nil
				}
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = rt.Start(ctx) }()

	var conn *websocket.Conn
	select {
	case conn = <-wsConnCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WeCom WS subscribe")
	}

	pushFrame := func(v any) {
		b, _ := json.Marshal(v)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("push WS frame: %v", err)
		}
	}

	// 1. enter_chat event triggers welcome message.
	pushFrame(map[string]any{
		"cmd":     cmdEventCallback,
		"headers": map[string]string{"req_id": "req_welcome_1"},
		"body": map[string]any{
			"from":  map[string]string{"userid": "zhangsan"},
			"event": map[string]string{"eventtype": "enter_chat"},
		},
	})
	select {
	case <-welcomeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for welcome message")
	}

	// 2. Push encrypted file message in a group chat.
	pushFrame(map[string]any{
		"cmd":     cmdMsgCallback,
		"headers": map[string]string{"req_id": "req_msg_1"},
		"body": map[string]any{
			"msgid":    "wc_msg_1",
			"aibotid":  "aibot_test_1",
			"chatid":   "wr_group_1",
			"chattype": "group",
			"from":     map[string]string{"userid": "zhangsan"},
			"msgtype":  "file",
			"file": map[string]string{
				"url":      ts.URL + "/media/inbound.csv",
				"aeskey":   aesKey,
				"filename": "sheet.csv",
			},
		},
	})

	// 3. Approve write_file via template_card_event over WS!
	var taskID string
	select {
	case taskID = <-approvalTaskCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WeCom button_interaction approval card")
	}
	pushFrame(map[string]any{
		"cmd":     cmdEventCallback,
		"headers": map[string]string{"req_id": "req_card_click_1"},
		"body": map[string]any{
			"chatid":   "wr_group_1",
			"chattype": "group",
			"from":     map[string]string{"userid": "zhangsan"},
			"event": map[string]any{
				"eventtype": "template_card_event",
				"template_card_event": map[string]string{
					"task_id":   taskID,
					"event_key": "once",
				},
			},
		},
	})

	// 4. Wait for final streaming response (finish: true).
	select {
	case <-finalStreamCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for final WeCom stream response")
	}

	mu.Lock()
	defer mu.Unlock()
	if subscribedBot != "aibot_test_1" {
		t.Fatalf("subscribed bot = %q, want aibot_test_1", subscribedBot)
	}
	if !strings.Contains(welcomeSent, "欢迎使用企微 AI 助手") {
		t.Fatalf("unexpected welcome payload: %s", welcomeSent)
	}
	if !strings.Contains(updatedCardReq, "update_template_card") || !strings.Contains(updatedCardReq, "已批准") {
		t.Fatalf("expected updated approval card, got: %s", updatedCardReq)
	}
	if sentFileMedia != "med_999" || uploadedData.String() != "processed csv" {
		t.Fatalf("unexpected chunked media upload: media=%q data=%q", sentFileMedia, uploadedData.String())
	}
	if len(sentChatTypes) < 2 || sentChatTypes[0] != 2 || sentChatTypes[1] != 2 {
		t.Fatalf("expected group proactive chat_type=2 for approval card & file push, got %v", sentChatTypes)
	}
	if len(streamUpdates) == 0 || !strings.Contains(streamUpdates[len(streamUpdates)-1], "WeCom WS streaming done!") {
		t.Fatalf("unexpected stream updates: %v", streamUpdates)
	}

	// Verify decrypted inbound CSV was staged cleanly in the group workspace.
	staged := filepath.Join(root, "data", "users", "wecom-1_chat_wr_group_1", "workspace", "inbox", "sheet.csv")
	if b, err := os.ReadFile(staged); err != nil || string(b) != "col1,col2\n1,2\n" {
		t.Fatalf("expected decrypted inbound sheet.csv at %s, got (%q, %v)", staged, string(b), err)
	}

	// Verify asymmetric tool exposure (NO read_history, react, feishu_*).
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
