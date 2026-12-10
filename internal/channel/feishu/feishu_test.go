package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestPBBP2FrameRoundTrip(t *testing.T) {
	orig := &Frame{
		SeqID:           12345,
		LogID:           999,
		Service:         42,
		Method:          FrameMethodData,
		Headers:         []Header{{Key: "type", Value: "event"}, {Key: "message_id", Value: "mid_1"}},
		PayloadEncoding: "utf8",
		PayloadType:     "json",
		Payload:         []byte(`{"hello":"world"}`),
		LogIDNew:        "log-new-abc",
	}
	wire := orig.Marshal()
	// Append an unknown varint field (#15) to verify forward-compatible skipping.
	wire = appendVarintField(wire, 15, 777)

	got, err := UnmarshalFrame(wire)
	if err != nil {
		t.Fatalf("UnmarshalFrame: %v", err)
	}
	if got.SeqID != orig.SeqID || got.LogID != orig.LogID || got.Service != orig.Service || got.Method != orig.Method {
		t.Fatalf("scalar mismatch: got %+v want %+v", got, orig)
	}
	if got.GetHeader("type") != "event" || got.GetHeader("message_id") != "mid_1" {
		t.Fatalf("headers mismatch: %+v", got.Headers)
	}
	if string(got.Payload) != string(orig.Payload) || got.LogIDNew != orig.LogIDNew {
		t.Fatalf("payload/logid mismatch: got %+v", got)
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

func TestFeishuWSCardKitApprovalAndRichToolsEndToEnd(t *testing.T) {
	var (
		mu              sync.Mutex
		streamCalls     []string
		settingsClosed  bool
		addedReactions  []string
		sentCards       []string
		approvalCardID  string
		approvalCh      = make(chan string, 1)
		wsConnReady     = make(chan *websocket.Conn, 1)
		ackFrames       = make(chan *Frame, 16)
		doneCh          = make(chan struct{})
	)

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/callback/ws/endpoint", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws?service_id=7"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"URL":          wsURL,
				"ClientConfig": map[string]any{"PingInterval": 60},
			},
		})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		wsConnReady <- conn
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if f, perr := UnmarshalFrame(raw); perr == nil && f.Method == FrameMethodData {
				ackFrames <- f
			}
		}
	})
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                0,
			"tenant_access_token": "t-mock-token",
			"expire":              7200,
		})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]string{"card_id": "card_stream_1"},
		})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		if strings.HasSuffix(r.URL.Path, "/content") {
			var p struct{ Content string `json:"content"` }
			_ = json.Unmarshal(body, &p)
			streamCalls = append(streamCalls, p.Content)
		} else if strings.HasSuffix(r.URL.Path, "/settings") {
			settingsClosed = true
			select {
			case <-doneCh:
			default:
				close(doneCh)
			}
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []any{
						map[string]any{
							"message_id":  "om_prev",
							"msg_type":    "text",
							"create_time": "1700000000000",
							"sender":      map[string]any{"id": "ou_bob"},
							"body":        map[string]any{"content": `{"text":"previous group msg"}`},
						},
					},
				},
			})
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sentCards = append(sentCards, string(body))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_sent"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/reactions") && r.Method == http.MethodPost {
			var p struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			_ = json.Unmarshal(body, &p)
			mu.Lock()
			addedReactions = append(addedReactions, p.ReactionType.EmojiType)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"reaction_id": "react_1"}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
			// Detect approval card so the test can simulate a button click!
			var req struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(body, &req)
			if strings.Contains(req.Content, "weft_approval_id") {
				idx := strings.Index(req.Content, "apr_")
				if idx >= 0 {
					end := idx
					for end < len(req.Content) && req.Content[end] != '"' && req.Content[end] != '\\' {
						end++
					}
					aprID := req.Content[idx:end]
					mu.Lock()
					approvalCardID = aprID
					mu.Unlock()
					approvalCh <- aprID
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_reply"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	mux.HandleFunc("/open-apis/im/v1/chats/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"items": []any{map[string]any{"member_id": "ou_alice", "name": "Alice"}},
			},
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	root := t.TempDir()
	chCfg := &config.ChannelConfig{
		Name:        "feishu",
		Type:        config.ChannelTypeFeishu,
		Enabled:     true,
		Domain:      ts.URL,
		AppID:       "cli_test",
		AppSecret:   "sec_test",
		Approval:    config.ChannelApprovalAsk,
		GroupPolicy: config.GroupPolicyMention,
		Streaming:   true,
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
		Channels:   map[string]*config.ChannelConfig{"feishu": chCfg},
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
								llm.ToolCallPart("c1", "channel__read_history", json.RawMessage(`{"limit":5}`)),
								llm.ToolCallPart("c2", "write_file", json.RawMessage(`{"path":"notes.md","content":"hello"}`)),
								llm.ToolCallPart("c3", "channel__feishu_send_card", json.RawMessage(`{"title":"Summary","markdown":"All good"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				default:
					return &llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("Feishu summary complete.")}},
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

	// Wait for Feishu WS client to connect.
	var conn *websocket.Conn
	select {
	case conn = <-wsConnReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for feishu WS connection")
	}

	// Push an im.message.receive_v1 event split into 2 multi-part pbbp2 chunks!
	evPayload, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": "ev_1", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id":   map[string]any{"open_id": "ou_alice"},
				"sender_type": "user",
			},
			"message": map[string]any{
				"message_id":   "om_user_1",
				"chat_id":      "oc_grp_1",
				"chat_type":    "group",
				"message_type": "text",
				"content":      `{"text":"@_user_1 summarize the chat"}`,
				"mentions":     []any{map[string]any{"key": "@_user_1", "name": "WeftBot"}},
			},
		},
	})
	mid := len(evPayload) / 2
	for seq, part := range [][]byte{evPayload[:mid], evPayload[mid:]} {
		f := &Frame{
			SeqID:   uint64(seq + 1),
			Service: 7,
			Method:  FrameMethodData,
			Headers: []Header{
				{Key: "type", Value: "event"},
				{Key: "message_id", Value: "chunk_1"},
				{Key: "sum", Value: "2"},
				{Key: "seq", Value: string(rune('0' + seq))},
			},
			Payload: part,
		}
		if err := conn.Write(ctx, websocket.MessageBinary, f.Marshal()); err != nil {
			t.Fatalf("write WS event chunk: %v", err)
		}
	}

	// Expect event ACK frame.
	select {
	case ack := <-ackFrames:
		if !strings.Contains(string(ack.Payload), `"code":200`) {
			t.Fatalf("unexpected event ACK payload: %s", string(ack.Payload))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for event ACK")
	}

	// Wait for write_file approval card, then click "Approve Once" over WS card.action.trigger!
	var aprID string
	select {
	case aprID = <-approvalCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Feishu approval card")
	}
	cardActionPayload, _ := json.Marshal(map[string]any{
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_alice"},
			"action": map[string]any{
				"value": map[string]any{
					"weft_approval_id": aprID,
					"decision":         "once",
				},
			},
		},
	})
	cardFrame := &Frame{
		SeqID:   99,
		Service: 7,
		Method:  FrameMethodData,
		Headers: []Header{{Key: "type", Value: "card"}},
		Payload: cardActionPayload,
	}
	if err := conn.Write(ctx, websocket.MessageBinary, cardFrame.Marshal()); err != nil {
		t.Fatalf("write card action: %v", err)
	}

	// Verify card action ACK includes Toast + updated card response JSON!
	select {
	case cardAck := <-ackFrames:
		var parsed wsAckPayload
		if err := json.Unmarshal(cardAck.Payload, &parsed); err != nil || parsed.Code != 200 {
			t.Fatalf("unexpected card ACK: %s", string(cardAck.Payload))
		}
		if !strings.Contains(string(parsed.Data), "已批准") {
			t.Fatalf("expected approval toast/card in ACK data, got: %s", string(parsed.Data))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for card action ACK")
	}

	// Wait for CardKit streaming to finalize cleanly.
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CardKit streaming completion")
	}

	mu.Lock()
	defer mu.Unlock()
	if !settingsClosed || approvalCardID == "" {
		t.Fatalf("expected CardKit streaming_mode closed & approval card sent")
	}
	if !slices.Contains(addedReactions, "EYES") || !slices.Contains(addedReactions, "DONE") {
		t.Fatalf("expected EYES and DONE reactions, got %v", addedReactions)
	}
	for _, want := range []string{"channel__send_file", "channel__send_image", "channel__read_history", "channel__react", "channel__feishu_send_card", "channel__feishu_list_members"} {
		if !slices.Contains(exposedTools, want) {
			t.Fatalf("missing Feishu group tool %q (got %v)", want, exposedTools)
		}
	}
	if len(streamCalls) == 0 || !strings.Contains(streamCalls[len(streamCalls)-1], "Feishu summary complete.") {
		t.Fatalf("unexpected CardKit stream calls: %v", streamCalls)
	}
	if len(sentCards) == 0 {
		t.Fatalf("expected channel__feishu_send_card to post a card")
	}
}
