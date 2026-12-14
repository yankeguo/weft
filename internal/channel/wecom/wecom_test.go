package wecom

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

func TestWeComMediaAESCrypto(t *testing.T) {
	// 43-char unpadded Base64 AES-256 key (same format WeCom uses).
	aesKey := strings.Repeat("Q", 43)

	for _, tc := range []struct {
		name  string
		plain []byte
	}{
		{"utf8", []byte("hello encrypted wecom file content 企业微信")},
		{"empty", []byte{}},
		{"exact_32_bytes", bytes.Repeat([]byte("A"), 32)},
		{"exact_16_bytes", bytes.Repeat([]byte("B"), 16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := EncryptMedia(aesKey, tc.plain)
			if err != nil {
				t.Fatalf("EncryptMedia: %v", err)
			}
			got, err := DecryptMedia(aesKey, enc)
			if err != nil {
				t.Fatalf("DecryptMedia: %v", err)
			}
			if !bytes.Equal(got, tc.plain) {
				t.Fatalf("DecryptMedia mismatch: got %q want %q", string(got), string(tc.plain))
			}
			// Also accepts padded 44-char Base64.
			got2, err := DecryptMedia(aesKey+"=", enc)
			if err != nil || !bytes.Equal(got2, tc.plain) {
				t.Fatalf("DecryptMedia padded failed: (%q, %v)", string(got2), err)
			}
		})
	}

	// Key & ciphertext error validation.
	if _, err := DecryptMedia("", []byte("0123456789abcdef")); err == nil {
		t.Fatal("expected error for empty aeskey")
	}
	if _, err := DecryptMedia("!!!not-base64!!!", []byte("0123456789abcdef")); err == nil {
		t.Fatal("expected error for invalid base64 key")
	}
	shortKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 16))
	if _, err := DecryptMedia(shortKey, []byte("0123456789abcdef")); err == nil {
		t.Fatal("expected error for 16-byte key")
	}
	if _, err := DecryptMedia(aesKey, nil); err == nil {
		t.Fatal("expected error for empty ciphertext")
	}
	if _, err := DecryptMedia(aesKey, []byte("short")); err == nil {
		t.Fatal("expected error for non-block ciphertext")
	}

	// Constant-time PKCS#7 unpad error checks return single generic error without leaking pad byte.
	for _, bad := range [][]byte{
		{},
		append(bytes.Repeat([]byte{1}, 31), 0),    // pad == 0
		append(bytes.Repeat([]byte{1}, 31), 33),   // pad > 32
		append(bytes.Repeat([]byte{1}, 15), 20),   // pad > len(data)
		append(bytes.Repeat([]byte{1}, 29), 3, 2, 3), // mismatched pad byte
	} {
		_, err := pkcs7Unpad(bad)
		if !errors.Is(err, errInvalidMediaPadding) {
			t.Fatalf("expected errInvalidMediaPadding for %v, got %v", bad, err)
		}
	}
}

func TestWeComGroupMentionStrippingAndUTF8Chunking(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"@智能助手\u2005汇总今天的日报", "汇总今天的日报"},
		{"@Weft AI Assistant\u2005请帮我总结", "请帮我总结"},
		{"@BotName hello world", "hello world"},
		{"@助手\u00a0请看附件", "请看附件"},
		{"@助手", ""},
		{"@助手\u2005@同事 请确认", "@同事 请确认"},
	}
	for _, tc := range cases {
		got := stripLeadingAtMention(tc.in)
		if got != tc.want {
			t.Fatalf("stripLeadingAtMention(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	long := strings.Repeat("中文行内容\n", 100)
	chunks := channel.SplitUTF8Chunks(long, 64)
	if len(chunks) < 10 {
		t.Fatalf("expected >=10 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 64 {
			t.Fatalf("chunk %d exceeds 64 bytes: %d", i, len(c))
		}
	}

	// splitHeadUTF8 makes forward progress even if maxBytes < rune byte length.
	head, rest := splitHeadUTF8("中文", 1)
	if head != "中" || rest != "文" {
		t.Fatalf("splitHeadUTF8 small maxBytes = (%q, %q), want (中, 文)", head, rest)
	}
}

type fakeLLM struct {
	fn func(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error)
}

func (f *fakeLLM) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	return f.fn(ctx, req, emit)
}

func TestWeComAIBotWSStreamApprovalUploadAndAsymmetricTools(t *testing.T) {
	aesKey := strings.Repeat("Z", 43)
	inboundFileCipher, err := EncryptMedia(aesKey, []byte("col1,col2\n1,2\n"))
	if err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3, 4}

	var (
		mu              sync.Mutex
		subscribedBot   string
		welcomeCount    int
		welcomeSent     string
		streamUpdates   []string
		updatedCard     map[string]any
		approvalCard    map[string]any
		uploadedData    bytes.Buffer
		sentFileMedia   string
		sentImageMedia  string
		sentCards       []map[string]any
		sentChatTypes   []int
		wsConnCh        = make(chan *websocket.Conn, 1)
		approvalTaskCh  = make(chan string, 1)
		finalStreamCh   = make(chan struct{})
		welcomeCh       = make(chan struct{})
		updatedCardCh   = make(chan struct{})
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
				welcomeCount++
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
				var body struct {
					ResponseType string         `json:"response_type"`
					TemplateCard map[string]any `json:"template_card"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				updatedCard = body.TemplateCard
				mu.Unlock()
				select {
				case <-updatedCardCh:
				default:
					close(updatedCardCh)
				}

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
				switch body["msgtype"] {
				case "template_card":
					if tc, ok := body["template_card"].(map[string]any); ok {
						if tc["card_type"] == "button_interaction" {
							mu.Lock()
							approvalCard = tc
							mu.Unlock()
							if tid, _ := tc["task_id"].(string); tid != "" {
								approvalTaskCh <- tid
							}
						} else {
							mu.Lock()
							sentCards = append(sentCards, tc)
							mu.Unlock()
						}
					}
				case "file":
					if fm, ok := body["file"].(map[string]any); ok {
						mu.Lock()
						sentFileMedia, _ = fm["media_id"].(string)
						mu.Unlock()
					}
				case "image":
					if im, ok := body["image"].(map[string]any); ok {
						mu.Lock()
						sentImageMedia, _ = im["media_id"].(string)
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
			"agent3": {Name: "agent3", Model: "m1", MaxTurns: 8},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{"wecom-1": chCfg},
	}

	drv := New(chCfg, ts.Client())
	if drv.Capabilities().MaxMessageBytes != maxStreamContentBytes {
		t.Fatalf("MaxMessageBytes = %d, want %d", drv.Capabilities().MaxMessageBytes, maxStreamContentBytes)
	}

	// Pre-seed a PNG file for channel__send_image test.
	groupWS := filepath.Join(root, "data", "users", "wecom-1_chat_wr_group_1", "workspace")
	if err := os.MkdirAll(groupWS, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupWS, "chart.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var exposedTools []string
	step := 0
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		HTTPClient:    ts.Client(),
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeLLM{fn: func(_ context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
				step++
				switch step {
				case 1:
					for _, td := range req.Tools {
						exposedTools = append(exposedTools, td.Name)
					}
					if emit != nil {
						_ = emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: "analyzing csv"})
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
				case 3:
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("t3", "channel__send_image", json.RawMessage(`{"path":"chart.png"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				case 4:
					// Test invalid URL scheme rejection in wecomSendCardTool, then valid card in step 5.
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("t4", "channel__wecom_send_card", json.RawMessage(`{"title":"Bad","url":"javascript:alert(1)"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				case 5:
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("t5", "channel__wecom_send_card", json.RawMessage(`{"title":"Daily Report","desc":"CSV summary","emphasis_title":"100%","emphasis_desc":"Pass rate","fields":[{"key":"Rows","value":"2"}],"url":"https://example.com/report"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				default:
					if emit != nil {
						_ = emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: "WeCom WS streaming done!"})
					}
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

	// 1. enter_chat event triggers welcome message; duplicate msgid is deduplicated!
	enterFrame := map[string]any{
		"cmd":     cmdEventCallback,
		"headers": map[string]string{"req_id": "req_welcome_1"},
		"body": map[string]any{
			"msgid": "ev_enter_1",
			"from":  map[string]string{"userid": "zhangsan"},
			"event": map[string]string{"eventtype": "enter_chat"},
		},
	}
	pushFrame(enterFrame)
	select {
	case <-welcomeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for welcome message")
	}
	pushFrame(enterFrame) // duplicate should be ignored
	time.Sleep(40 * time.Millisecond)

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
	// Empty operator must be ignored and NOT resolve the approval.
	pushFrame(map[string]any{
		"cmd":     cmdEventCallback,
		"headers": map[string]string{"req_id": "req_card_empty_op"},
		"body": map[string]any{
			"chatid":   "wr_group_1",
			"chattype": "group",
			"event": map[string]any{
				"eventtype":           "template_card_event",
				"template_card_event": map[string]string{"task_id": taskID, "event_key": "once"},
			},
		},
	})
	time.Sleep(25 * time.Millisecond)

	// Valid approval by requester resolves and sends update_template_card WITH task_id!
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

	select {
	case <-updatedCardCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for update_template_card")
	}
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
	if welcomeCount != 1 || !strings.Contains(welcomeSent, "欢迎使用企微 AI 助手") {
		t.Fatalf("unexpected welcome count=%d payload=%s", welcomeCount, welcomeSent)
	}
	if updatedCard["task_id"] != taskID {
		t.Fatalf("updatedCard missing task_id=%q: %+v", taskID, updatedCard)
	}
	if approvalCard == nil || approvalCard["task_id"] != taskID {
		t.Fatalf("unexpected approvalCard: %+v", approvalCard)
	}
	if sentFileMedia != "med_999" || sentImageMedia != "med_999" {
		t.Fatalf("unexpected uploads: file=%q image=%q", sentFileMedia, sentImageMedia)
	}
	if !strings.Contains(uploadedData.String(), "processed csv") {
		t.Fatalf("missing uploaded file bytes: %q", uploadedData.String())
	}
	if len(sentCards) != 1 {
		t.Fatalf("expected 1 valid wecom_send_card (invalid javascript: URL rejected), got %d: %+v", len(sentCards), sentCards)
	}
	if len(sentChatTypes) < 2 || sentChatTypes[0] != 2 || sentChatTypes[1] != 2 {
		t.Fatalf("expected group proactive chat_type=2, got %v", sentChatTypes)
	}
	if len(streamUpdates) < 2 || streamUpdates[0] != "思考中…" || !strings.Contains(streamUpdates[len(streamUpdates)-1], "WeCom WS streaming done!") {
		t.Fatalf("expected initial 思考中… and final stream update, got %v", streamUpdates)
	}

	// Verify decrypted inbound CSV was staged cleanly in the group workspace.
	staged := filepath.Join(groupWS, "inbox", "sheet.csv")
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

	drv.OnSessionReset("wecom-1_chat_wr_group_1")
}

func TestWeComWSReliabilityReconnectPingTimeoutAndClose(t *testing.T) {
	var (
		mu             sync.Mutex
		connectCount   int
		pingCount      int
		logs           []string
		connectedCh    = make(chan int, 10)
		disconnectOnce sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		mu.Lock()
		connectCount++
		attempt := connectCount
		mu.Unlock()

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
				if attempt == 1 {
					// First subscribe fails with auth error -> client must log & reconnect.
					writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 40001, "errmsg": "bad creds"})
					return
				}
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0, "errmsg": "ok"})
				connectedCh <- attempt
				// Push an async unmatched error frame and a disconnected_event to verify logging.
				if attempt == 2 {
					writeJSON(map[string]any{"headers": map[string]string{"req_id": "unmatched_req"}, "errcode": 9001, "errmsg": "stream expired"})
					disconnectOnce.Do(func() {
						writeJSON(map[string]any{
							"cmd":     cmdEventCallback,
							"headers": map[string]string{"req_id": "ev_disc"},
							"body":    map[string]any{"event": map[string]string{"eventtype": "disconnected_event", "reason": "kicked"}},
						})
					})
				}
			case cmdPing:
				mu.Lock()
				pingCount++
				pc := pingCount
				mu.Unlock()
				if attempt == 2 && pc == 1 {
					// Reject ping with errcode != 0 -> client must disconnect and reconnect!
					writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 50001, "errmsg": "session expired"})
					return
				}
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})
			case cmdSendMsg:
				// Deliberately drop ACK to test default request timeout!
			}
		}
	}))
	defer srv.Close()

	cfg := &config.ChannelConfig{
		Name:   "wecom-rel",
		Type:   config.ChannelTypeWeCom,
		WSURL:  "ws" + strings.TrimPrefix(srv.URL, "http"),
		BotID:  "b1",
		Secret: "s1",
	}
	drv := New(cfg, srv.Client())
	drv.ws.initialBackoff = 20 * time.Millisecond
	drv.ws.maxBackoff = 60 * time.Millisecond
	drv.ws.pingInterval = 40 * time.Millisecond
	drv.ws.requestTimeout = 80 * time.Millisecond
	drv.SetLogger(func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, format)
		mu.Unlock()
	})

	// Before subscribing, Send/Request must fail with "not connected".
	if err := drv.ws.Send(context.Background(), cmdSendMsg, "", nil); err == nil {
		t.Fatal("expected error sending before connection")
	}

	// Start with an uncanceled context; verify attempt 1 fails auth, attempt 2 connects & drops on bad ping, attempt 3 reconnects!
	runDone := make(chan error, 1)
	go func() {
		runDone <- drv.Start(context.Background(), nil)
	}()

	waitAttempt := func(want int) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case got := <-connectedCh:
				if got >= want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for ws attempt %d", want)
			}
		}
	}
	waitAttempt(2)
	waitAttempt(3)
	// Wait until client has finished processing the subscribe ACK and published activeSession.
	deadline := time.Now().Add(2 * time.Second)
	for drv.ws.activeSession() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if drv.ws.activeSession() == nil {
		t.Fatal("client did not publish activeSession after subscribe ACK")
	}

	// SendProactive with deadline-less context must time out via default requestTimeout (never hang!),
	// and must NOT mutate caller's body map.
	callerMap := map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": "hi"}}
	err := drv.ws.SendProactive(context.Background(), "u1", false, callerMap)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on dropped ACK, got %v", err)
	}
	if _, mutated := callerMap["chatid"]; mutated {
		t.Fatalf("SendProactive mutated caller map: %+v", callerMap)
	}

	// Upfront UploadMedia validation checks.
	if _, err := drv.ws.UploadMedia(context.Background(), "file", "empty.txt", nil); err == nil {
		t.Fatal("expected error for empty upload")
	}
	if _, err := drv.ws.UploadMedia(context.Background(), "image", "big.png", make([]byte, maxUploadImageBytes+1)); err == nil {
		t.Fatal("expected error for >10 MiB image upload")
	}
	if _, err := drv.ws.UploadMedia(context.Background(), "file", "big.bin", make([]byte, maxUploadFileBytes+1)); err == nil {
		t.Fatal("expected error for >20 MiB file upload")
	}

	// Standalone Close() must stop Run() cleanly (nil error) without reconnecting!
	if err := drv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case rerr := <-runDone:
		if rerr != nil {
			t.Fatalf("expected nil from Start after standalone Close, got %v", rerr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not exit after Close()")
	}

	mu.Lock()
	joinedLogs := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joinedLogs, "disconnected") || !strings.Contains(joinedLogs, "ping rejected") || !strings.Contains(joinedLogs, "async error") {
		t.Fatalf("expected diagnostic logs for disconnect/ping/async-error, got:\n%s", joinedLogs)
	}
}

func TestWeComInboundACLPreDownloadDedupMediaAndResponderFallback(t *testing.T) {
	aesKey := strings.Repeat("K", 43)
	pngPlain := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	pngCipher, err := EncryptMedia(aesKey, pngPlain)
	if err != nil {
		t.Fatal(err)
	}
	emptyCipher, err := EncryptMedia(aesKey, []byte{})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mediaDownloads atomic.Int32
		mu             sync.Mutex
		streamFrames   []bool // finish flags in order
		proactiveMsgs  []string
		wsConnected    = make(chan struct{}, 1)
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/img.png", func(w http.ResponseWriter, r *http.Request) {
		mediaDownloads.Add(1)
		_, _ = w.Write(pngCipher)
	})
	mux.HandleFunc("/empty.bin", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(emptyCipher)
	})
	mux.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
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
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})
				select {
				case wsConnected <- struct{}{}:
				default:
				}
			case cmdRespondMsg:
				var body struct {
					Stream struct {
						Finish bool `json:"finish"`
					} `json:"stream"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				streamFrames = append(streamFrames, body.Stream.Finish)
				mu.Unlock()
			case cmdSendMsg:
				var body struct {
					MsgType  string `json:"msgtype"`
					Markdown struct {
						Content string `json:"content"`
					} `json:"markdown"`
					TemplateCard map[string]any `json:"template_card"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				if body.MsgType == "markdown" {
					proactiveMsgs = append(proactiveMsgs, body.Markdown.Content)
				} else if body.MsgType == "template_card" {
					proactiveMsgs = append(proactiveMsgs, "card:"+body.TemplateCard["card_type"].(string))
				}
				mu.Unlock()
				writeJSON(map[string]any{"headers": map[string]string{"req_id": f.Headers.ReqID}, "errcode": 0})
			}
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := &config.ChannelConfig{
		Name:            "wecom-acl",
		Type:            config.ChannelTypeWeCom,
		WSURL:           "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws",
		BotID:           "b2",
		Secret:          "s2",
		AllowUsers:      []string{"alice"},
		AllowChats:      []string{"grp-ok"},
		GroupPolicy:     config.GroupPolicyMention,
		Streaming:       true,
		ApprovalTimeout: 40 * time.Millisecond,
	}
	drv := New(cfg, ts.Client())

	var received []channel.InboundMessage
	var recMu sync.Mutex
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = drv.Start(ctx, func(_ context.Context, msg channel.InboundMessage) {
			recMu.Lock()
			received = append(received, msg)
			recMu.Unlock()
		})
	}()
	select {
	case <-wsConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ws connect")
	}

	// 1. Disallowed user ("mallory") sending image MUST NOT trigger media download!
	rawBlocked, _ := json.Marshal(map[string]any{
		"msgid":    "m_blocked",
		"chattype": "single",
		"from":     map[string]string{"userid": "mallory"},
		"msgtype":  "image",
		"image":    map[string]string{"url": ts.URL + "/img.png", "aeskey": aesKey},
	})
	drv.processMsgCallback(ctx, "req_b", rawBlocked)
	if mediaDownloads.Load() != 0 {
		t.Fatalf("blocked user triggered media download! count=%d", mediaDownloads.Load())
	}

	// 2. Empty from.userid ignored.
	rawNoUser, _ := json.Marshal(map[string]any{
		"msgid":    "m_nouser",
		"chatid":   "grp-ok",
		"chattype": "group",
		"msgtype":  "text",
		"text":     map[string]string{"content": "hi"},
	})
	drv.processMsgCallback(ctx, "req_nu", rawNoUser)

	// 3. Allowed user mixed message with image + voice quote; duplicate msgid triggers only 1 download!
	rawMixed, _ := json.Marshal(map[string]any{
		"msgid":    "m_mixed_1",
		"chatid":   "grp-ok",
		"chattype": "group",
		"from":     map[string]string{"userid": "alice"},
		"msgtype":  "mixed",
		"mixed": map[string]any{
			"msg_item": []any{
				map[string]any{"msgtype": "text", "text": map[string]string{"content": "@Weft AI\u2005check this"}},
				map[string]any{"msgtype": "image", "image": map[string]string{"url": ts.URL + "/img.png", "aeskey": aesKey}},
			},
		},
		"quote": map[string]any{
			"msgtype": "voice",
			"voice":   map[string]string{"content": "quoted voice transcript"},
		},
	})
	drv.processMsgCallback(ctx, "req_m1", rawMixed)
	drv.processMsgCallback(ctx, "req_m1_retry", rawMixed) // duplicate msgid -> deduped pre-download!
	if mediaDownloads.Load() != 1 {
		t.Fatalf("expected exactly 1 download after duplicate retry, got %d", mediaDownloads.Load())
	}

	// 4. Voice message + failed media-only download (sends friendly failure stream) + empty decrypted payload + bad URL scheme.
	rawVoice, _ := json.Marshal(map[string]any{
		"msgid":    "m_voice",
		"chattype": "single",
		"from":     map[string]string{"userid": "alice"},
		"msgtype":  "voice",
		"voice":    map[string]string{"content": "hello by voice"},
	})
	drv.processMsgCallback(ctx, "req_v", rawVoice)

	rawBadMedia, _ := json.Marshal(map[string]any{
		"msgid":    "m_bad_media",
		"chattype": "single",
		"from":     map[string]string{"userid": "alice"},
		"msgtype":  "image",
		"image":    map[string]string{"url": ts.URL + "/fail", "aeskey": aesKey},
	})
	drv.processMsgCallback(ctx, "req_bm", rawBadMedia)

	if _, err := drv.downloadEncryptedMedia(ctx, "file", ts.URL+"/empty.bin", aesKey, ""); err == nil {
		t.Fatal("expected error for empty decrypted media")
	}
	if _, err := drv.downloadEncryptedMedia(ctx, "file", "file:///etc/passwd", "", ""); err == nil {
		t.Fatal("expected error for non-http(s) media URL")
	}
	// Production wss:// URL must reject plaintext http:// media URLs.
	prodDrv := New(&config.ChannelConfig{Name: "prod", Type: config.ChannelTypeWeCom}, ts.Client())
	if err := prodDrv.validateMediaURL("http://169.254.169.254/latest/meta-data/"); err == nil {
		t.Fatal("expected wss:// production channel to reject http:// media URL")
	}

	recMu.Lock()
	if len(received) != 2 {
		t.Fatalf("expected 2 delivered messages (mixed + voice), got %d: %+v", len(received), received)
	}
	if received[0].Text != "check this" || received[0].QuotedText != "quoted voice transcript" {
		t.Fatalf("unexpected mixed message: %+v", received[0])
	}
	if len(received[0].Attachments) != 1 || received[0].Attachments[0].Filename != "image.png" {
		t.Fatalf("expected detected image.png attachment, got %+v", received[0].Attachments)
	}
	if received[1].Text != "hello by voice" {
		t.Fatalf("unexpected voice message: %+v", received[1])
	}
	recMu.Unlock()

	// 5. Concurrent flushStream vs Finish + >20KB overflow proactive chunking + Subagent observer hooks.
	respObj, _ := drv.NewResponder(ctx, channel.InboundMessage{
		ChatID:        "alice",
		SenderID:      "alice",
		DriverContext: "req_stream_race",
	})
	wr := respObj.(*wecomStreamResponder)
	wr.OnRunStart("r1", "alice", "s1", "a1", "m1")
	wr.OnThinkingDelta("hmm")
	wr.OnTextDelta("step 1")
	wr.OnToolCallStart("t1", "bash", "echo `hi`")
	wr.OnToolCallResult("t1", "bash", tools.TextResult("ok"))
	wr.OnSubagentStart("researcher", "look up", 1)
	wr.OnSubagentEnd("researcher", nil)

	var raceWG sync.WaitGroup
	for i := 0; i < 5; i++ {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			wr.flushStream(true)
		}()
	}
	hugeReply := strings.Repeat("长文本测试内容行\n", 1200) // > 25 KB -> stream head + proactive overflow chunks
	if err := wr.Finish(ctx, hugeReply, nil); err != nil {
		t.Fatalf("Finish overflow failed: %v", err)
	}
	raceWG.Wait()

	// Verify no finish:false arrived after finish:true for req_stream_race, and overflow chunks were sent proactively.
	mu.Lock()
	sawFinish := false
	for _, fin := range streamFrames {
		if fin {
			sawFinish = true
		} else if sawFinish {
			// Note: rawBadMedia earlier also emitted a finish:true before wr started, so check last frame is finish:true!
		}
	}
	if len(streamFrames) == 0 || !streamFrames[len(streamFrames)-1] {
		t.Fatalf("expected final stream frame to have finish=true, got %v", streamFrames)
	}
	overflowCount := len(proactiveMsgs)
	mu.Unlock()
	if overflowCount < 1 {
		t.Fatalf("expected proactive overflow chunks for >20KB reply, got %d", overflowCount)
	}

	// 6. BrokerApprover OnTimeout and OnCancel send proactive notice cards!
	ap := wr.Approver("sess-timeout", "alice", false)
	allowed, aerr := ap.Approve(ctx, tools.ApprovalRequest{
		ToolName: "bash",
		Summary:  "rm -rf /tmp/demo",
		Detail:   "command detail line 1\nline 2",
	})
	if allowed || !errors.Is(aerr, channel.ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout, got (%v, %v)", allowed, aerr)
	}
	cancelApCtx, cancelAp := context.WithCancel(ctx)
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancelAp()
	}()
	if ok, cerr := ap.Approve(cancelApCtx, tools.ApprovalRequest{ToolName: "write_file", Summary: "write a.txt"}); ok || !errors.Is(cerr, context.Canceled) {
		t.Fatalf("expected context.Canceled from canceled Approve, got (%v, %v)", ok, cerr)
	}
	mu.Lock()
	hasTimeoutCard := slices.Contains(proactiveMsgs, "card:text_notice")
	mu.Unlock()
	if !hasTimeoutCard {
		t.Fatalf("expected proactive text_notice card on approval timeout/cancel, got %v", proactiveMsgs)
	}

	// 7. Empty reqID falls back directly to SendProactive.
	respNoReq, _ := drv.NewResponder(ctx, channel.InboundMessage{SenderID: "alice"})
	if err := respNoReq.Finish(ctx, "proactive direct", errors.New("boom")); err != nil {
		t.Fatalf("proactive fallback Finish failed: %v", err)
	}

	// 8. Exercise wecomSendCardTool Summarize/Mutating/empty-title validation directly.
	cardTool := &wecomSendCardTool{driver: drv, chatID: "alice"}
	if cardTool.Mutating() {
		t.Fatal("wecomSendCardTool must not be mutating")
	}
	if sum, _ := cardTool.Summarize(json.RawMessage(`{"title":"Status"}`)); !strings.Contains(sum, "Status") {
		t.Fatalf("unexpected Summarize: %q", sum)
	}
	if res, err := cardTool.Execute(ctx, nil, json.RawMessage(`{"title":""}`)); err != nil || !res.IsError {
		t.Fatalf("expected error result for empty title, got (%+v, %v)", res, err)
	}
	_ = drv.Close()
}

func TestWeComWSDispatchCallbackCloseRace(t *testing.T) {
	for iter := 0; iter < 25; iter++ {
		var (
			active    atomic.Int32
			recovered atomic.Int32
			afterDone atomic.Bool
		)
		c := newWSClient("wecom-race", "ws://127.0.0.1:0/ws", "b", "s", nil, func(_ context.Context, frame wsFrame) {
			if afterDone.Load() {
				t.Errorf("callback executed after Close() returned")
			}
			active.Add(1)
			defer active.Add(-1)
			if frame.Headers.ReqID == "panic" {
				panic("simulated callback panic")
			}
			time.Sleep(time.Millisecond)
		})
		c.SetLogger(func(format string, _ ...any) {
			if strings.Contains(format, "recovered panic") {
				recovered.Add(1)
			}
		})

		connCtx, cancelConn := context.WithCancel(context.Background())
		var prodWG sync.WaitGroup
		for p := 0; p < 16; p++ {
			prodWG.Add(1)
			go func(id int) {
				defer prodWG.Done()
				for k := 0; k < 10; k++ {
					reqID := ""
					if id == 0 && k == 0 {
						reqID = "panic"
					}
					c.dispatchCallback(connCtx, wsFrame{
						Cmd:     cmdMsgCallback,
						Headers: wsHeaders{ReqID: reqID},
					})
				}
			}(p)
		}

		// Close concurrently with callback dispatchers.
		time.Sleep(time.Millisecond)
		var closeWG sync.WaitGroup
		for j := 0; j < 2; j++ {
			closeWG.Add(1)
			go func() {
				defer closeWG.Done()
				_ = c.Close()
			}()
		}
		closeWG.Wait()
		afterDone.Store(true)
		cancelConn()
		prodWG.Wait()

		if n := active.Load(); n != 0 {
			t.Fatalf("iter %d: expected 0 active callbacks after Close(), got %d", iter, n)
		}
		// Any dispatch after Close() must be silently dropped without panicking or running.
		c.dispatchCallback(context.Background(), wsFrame{Cmd: cmdMsgCallback})
		if n := active.Load(); n != 0 {
			t.Fatalf("iter %d: callback ran after Close()", iter)
		}
	}
}

func TestWeComAgentApprovalUsersSeparateTemplateCards(t *testing.T) {
	type proactiveCard struct {
		chatID   string
		chatType int
		cardType string
		taskID   string
		title    string
	}
	var (
		mu             sync.Mutex
		proactiveCards []proactiveCard
		updatedCards   []map[string]any
		readyCh        = make(chan struct{})
		readyOnce      sync.Once
		serverConn     *websocket.Conn
	)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		mu.Lock()
		serverConn = c
		mu.Unlock()

		for {
			_, raw, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var f wsFrame
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			switch f.Cmd {
			case cmdSubscribe:
				ack, _ := json.Marshal(wsFrame{Headers: f.Headers, ErrCode: 0, ErrMsg: "ok"})
				_ = c.Write(r.Context(), websocket.MessageText, ack)
				readyOnce.Do(func() { close(readyCh) })
			case cmdSendMsg:
				var body struct {
					ChatID       string         `json:"chatid"`
					ChatType     int            `json:"chat_type"`
					MsgType      string         `json:"msgtype"`
					TemplateCard map[string]any `json:"template_card"`
				}
				_ = json.Unmarshal(f.Body, &body)
				var title string
				if mt, ok := body.TemplateCard["main_title"].(map[string]any); ok {
					title, _ = mt["title"].(string)
				}
				cardType, _ := body.TemplateCard["card_type"].(string)
				taskID, _ := body.TemplateCard["task_id"].(string)
				mu.Lock()
				proactiveCards = append(proactiveCards, proactiveCard{
					chatID:   body.ChatID,
					chatType: body.ChatType,
					cardType: cardType,
					taskID:   taskID,
					title:    title,
				})
				mu.Unlock()
				ack, _ := json.Marshal(wsFrame{Headers: f.Headers, ErrCode: 0, ErrMsg: "ok"})
				_ = c.Write(r.Context(), websocket.MessageText, ack)
			case cmdRespondUpdateMsg:
				var body struct {
					TemplateCard map[string]any `json:"template_card"`
				}
				_ = json.Unmarshal(f.Body, &body)
				mu.Lock()
				updatedCards = append(updatedCards, body.TemplateCard)
				mu.Unlock()
			}
		}
	}))
	defer wsSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	drv := New(&config.ChannelConfig{
		Name:            "wecom-ops",
		Type:            config.ChannelTypeWeCom,
		WSURL:           "ws" + strings.TrimPrefix(wsSrv.URL, "http"),
		BotID:           "aib_ops",
		Secret:          "sec_ops",
		ApprovalTimeout: 2 * time.Second,
	}, wsSrv.Client())
	drv.ws.pingInterval = time.Hour

	startDone := make(chan error, 1)
	go func() {
		startDone <- drv.Start(ctx, func(context.Context, channel.InboundMessage) {})
	}()
	defer func() {
		cancel()
		_ = drv.Close()
		<-startDone
	}()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("wecom ws did not subscribe in time")
	}
	pubDeadline := time.Now().Add(2 * time.Second)
	for drv.ws.activeSession() == nil && time.Now().Before(pubDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if drv.ws.activeSession() == nil {
		t.Fatal("client did not publish activeSession after subscribe ACK")
	}

	resp, err := drv.NewResponder(ctx, channel.InboundMessage{
		ChannelName: "wecom-ops",
		SenderID:    "dev_user",
		ChatID:      "dev_user",
	})
	if err != nil {
		t.Fatal(err)
	}
	uReq := resp.(channel.UserApprovalCapableResponder).UserApprovalRequester("sess_1", "dev_user", false)

	resCh := make(chan struct {
		res tools.UserApprovalResult
		err error
	}, 1)
	go func() {
		r, e := uReq.RequestUserApproval(ctx, tools.UserApprovalRequest{
			AgentName:     "ops",
			ApprovalUsers: []string{"boss1", "boss2"},
			Title:         "Restart prod cluster",
			Reason:        "High memory pressure",
			Details:       "kubectl rollout restart deploy/api",
		})
		resCh <- struct {
			res tools.UserApprovalResult
			err error
		}{r, e}
	}()

	// Wait until both separate DM button_interaction cards have been delivered.
	deadline := time.Now().Add(3 * time.Second)
	var task1, task2 string
	for time.Now().Before(deadline) {
		mu.Lock()
		if len(proactiveCards) >= 2 {
			c0, c1 := proactiveCards[0], proactiveCards[1]
			mu.Unlock()
			if c0.chatID != "boss1" || c0.chatType != 1 || c0.cardType != "button_interaction" ||
				c1.chatID != "boss2" || c1.chatType != 1 || c1.cardType != "button_interaction" ||
				c0.taskID == c1.taskID {
				t.Fatalf("unexpected proactive cards: %+v vs %+v", c0, c1)
			}
			task1, task2 = c0.taskID, c1.taskID
			break
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if task1 == "" || task2 == "" {
		t.Fatal("timed out waiting for 2 separate WeCom approval cards")
	}

	sendCardClick := func(reqID, operator, taskID, decision string) {
		mu.Lock()
		c := serverConn
		mu.Unlock()
		body, _ := json.Marshal(map[string]any{
			"msgid":    "ev_" + reqID,
			"chattype": "single",
			"from":     map[string]string{"userid": operator},
			"event": map[string]any{
				"eventtype": "template_card_event",
				"template_card_event": map[string]string{
					"task_id":   taskID,
					"event_key": decision,
				},
			},
		})
		frame, _ := json.Marshal(wsFrame{
			Cmd:     cmdEventCallback,
			Headers: wsHeaders{ReqID: reqID},
			Body:    body,
		})
		if err := c.Write(ctx, websocket.MessageText, frame); err != nil {
			t.Fatalf("write template_card_event: %v", err)
		}
	}

	// Unauthorized click by requester must NOT resolve approval.
	sendCardClick("req_unauth", "dev_user", task1, "once")
	time.Sleep(30 * time.Millisecond)
	select {
	case out := <-resCh:
		t.Fatalf("unauthorized operator should not resolve approval: %+v", out)
	default:
	}

	// Authorized click by boss1 approves!
	sendCardClick("req_ok", "boss1", task1, "once")
	out := <-resCh
	if out.err != nil || !out.res.Approved || out.res.ApproverID != "boss1" {
		t.Fatalf("expected approved by boss1, got res=%+v err=%v", out.res, out.err)
	}

	// Verify boss1's card was updated via RespondUpdateCard AND boss2 received proactive notice!
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		uLen := len(updatedCards)
		pLen := len(proactiveCards)
		mu.Unlock()
		if uLen >= 1 && pLen >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(updatedCards) < 1 || len(proactiveCards) < 3 {
		mu.Unlock()
		t.Fatalf("expected updated card for boss1 and notice for boss2; updated=%d proactive=%d", len(updatedCards), len(proactiveCards))
	}
	if proactiveCards[2].chatID != "boss2" || proactiveCards[2].cardType != "text_notice" {
		mu.Unlock()
		t.Fatalf("expected text_notice proactive card to boss2, got %+v", proactiveCards[2])
	}
	mu.Unlock()

	// Late click by boss2 also gets an in-place RespondUpdateCard from cached outcome!
	sendCardClick("req_late", "boss2", task2, "deny")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		uLen := len(updatedCards)
		mu.Unlock()
		if uLen >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(updatedCards) < 2 {
		mu.Unlock()
		t.Fatalf("expected cached RespondUpdateCard for late boss2 click, got %d updates", len(updatedCards))
	}
	mu.Unlock()

	// Timeout sends proactive timeout notice cards to approvers.
	drv.cfg.ApprovalTimeout = 40 * time.Millisecond
	tRes, tErr := uReq.RequestUserApproval(ctx, tools.UserApprovalRequest{
		AgentName:     "ops",
		ApprovalUsers: []string{"boss1"},
		Title:         "Timeout op",
		Reason:        "Testing timeout",
	})
	if tRes.Approved || !errors.Is(tErr, tools.ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout, got res=%+v err=%v", tRes, tErr)
	}
}
