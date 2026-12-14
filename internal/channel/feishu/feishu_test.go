package feishu

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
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
	orig.SetHeader("message_id", "mid_2")
	if orig.GetHeader("message_id") != "mid_2" {
		t.Fatalf("SetHeader did not update existing key: %+v", orig.Headers)
	}
	orig.SetHeader("biz_rt", "5")
	if orig.GetHeader("biz_rt") != "5" || orig.GetHeader("missing") != "" {
		t.Fatalf("SetHeader/GetHeader mismatch: %+v", orig.Headers)
	}

	wire := orig.Marshal()
	// Append unknown varint (#15), fixed64 (#16), fixed32 (#17) to verify forward-compatible skipping.
	wire = appendVarintField(wire, 15, 777)
	wire = binary.AppendUvarint(wire, (16<<3)|1)
	wire = append(wire, 1, 2, 3, 4, 5, 6, 7, 8)
	wire = binary.AppendUvarint(wire, (17<<3)|5)
	wire = append(wire, 1, 2, 3, 4)

	got, err := UnmarshalFrame(wire)
	if err != nil {
		t.Fatalf("UnmarshalFrame: %v", err)
	}
	if got.SeqID != orig.SeqID || got.LogID != orig.LogID || got.Service != orig.Service || got.Method != orig.Method {
		t.Fatalf("scalar mismatch: got %+v want %+v", got, orig)
	}
	if got.GetHeader("type") != "event" || got.GetHeader("message_id") != "mid_2" || got.GetHeader("biz_rt") != "5" {
		t.Fatalf("headers mismatch: %+v", got.Headers)
	}
	if string(got.Payload) != string(orig.Payload) || got.LogIDNew != orig.LogIDNew {
		t.Fatalf("payload/logid mismatch: got %+v", got)
	}
}

func TestPBBP2ZeroRequiredFieldsAndMalformedInputs(t *testing.T) {
	// Zero-valued required fields (e.g. ping control frame) must be emitted on the wire
	// for proto2 compatibility and round-trip cleanly.
	ping := &Frame{
		SeqID:   0,
		LogID:   0,
		Service: 0,
		Method:  FrameMethodControl,
		Headers: []Header{{Key: "type", Value: "ping"}, {Key: "empty", Value: ""}},
	}
	wire := ping.Marshal()
	// Required tags 1, 2, 3, 4 must appear explicitly even when zero.
	// Field 1 tag = (1<<3)|0 = 0x08, val = 0x00; Field 2 = 0x10 0x00; Field 3 = 0x18 0x00; Field 4 = 0x20 0x00.
	wantPrefix := []byte{0x08, 0x00, 0x10, 0x00, 0x18, 0x00, 0x20, 0x00}
	if !bytes.HasPrefix(wire, wantPrefix) {
		t.Fatalf("expected required zero fields on wire, got %x", wire)
	}
	decoded, err := UnmarshalFrame(wire)
	if err != nil {
		t.Fatalf("UnmarshalFrame(ping): %v", err)
	}
	if decoded.Method != FrameMethodControl || decoded.GetHeader("type") != "ping" || len(decoded.Headers) != 2 {
		t.Fatalf("unexpected decoded ping frame: %+v", decoded)
	}

	// Malformed frames must return errors cleanly.
	badCases := []struct {
		name string
		raw  []byte
	}{
		{"invalid varint tag", []byte{0x80}},
		{"field number 0", []byte{0x00, 0x01}},
		{"truncated varint value", []byte{0x08, 0x80}},
		{"truncated fixed64", []byte{(10 << 3) | 1, 1, 2, 3}},
		{"truncated fixed32", []byte{(10 << 3) | 5, 1, 2}},
		{"invalid bytes length", []byte{(8 << 3) | 2, 0x10, 'a', 'b'}},
		{"unsupported wire type 3", []byte{(10 << 3) | 3}},
		{"bad nested header field 0", appendBytesField(nil, 5, []byte{0x00, 0x01})},
		{"bad nested header truncated", appendBytesField(nil, 5, []byte{0x0a, 0x05, 'x'})},
		{"bad nested header wire type", appendBytesField(nil, 5, []byte{(3 << 3) | 4})},
	}
	for _, tc := range badCases {
		if _, err := UnmarshalFrame(tc.raw); err == nil {
			t.Errorf("case %q: expected error, got nil", tc.name)
		}
	}

	// Header with unknown varint/fixed64/fixed32 fields should skip them cleanly.
	var hdrRaw []byte
	hdrRaw = appendBytesField(hdrRaw, 1, []byte("k"))
	hdrRaw = appendBytesField(hdrRaw, 2, []byte("v"))
	hdrRaw = appendVarintField(hdrRaw, 9, 42)
	hdrRaw = binary.AppendUvarint(hdrRaw, (10<<3)|1)
	hdrRaw = append(hdrRaw, 1, 2, 3, 4, 5, 6, 7, 8)
	hdrRaw = binary.AppendUvarint(hdrRaw, (11<<3)|5)
	hdrRaw = append(hdrRaw, 1, 2, 3, 4)
	h, err := unmarshalHeader(hdrRaw)
	if err != nil || h.Key != "k" || h.Value != "v" {
		t.Fatalf("unmarshalHeader with unknown fields failed: h=%+v err=%v", h, err)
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
		mu             sync.Mutex
		streamCalls    []string
		settingsBody   string
		addedReactions []string
		sentCards      []string
		approvalCardID string
		approvalCard   string
		approvalCh     = make(chan string, 1)
		wsConnReady    = make(chan *websocket.Conn, 1)
		ackFrames      = make(chan *Frame, 16)
		doneReactCh    = make(chan struct{})
	)

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/callback/ws/endpoint", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws?service_id=7&ticket=secret-ticket"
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
	mux.HandleFunc("/open-apis/bot/v3/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"bot":  map[string]any{"open_id": "ou_bot", "app_name": "WeftBot"},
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
			var p struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(body, &p)
			streamCalls = append(streamCalls, p.Content)
		} else if strings.HasSuffix(r.URL.Path, "/settings") {
			settingsBody = string(body)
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
			isDone := p.ReactionType.EmojiType == "DONE"
			mu.Unlock()
			if isDone {
				select {
				case <-doneReactCh:
				default:
					close(doneReactCh)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"reaction_id": "react_1"}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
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
					approvalCard = req.Content
					mu.Unlock()
					approvalCh <- aprID
				}
			} else if strings.Contains(req.Content, "Summary") {
				mu.Lock()
				sentCards = append(sentCards, string(body))
				mu.Unlock()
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
	if drv.Capabilities().MaxMessageBytes != feishuMaxCardBodyBytes {
		t.Fatalf("expected MaxMessageBytes=%d, got %d", feishuMaxCardBodyBytes, drv.Capabilities().MaxMessageBytes)
	}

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
								llm.ToolCallPart("c3", "channel__feishu_send_card", json.RawMessage(`{"title":"Summary","color":"gray","markdown":"All good"}`)),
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
	rtDone := make(chan error, 1)
	go func() { rtDone <- rt.Start(ctx) }()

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
				"mentions": []any{map[string]any{
					"key":  "@_user_1",
					"id":   map[string]any{"open_id": "ou_bot"},
					"name": "WeftBot",
				}},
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
				{Key: "seq", Value: fmt.Sprintf("%d", seq)},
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
		"header": map[string]any{"event_id": "ev_card_1", "event_type": "card.action.trigger"},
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

	// Verify card action ACK includes Toast + updated Card 2.0 JSON!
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

	// Wait for DONE reaction (which happens after CardKit streaming_mode closes).
	select {
	case <-doneReactCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CardKit streaming completion + DONE reaction")
	}

	mu.Lock()
	if !strings.Contains(settingsBody, `streaming_mode\":false`) || !strings.Contains(settingsBody, "Feishu summary complete.") {
		mu.Unlock()
		t.Fatalf("expected CardKit streaming_mode closed with updated summary, got: %s", settingsBody)
	}
	if approvalCardID == "" || strings.Contains(approvalCard, `"tag":"action"`) || !strings.Contains(approvalCard, `"behaviors"`) {
		mu.Unlock()
		t.Fatalf("expected valid Card JSON 2.0 approval card without tag:action, got: %s", approvalCard)
	}
	if !slices.Contains(addedReactions, "EYES") || !slices.Contains(addedReactions, "DONE") {
		mu.Unlock()
		t.Fatalf("expected EYES and DONE reactions, got %v", addedReactions)
	}
	for _, want := range []string{"channel__send_file", "channel__send_image", "channel__read_history", "channel__react", "channel__feishu_send_card", "channel__feishu_list_members"} {
		if !slices.Contains(exposedTools, want) {
			mu.Unlock()
			t.Fatalf("missing Feishu group tool %q (got %v)", want, exposedTools)
		}
	}
	if len(streamCalls) == 0 || !strings.Contains(streamCalls[len(streamCalls)-1], "Feishu summary complete.") {
		mu.Unlock()
		t.Fatalf("unexpected CardKit stream calls: %v", streamCalls)
	}
	if len(sentCards) == 0 || !strings.Contains(sentCards[0], `\"grey\"`) {
		mu.Unlock()
		t.Fatalf("expected channel__feishu_send_card with normalized grey color, got %v", sentCards)
	}
	mu.Unlock()

	cancel()
	select {
	case <-rtDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not shut down cleanly")
	}
}

func TestFeishuWSPingPongTimeoutDynamicIntervalAndClose(t *testing.T) {
	var (
		connCount atomic.Int32
		pingCount atomic.Int32
		logsMu    sync.Mutex
		logs      []string
	)

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/callback/ws/endpoint", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws?service_id=12&ticket=super-secret-ticket"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"URL":          wsURL,
				"ClientConfig": map[string]any{"PingInterval": 1, "ReconnectInterval": 1, "ReconnectNonce": 1},
			},
		})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		n := connCount.Add(1)
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			f, err := UnmarshalFrame(raw)
			if err != nil {
				continue
			}
			if f.Method == FrameMethodControl && f.GetHeader("type") == "ping" {
				p := pingCount.Add(1)
				// Reply pong on first ping (with updated PingInterval), drop pong on second ping
				// to trigger pong-timeout reconnect!
				if n == 1 && p == 1 {
					pongPayload, _ := json.Marshal(wsClientConfig{PingInterval: 2, ReconnectNonce: 2})
					pong := &Frame{
						Service: f.Service,
						Method:  FrameMethodControl,
						Headers: []Header{{Key: "type", Value: "pong"}},
						Payload: pongPayload,
					}
					_ = conn.Write(r.Context(), websocket.MessageBinary, pong.Marshal())
				}
			}
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	srvURL = ts.URL

	ws := newWSClient("feishu-test", ts.URL, "app", "sec", ts.Client(), func(ctx context.Context, msgType string, payload []byte) ([]byte, error) {
		panic("boom")
	})
	ws.initialBackoff = 15 * time.Millisecond
	ws.maxBackoff = 50 * time.Millisecond
	ws.healthyThreshold = 20 * time.Millisecond
	ws.pingOverride = 60 * time.Millisecond
	ws.pongTimeoutOverride = 25 * time.Millisecond
	ws.setLogger(func(format string, args ...any) {
		logsMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logsMu.Unlock()
	})

	runDone := make(chan error, 1)
	go func() { runDone <- ws.Run(context.Background()) }()

	// Wait for pong timeout to trigger a reconnect (connCount >= 2).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if connCount.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if connCount.Load() < 2 {
		t.Fatalf("expected WS client to reconnect after pong timeout, connCount=%d pingCount=%d", connCount.Load(), pingCount.Load())
	}

	// Standalone Close() must stop Run() cleanly without canceling ctx.
	if err := ws.Close(); err != nil {
		t.Fatalf("ws.Close: %v", err)
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("expected nil return on ws.Close(), got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ws.Run did not exit after Close()")
	}

	// Verify logs captured pong timeout and NEVER leaked the WS ticket query parameter.
	logsMu.Lock()
	joined := strings.Join(logs, "\n")
	logsMu.Unlock()
	if !strings.Contains(joined, "pong timeout") {
		t.Fatalf("expected pong timeout log, got:\n%s", joined)
	}
	if strings.Contains(joined, "super-secret-ticket") {
		t.Fatalf("secret WS ticket leaked in logs:\n%s", joined)
	}

	// Verify sanitizeWSError redacts embedded WS query params.
	redacted := sanitizeWSError(errors.New(`failed to WebSocket dial: Get "wss://open.feishu.cn/ws?ticket=secret123&service_id=7": EOF`))
	if strings.Contains(redacted.Error(), "secret123") || !strings.Contains(redacted.Error(), "REDACTED") {
		t.Fatalf("sanitizeWSError failed to redact query params: %v", redacted)
	}
}

func TestFeishuWSCombineChunkHardeningAndPanicRecovery(t *testing.T) {
	ws := newWSClient("feishu-chunk", "https://example.com", "a", "b", nil, nil)

	// 1. Out-of-order reassembly + duplicate empty chunk must NOT double-count received!
	if _, ok := ws.combineChunk("m1", 3, 2, []byte("C")); ok {
		t.Fatal("unexpected early completion after chunk 2")
	}
	if _, ok := ws.combineChunk("m1", 3, 1, []byte{}); ok {
		t.Fatal("unexpected early completion after empty chunk 1")
	}
	// Duplicate empty chunk 1 must be ignored (not bump received to 3!).
	if _, ok := ws.combineChunk("m1", 3, 1, []byte{}); ok {
		t.Fatal("duplicate empty chunk erroneously completed message")
	}
	full, ok := ws.combineChunk("m1", 3, 0, []byte("A"))
	if !ok || string(full) != "AC" {
		t.Fatalf("expected reassembled 'AC', got ok=%v data=%q", ok, string(full))
	}

	// 2. Oversized sum rejected without OOM allocation.
	if _, ok := ws.combineChunk("dos", wsMaxChunkParts+1, 0, []byte("x")); ok {
		t.Fatal("oversized sum should be rejected")
	}
	if _, ok := ws.combineChunk("badseq", 2, 5, []byte("x")); ok {
		t.Fatal("out-of-range seq should be rejected")
	}

	// 3. Oversized total bytes (>8 MiB) rejected and dropped.
	big := bytes.Repeat([]byte("a"), 5<<20)
	if _, ok := ws.combineChunk("bigmsg", 2, 0, big); ok {
		t.Fatal("first half should not complete")
	}
	if _, ok := ws.combineChunk("bigmsg", 2, 1, big); ok {
		t.Fatal("message exceeding 8 MiB should be dropped")
	}
	if _, exists := ws.chunks["bigmsg"]; exists {
		t.Fatal("oversized chunk buffer was not evicted")
	}

	// 4. Stale chunk eviction.
	ws.chunks["stale"] = &frameChunkBuf{
		total:     2,
		parts:     make([][]byte, 2),
		got:       make([]bool, 2),
		updatedAt: time.Now().Add(-time.Minute),
	}
	ws.combineChunk("fresh", 2, 0, []byte("1"))
	if _, exists := ws.chunks["stale"]; exists {
		t.Fatal("expected stale chunk buffer to be pruned")
	}

	// 5. handleDataFrame with bad sum/seq headers drops cleanly without panicking.
	ws.handleDataFrame(context.Background(), nil, &Frame{
		Headers: []Header{{Key: "sum", Value: "not-a-number"}},
	})
	ws.handleDataFrame(context.Background(), nil, &Frame{
		Headers: []Header{{Key: "sum", Value: "2"}, {Key: "seq", Value: "bad"}, {Key: "message_id", Value: "x"}},
	})
}

func encryptFeishuTestPayload(t *testing.T, plain []byte, encryptKey string) string {
	t.Helper()
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	iv := []byte("0123456789abcdef")
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	return base64.StdEncoding.EncodeToString(append(iv, ct...))
}

func signFeishuWebhook(ts, nonce, encryptKey string, rawBody []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(ts + nonce + encryptKey))
	_, _ = h.Write(rawBody)
	return hex.EncodeToString(h.Sum(nil))
}

func TestFeishuWebhookEncryptKeySignatureAndVerifyToken(t *testing.T) {
	const encKey = "test-encrypt-key-123"
	const vToken = "test-verify-token-456"

	gotMsg := make(chan channel.InboundMessage, 2)
	cfg := &config.ChannelConfig{
		Name:        "feishu-wh",
		Type:        config.ChannelTypeFeishu,
		Mode:        config.ChannelModeWebhook,
		WebhookPath: "/feishu/hook",
		VerifyToken: vToken,
		EncryptKey:  encKey,
		AppID:       "cli_x",
		AppSecret:   "sec_x",
	}
	drv := New(cfg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = drv.Start(ctx, func(_ context.Context, msg channel.InboundMessage) {
			gotMsg <- msg
		})
	}()
	time.Sleep(20 * time.Millisecond)

	mux := http.NewServeMux()
	drv.RegisterHTTP(mux)

	// 1. Wrong HTTP method -> 405 + Allow: POST.
	req := httptest.NewRequest(http.MethodGet, "/feishu/hook", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("expected 405 with Allow: POST, got %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// 2. Plaintext downgrade rejected with 401 when EncryptKey is configured.
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", strings.NewReader(`{"type":"url_verification","challenge":"abc","token":"`+vToken+`"}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on plaintext downgrade, got %d", rec.Code)
	}

	// 3. Encrypted url_verification succeeds WITHOUT X-Lark-Signature (Feishu standard behavior).
	challengePlain := []byte(`{"type":"url_verification","challenge":"chal_ok","token":"` + vToken + `"}`)
	encBody, _ := json.Marshal(map[string]string{"encrypt": encryptFeishuTestPayload(t, challengePlain, encKey)})
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", bytes.NewReader(encBody))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"chal_ok"`) {
		t.Fatalf("expected 200 challenge response, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Encrypted event WITHOUT X-Lark-Signature rejected (401).
	evPlain := []byte(`{"schema":"2.0","header":{"event_id":"ev_wh_1","event_type":"im.message.receive_v1","token":"` + vToken + `"},"event":{"sender":{"sender_id":{"open_id":"ou_1"},"sender_type":"user"},"message":{"message_id":"om_wh_1","chat_id":"oc_1","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hello encrypted\"}"}}}`)
	evEncBody, _ := json.Marshal(map[string]string{"encrypt": encryptFeishuTestPayload(t, evPlain, encKey)})
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", bytes.NewReader(evEncBody))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned encrypted event, got %d", rec.Code)
	}

	// 5. Tampered X-Lark-Signature rejected (401).
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", bytes.NewReader(evEncBody))
	req.Header.Set("X-Lark-Request-Timestamp", "1700000000")
	req.Header.Set("X-Lark-Request-Nonce", "nonce1")
	req.Header.Set("X-Lark-Signature", "deadbeef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", rec.Code)
	}

	// 6. Valid X-Lark-Signature + valid AES-256-CBC ciphertext + valid VerifyToken dispatches!
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", bytes.NewReader(evEncBody))
	req.Header.Set("X-Lark-Request-Timestamp", "1700000000")
	req.Header.Set("X-Lark-Request-Nonce", "nonce1")
	req.Header.Set("X-Lark-Signature", signFeishuWebhook("1700000000", "nonce1", encKey, evEncBody))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid signed encrypted event, got %d", rec.Code)
	}
	select {
	case m := <-gotMsg:
		if m.Text != "hello encrypted" || m.SenderID != "ou_1" {
			t.Fatalf("unexpected decrypted message: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for decrypted webhook message")
	}

	// 7. Wrong VerifyToken inside encrypted payload rejected (401).
	badTokPlain := []byte(`{"type":"url_verification","challenge":"c","token":"wrong-token"}`)
	badTokBody, _ := json.Marshal(map[string]string{"encrypt": encryptFeishuTestPayload(t, badTokPlain, encKey)})
	req = httptest.NewRequest(http.MethodPost, "/feishu/hook", bytes.NewReader(badTokBody))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong verify_token, got %d", rec.Code)
	}

	// 8. Constant-time PKCS#7 unpad edge cases.
	if _, err := pkcs7Unpad(nil, 16); err == nil {
		t.Fatal("expected error on empty slice")
	}
	if _, err := pkcs7Unpad(bytes.Repeat([]byte{0}, 16), 16); err == nil {
		t.Fatal("expected error on pad=0")
	}
	if _, err := pkcs7Unpad(bytes.Repeat([]byte{17}, 16), 16); err == nil {
		t.Fatal("expected error on pad=17")
	}
	badPad := append(bytes.Repeat([]byte{'a'}, 14), 1, 2)
	if _, err := pkcs7Unpad(badPad, 16); err == nil {
		t.Fatal("expected error on mismatched padding bytes")
	}
	goodPad := append(bytes.Repeat([]byte{'a'}, 12), 4, 4, 4, 4)
	unpadded, err := pkcs7Unpad(goodPad, 16)
	if err != nil || string(unpadded) != strings.Repeat("a", 12) {
		t.Fatalf("pkcs7Unpad valid case failed: %q err=%v", string(unpadded), err)
	}
}

func TestFeishuAPITokenRefreshRateLimitUploadsAndDownloads(t *testing.T) {
	var (
		authCalls   atomic.Int32
		msgCalls    atomic.Int32
		dlCalls     atomic.Int32
		uploadCalls atomic.Int32
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		n := authCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                0,
			"tenant_access_token": fmt.Sprintf("tok-%d", n),
			"expire":              30, // short expire: must NOT cache for 1 minute
		})
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		c := msgCalls.Add(1)
		auth := r.Header.Get("Authorization")
		switch c {
		case 1:
			// Simulate expired cached token (99991663) -> must refresh & retry!
			_ = json.NewEncoder(w).Encode(map[string]any{"code": feishuErrCodeInvalidTenantToken, "msg": "token expired"})
		case 2:
			if auth != "Bearer tok-2" {
				t.Errorf("expected refreshed token tok-2, got %q", auth)
			}
			// Simulate 429 rate limit -> must backoff & retry!
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": feishuErrCodeRateLimit, "msg": "rate limited"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_ok"}})
		}
	})
	mux.HandleFunc("/open-apis/im/v1/images", func(w http.ResponseWriter, r *http.Request) {
		n := uploadCalls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte("<html>413 Too Large</html>"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"image_key": "img_uploaded"}})
	})
	mux.HandleFunc("/open-apis/im/v1/files", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"file_key": "file_uploaded"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/resources/") {
			n := dlCalls.Add(1)
			if strings.Contains(r.URL.Path, "oversized") {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(bytes.Repeat([]byte("x"), session.MaxAssetBytes+10))
				return
			}
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": feishuErrCodeInvalidTenantToken, "msg": "expired"})
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg-bytes"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := newAPIClient(ts.URL, "app", "sec", ts.Client())
	client.retryBaseDelay = 5 * time.Millisecond
	defer client.Close()

	// Concurrent token fetches coalesce into a single auth request.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := client.getTenantToken(context.Background())
			if err != nil || tok == "" {
				t.Errorf("getTenantToken failed: tok=%q err=%v", tok, err)
			}
		}()
	}
	wg.Wait()
	if authCalls.Load() != 1 {
		t.Fatalf("expected 1 coalesced auth call, got %d", authCalls.Load())
	}
	// Verify short expire=30 TTL is <= 15s (never clamped up to 1m).
	client.tokMu.Lock()
	rem := time.Until(client.tokenUntil)
	client.tokMu.Unlock()
	if rem > 20*time.Second {
		t.Fatalf("short expire TTL should not exceed expire/2, got %s", rem)
	}

	// SendMessage survives 99991663 token refresh + 429 retry.
	mid, err := client.SendMessage(context.Background(), "oc_1", "text", `{"text":"hi"}`)
	if err != nil || mid != "om_ok" {
		t.Fatalf("SendMessage retry failed: mid=%q err=%v", mid, err)
	}
	if authCalls.Load() != 2 || msgCalls.Load() != 3 {
		t.Fatalf("unexpected call counts: auth=%d msg=%d", authCalls.Load(), msgCalls.Load())
	}

	// UploadImage: preflight >10 MiB, HTTP 413 non-JSON error, then success.
	if _, err := client.UploadImage(context.Background(), "huge.png", make([]byte, feishuMaxImageUploadBytes+1)); err == nil {
		t.Fatal("expected preflight error for >10 MiB image")
	}
	if _, err := client.UploadImage(context.Background(), "a.png", []byte("png")); err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("expected HTTP 413 error on HTML response, got %v", err)
	}
	imgKey, err := client.UploadImage(context.Background(), "a.png", []byte("png"))
	if err != nil || imgKey != "img_uploaded" {
		t.Fatalf("UploadImage failed: key=%q err=%v", imgKey, err)
	}

	// UploadFile + feishuFileType mapping.
	fileKey, err := client.UploadFile(context.Background(), "doc.pdf", []byte("%PDF"))
	if err != nil || fileKey != "file_uploaded" {
		t.Fatalf("UploadFile failed: key=%q err=%v", fileKey, err)
	}
	for ext, want := range map[string]string{
		"a.opus": "opus", "a.mp4": "mp4", "a.pdf": "pdf", "a.docx": "doc",
		"a.xlsx": "xls", "a.pptx": "ppt", "a.txt": "stream",
	} {
		if got := feishuFileType(ext); got != want {
			t.Errorf("feishuFileType(%q) = %q, want %q", ext, got, want)
		}
	}

	// DownloadResource: 401 refresh retry + size cap.
	data, ct, err := client.DownloadResource(context.Background(), "om_1", "img_k", "image")
	if err != nil || string(data) != "jpeg-bytes" || ct != "image/jpeg" {
		t.Fatalf("DownloadResource failed: data=%q ct=%q err=%v", string(data), ct, err)
	}
	if _, _, err := client.DownloadResource(context.Background(), "om_1", "oversized", "file"); err == nil {
		t.Fatal("expected size limit error for oversized download")
	}

	// apiError.Error() + isNotFoundOrRecalled.
	recalledErr := &apiError{StatusCode: 400, Code: feishuErrCodeMsgRecalled, Msg: "recalled"}
	if !strings.Contains(recalledErr.Error(), "230011") || !isNotFoundOrRecalled(recalledErr) {
		t.Fatalf("unexpected apiError behavior: %v", recalledErr)
	}
	if errStr := (&apiError{StatusCode: 502, Msg: "bad gateway"}).Error(); !strings.Contains(errStr, "502") {
		t.Fatalf("unexpected HTTP apiError string: %s", errStr)
	}
}

func TestFeishuGroupMentionAccuracyMediaAndParsing(t *testing.T) {
	var dlCount atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/bot/v3/info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "bot": map[string]any{"open_id": "ou_bot"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/resources/fail_key") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":99991672,"msg":"no permission"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/resources/") {
			dlCount.Add(1)
			w.Header().Set("Content-Type", "image/webp")
			_, _ = w.Write([]byte("webp-data"))
			return
		}
		// Quoted parent is an interactive Card 2.0 message!
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"items": []any{
					map[string]any{
						"message_id": "om_parent",
						"msg_type":   "interactive",
						"body": map[string]any{
							"content": `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"Report"}},"body":{"elements":[{"tag":"markdown","content":"Previous card body"}]}}`,
						},
					},
				},
			},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := &config.ChannelConfig{
		Name:        "feishu-grp",
		Type:        config.ChannelTypeFeishu,
		Domain:      ts.URL,
		AppID:       "app",
		AppSecret:   "sec",
		GroupPolicy: config.GroupPolicyMention,
	}
	drv := New(cfg, ts.Client())
	received := make(chan channel.InboundMessage, 8)
	drv.mu.Lock()
	drv.onMsg = func(_ context.Context, m channel.InboundMessage) {
		received <- m
	}
	drv.mu.Unlock()

	// 1. Group message mentioning ONLY @Bob (NOT bot) must be ignored!
	onlyBob, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_bob", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_alice"}, "sender_type": "user"},
			"message": map[string]any{
				"message_id": "om_bob", "chat_id": "oc_1", "chat_type": "group", "message_type": "text",
				"content": `{"text":"@_user_1 check this"}`,
				"mentions": []any{map[string]any{
					"key": "@_user_1", "id": map[string]any{"open_id": "ou_bob"}, "name": "Bob",
				}},
			},
		},
	})
	_, _ = drv.handleWSData(context.Background(), "event", onlyBob)
	drv.wg.Wait()
	if len(received) != 0 {
		t.Fatalf("expected non-bot group mention to be ignored, got %d msgs", len(received))
	}

	// 2. Group message mentioning @Bot AND @Bob: strips ONLY bot, preserves @Bob, quotes Card 2.0 parent, captures thread_id!
	botAndBob, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_bot_bob", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_alice"}, "sender_type": "user"},
			"message": map[string]any{
				"message_id": "om_2", "parent_id": "om_parent", "thread_id": "omt_99",
				"chat_id": "oc_1", "chat_type": "group", "message_type": "text",
				"content": `{"text":"@_user_1 assign this to @_user_2 please"}`,
				"mentions": []any{
					map[string]any{"key": "@_user_1", "id": map[string]any{"open_id": "ou_bot"}, "name": "WeftBot"},
					map[string]any{"key": "@_user_2", "id": map[string]any{"open_id": "ou_bob"}, "name": "Bob"},
				},
			},
		},
	})
	_, _ = drv.handleWSData(context.Background(), "event", botAndBob)
	// Duplicate event_id must be deduped before dispatching!
	_, _ = drv.handleWSData(context.Background(), "event", botAndBob)
	drv.wg.Wait()
	if len(received) != 1 {
		t.Fatalf("expected 1 deduped message, got %d", len(received))
	}
	msg := <-received
	if msg.Text != "assign this to @Bob please" {
		t.Fatalf("unexpected cleaned mention text: %q", msg.Text)
	}
	if !strings.Contains(msg.QuotedText, "Report") || !strings.Contains(msg.QuotedText, "Previous card body") {
		t.Fatalf("expected interactive card quoted text, got %q", msg.QuotedText)
	}
	if msg.ThreadKey != "oc_1:omt_99" {
		t.Fatalf("expected thread key with thread_id, got %q", msg.ThreadKey)
	}

	// 3. Post message with >10 images (capped at 10), deterministic zh_cn locale, link href, code_block, webp ext, and failed download notice.
	var imgItems []any
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("img_%d", i)
		if i == 0 {
			key = "fail_key"
		}
		imgItems = append(imgItems, map[string]any{"tag": "img", "image_key": key})
	}
	postContent, _ := json.Marshal(map[string]any{
		"en_us": map[string]any{"title": "EN Title", "content": []any{[]any{map[string]any{"tag": "text", "text": "en"}}}},
		"zh_cn": map[string]any{
			"title": "中文标题",
			"content": []any{
				[]any{
					map[string]any{"tag": "at", "user_id": "ou_bot", "user_name": "WeftBot"},
					map[string]any{"tag": "text", "text": "查看 "},
					map[string]any{"tag": "a", "text": "文档", "href": "https://example.com/doc"},
				},
				[]any{
					map[string]any{"tag": "code_block", "language": "go", "text": "fmt.Println(1)"},
				},
				imgItems,
			},
		},
	})
	postEv, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_post", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_alice"}, "sender_type": "user"},
			"message": map[string]any{
				"message_id": "om_post", "chat_id": "oc_dm", "chat_type": "p2p",
				"message_type": "post", "content": string(postContent),
			},
		},
	})
	_, _ = drv.handleWSData(context.Background(), "event", postEv)
	drv.wg.Wait()
	pMsg := <-received
	if !strings.Contains(pMsg.Text, "中文标题") || !strings.Contains(pMsg.Text, "[文档](https://example.com/doc)") || !strings.Contains(pMsg.Text, "```go") {
		t.Fatalf("unexpected post text extraction: %q", pMsg.Text)
	}
	if !strings.Contains(pMsg.Text, "仅下载前 10 张") || !strings.Contains(pMsg.Text, "附件下载失败") {
		t.Fatalf("expected post cap and download failure notes in text, got %q", pMsg.Text)
	}
	// 10 images attempted, 1 failed (fail_key) -> 9 downloaded with .webp extension!
	if len(pMsg.Attachments) != 9 || !strings.HasSuffix(pMsg.Attachments[0].Filename, ".webp") {
		t.Fatalf("expected 9 .webp attachments, got len=%d first=%+v", len(pMsg.Attachments), pMsg.Attachments)
	}

	// 4. File message with path-traversal filename is sanitized at driver boundary.
	fileEv, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_file", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{"sender_id": map[string]any{"open_id": "ou_alice"}, "sender_type": "user"},
			"message": map[string]any{
				"message_id": "om_file", "chat_id": "oc_dm", "chat_type": "p2p",
				"message_type": "file", "content": `{"file_key":"fk_1","file_name":"../../.env"}`,
			},
		},
	})
	_, _ = drv.handleWSData(context.Background(), "event", fileEv)
	drv.wg.Wait()
	fMsg := <-received
	if len(fMsg.Attachments) != 1 || fMsg.Attachments[0].Filename != "env" {
		t.Fatalf("expected sanitized filename 'env', got %+v", fMsg.Attachments)
	}

	// 5. Additional message summaries (audio, media, merge_forward, share_chat, share_user).
	if s := extractFeishuMessageSummary("file", `{"file_name":"report.pdf"}`); s != "[文件: report.pdf]" {
		t.Errorf("unexpected file summary: %q", s)
	}
	if s := extractFeishuMessageSummary("audio", `{}`); s != "[语音消息]" {
		t.Errorf("unexpected audio summary: %q", s)
	}
	if s := extractFeishuMessageSummary("media", `{"file_name":"demo.mp4"}`); s != "[视频: demo.mp4]" {
		t.Errorf("unexpected media summary: %q", s)
	}
	if s := extractFeishuMessageText("merge_forward", `{}`); s != "[合并转发消息]" {
		t.Errorf("unexpected merge_forward text: %q", s)
	}
	if s := extractFeishuMessageText("share_chat", `{"chat_id":"oc_9"}`); !strings.Contains(s, "oc_9") {
		t.Errorf("unexpected share_chat text: %q", s)
	}
	if s := extractFeishuMessageText("share_user", `{"user_id":"ou_9"}`); !strings.Contains(s, "ou_9") {
		t.Errorf("unexpected share_user text: %q", s)
	}
}

func TestFeishuLazySlashCommandFallbackSplittingAndRaceSafety(t *testing.T) {
	var (
		mu             sync.Mutex
		cardKitCreates int
		cardKitFulls   int
		patchBodies    []string
		replyBodies    []string
		sendBodies     []string
		reactions      []string
		seqs           []int
		failCardKit    atomic.Bool
		failStreamFin  atomic.Bool
		failFullFin    atomic.Bool
		recalledReply  atomic.Bool
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cardKitCreates++
		mu.Unlock()
		if failCardKit.Load() {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991672, "msg": "no cardkit permission"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"card_id": "ck_1"}})
	})
	mux.HandleFunc("/open-apis/cardkit/v1/cards/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p struct {
			Sequence int `json:"sequence"`
		}
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		if p.Sequence > 0 {
			seqs = append(seqs, p.Sequence)
		}
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/content") && failStreamFin.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 300309, "msg": "streaming expired"})
			return
		}
		if r.Method == http.MethodPut && !strings.HasSuffix(r.URL.Path, "/content") {
			mu.Lock()
			cardKitFulls++
			mu.Unlock()
			if failFullFin.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 300310, "msg": "card update failed"})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sendBodies = append(sendBodies, string(body))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_send"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/reactions") {
			mu.Lock()
			reactions = append(reactions, string(body))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"reaction_id": "r1"}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
			if recalledReply.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": feishuErrCodeMsgRecalled, "msg": "message recalled"})
				return
			}
			mu.Lock()
			replyBodies = append(replyBodies, string(body))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_reply"}})
			return
		}
		if r.Method == http.MethodPatch {
			mu.Lock()
			patchBodies = append(patchBodies, string(body))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := &config.ChannelConfig{
		Name:      "feishu",
		Type:      config.ChannelTypeFeishu,
		Enabled:   true,
		Domain:    ts.URL,
		AppID:     "app",
		AppSecret: "sec",
		Streaming: true,
	}
	drv := New(cfg, ts.Client())

	// 1. Slash command via Runtime must NOT create a CardKit streaming card or EYES reaction!
	reg := &config.Registry{
		RootDir:    t.TempDir(),
		Models:     map[string]*config.ModelConfig{"m1": {Name: "m1", Provider: config.ProviderOpenAI, Default: true}},
		Agents:     map[string]*config.AgentConfig{"default": {Name: "default", Model: "m1", Default: true}},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{"feishu": cfg},
	}
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		HTTPClient:    ts.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rt.HandleMessage(context.Background(), channel.InboundMessage{
		ChannelName: "feishu", ChannelType: config.ChannelTypeFeishu,
		MessageID: "om_help", ChatID: "oc_1", SenderID: "ou_1", Text: "/help",
	})
	mu.Lock()
	if cardKitCreates != 0 || len(reactions) != 0 || len(replyBodies) != 1 {
		mu.Unlock()
		t.Fatalf("slash command should send 1 static card with 0 CardKit/reactions: ck=%d react=%d replies=%d",
			cardKitCreates, len(reactions), len(replyBodies))
	}
	mu.Unlock()

	// 2. Classic PATCH fallback when CardKit creation is forbidden + Thinking/Subagent + >30 KB splitting + canceled Finish ctx.
	failCardKit.Store(true)
	resp, err := drv.NewResponder(context.Background(), channel.InboundMessage{
		MessageID: "om_fb", ChatID: "oc_1", SenderID: "ou_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.(channel.SessionAwareResponder).OnRunStart("r1", "u1", "s1", "default", "m1")
	resp.OnThinkingDelta("reasoning...")
	resp.OnSubagentStart("coder", "task", 1)
	resp.OnSubagentEnd("coder", nil)

	longText := strings.Repeat("Feishu markdown line for chunking.\n", 1000) // ~35 KB -> 2 chunks
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := resp.Finish(canceledCtx, longText, nil); err != nil {
		t.Fatalf("Finish with canceled ctx should still deliver via WithoutCancel: %v", err)
	}
	mu.Lock()
	if len(patchBodies) < 2 {
		mu.Unlock()
		t.Fatalf("expected classic PATCH updates (tool + finish), got %d", len(patchBodies))
	}
	// Reply 1: /help, Reply 2: initial fallback card, Reply 3: continuation chunk!
	if len(replyBodies) < 3 {
		mu.Unlock()
		t.Fatalf("expected continuation card for >24KB reply, got %d replies", len(replyBodies))
	}
	mu.Unlock()

	// 3. CardKit Finish failure cascades to UpdateCardFull -> new card, and concurrent flushes maintain monotonic sequence!
	failCardKit.Store(false)
	resp2, _ := drv.NewResponder(context.Background(), channel.InboundMessage{
		MessageID: "om_ck", ChatID: "oc_1", SenderID: "ou_1",
	})
	resp2.(channel.SessionAwareResponder).OnRunStart("r2", "u1", "s1", "default", "m1")
	var fwg sync.WaitGroup
	for i := 0; i < 6; i++ {
		fwg.Add(1)
		go func(n int) {
			defer fwg.Done()
			resp2.OnToolCallStart("t", "id", fmt.Sprintf("tool-%d", n))
			resp2.OnTextDelta(fmt.Sprintf("delta-%d ", n))
		}(i)
	}
	fwg.Wait()
	failStreamFin.Store(true)
	failFullFin.Store(true)
	recalledReply.Store(true) // Also verify recalled-parent fallback to SendMessage!
	if err := resp2.Finish(context.Background(), "recovered final answer", nil); err != nil {
		t.Fatalf("CardKit Finish fallback chain should recover cleanly: %v", err)
	}
	mu.Lock()
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			mu.Unlock()
			t.Fatalf("CardKit sequences were not strictly increasing: %v", seqs)
		}
	}
	if cardKitFulls == 0 || len(sendBodies) == 0 || !strings.Contains(sendBodies[len(sendBodies)-1], "recovered final answer") {
		mu.Unlock()
		t.Fatalf("expected UpdateCardFull + SendMessage fallback, fulls=%d sends=%d", cardKitFulls, len(sendBodies))
	}
	mu.Unlock()
}

func TestFeishuApprovalCard2SchemaTimeoutCancelAndIdempotency(t *testing.T) {
	var (
		mu          sync.Mutex
		patchBodies []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPatch {
			mu.Lock()
			patchBodies = append(patchBodies, string(body))
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_apr_card"}})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := &config.ChannelConfig{
		Name:            "feishu-apr",
		Type:            config.ChannelTypeFeishu,
		Domain:          ts.URL,
		AppID:           "app",
		AppSecret:       "sec",
		ApprovalTimeout: 40 * time.Millisecond,
	}
	drv := New(cfg, ts.Client())

	// 1. Validate Card JSON 2.0 approval schema & code-fence safety against triple backticks.
	pending := &channel.PendingApproval{
		ID: "apr_schema_1",
		Request: tools.ApprovalRequest{
			ToolName: "write_file",
			Summary:  "write README.md",
			Detail:   "```go\nfmt.Println()\n```",
		},
	}
	rawCard := buildApprovalCardJSON(pending)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawCard), &parsed); err != nil {
		t.Fatalf("approval card is not valid JSON: %v", err)
	}
	if parsed["schema"] != "2.0" {
		t.Fatalf("expected schema 2.0, got %v", parsed["schema"])
	}
	if strings.Contains(rawCard, `"tag":"action"`) {
		t.Fatalf("Card JSON 2.0 must not use deprecated tag:action: %s", rawCard)
	}
	if !strings.Contains(rawCard, `"column_set"`) || !strings.Contains(rawCard, `"behaviors"`) || !strings.Contains(rawCard, `"btn_approve_once"`) {
		t.Fatalf("expected column_set + element_id + behaviors callback in Card 2.0: %s", rawCard)
	}
	if !strings.Contains(rawCard, "````\\n```go") {
		t.Fatalf("expected 4-backtick fence protecting triple backticks in Detail: %s", rawCard)
	}

	// 2. Timeout triggers OnTimeout -> patches card removing buttons + caches late click response.
	resp, _ := drv.NewResponder(context.Background(), channel.InboundMessage{
		MessageID: "om_1", ChatID: "oc_1", SenderID: "ou_alice",
	})
	approver := resp.(channel.ApprovalCapableResponder).Approver("sess1", "ou_alice", false)
	allowed, err := approver.Approve(context.Background(), tools.ApprovalRequest{ToolName: "bash", Summary: "ls"})
	if allowed || !errors.Is(err, channel.ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout, got allowed=%v err=%v", allowed, err)
	}
	mu.Lock()
	if len(patchBodies) != 1 || !strings.Contains(patchBodies[0], "已超时") {
		mu.Unlock()
		t.Fatalf("expected timed-out approval card to be patched, got %v", patchBodies)
	}
	mu.Unlock()

	// 3. Cancel triggers OnCancel -> patches card removing buttons.
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	allowed, err = approver.Approve(cancelCtx, tools.ApprovalRequest{ToolName: "bash", Summary: "pwd"})
	if allowed || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got allowed=%v err=%v", allowed, err)
	}
	mu.Lock()
	if len(patchBodies) != 2 || !strings.Contains(patchBodies[1], "已取消") {
		mu.Unlock()
		t.Fatalf("expected canceled approval card to be patched, got %v", patchBodies)
	}
	mu.Unlock()

	// 4. Duplicate card.action.trigger retry is idempotent; unauthorized operator rejected; invalid decision handled.
	p2 := drv.broker.Register("sess2", "ou_alice", false, tools.ApprovalRequest{ToolName: "bash", Summary: "echo ok"})
	unauthPayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_unauth"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_intruder"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": p2.ID, "decision": "once"}},
		},
	})
	unauthResp, _ := drv.handleCardAction("ev_unauth", unauthPayload)
	if !strings.Contains(string(unauthResp), "无权") {
		t.Fatalf("expected unauthorized toast, got %s", string(unauthResp))
	}

	invalidDecPayload, _ := json.Marshal(map[string]any{
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_alice"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": p2.ID, "decision": "bogus"}},
		},
	})
	invResp, _ := drv.handleCardAction("", invalidDecPayload)
	if !strings.Contains(string(invResp), "无效") {
		t.Fatalf("expected invalid decision toast, got %s", string(invResp))
	}

	okPayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_ok_1"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_alice"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": p2.ID, "decision": "session"}},
		},
	})
	firstResp, _ := drv.handleCardAction("ev_ok_1", okPayload)
	if !strings.Contains(string(firstResp), "本会话始终允许") {
		t.Fatalf("expected session approval response, got %s", string(firstResp))
	}
	// Retry with same event_id returns exact cached response!
	retryResp, _ := drv.handleCardAction("ev_ok_1", okPayload)
	if !bytes.Equal(firstResp, retryResp) {
		t.Fatalf("expected idempotent retry response, got %s vs %s", string(retryResp), string(firstResp))
	}
	// Different event_id clicking already-resolved approval returns cached card rather than error!
	lateResp, _ := drv.handleCardAction("ev_ok_2", okPayload)
	if !bytes.Equal(firstResp, lateResp) {
		t.Fatalf("expected cached resolved card on late click, got %s", string(lateResp))
	}
	// OnSessionReset clears sticky session approvals.
	drv.OnSessionReset("sess2")
	if drv.broker.IsSessionAllowed("sess2", "bash") {
		t.Fatal("expected OnSessionReset to clear sticky approval")
	}
}

func TestFeishuToolsThreadHistoryMembersAndLongCardSplit(t *testing.T) {
	var (
		mu          sync.Mutex
		historyURL  string
		cardPosts   int
		reactCalled bool
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/im/v1/files", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"file_key": "fk_tool"}})
	})
	mux.HandleFunc("/open-apis/im/v1/images", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"image_key": "ik_tool"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			mu.Lock()
			historyURL = r.URL.RawQuery
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{}}})
			return
		}
		mu.Lock()
		cardPosts++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_m"}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reactions") {
			mu.Lock()
			reactCalled = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"reaction_id": "r1"}})
			return
		}
		mu.Lock()
		cardPosts++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_r"}})
	})
	mux.HandleFunc("/open-apis/im/v1/chats/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"items": []any{map[string]any{"member_id": "ou_1", "name": "Alice"}},
			},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cfg := &config.ChannelConfig{
		Name: "feishu", Type: config.ChannelTypeFeishu, Domain: ts.URL, AppID: "a", AppSecret: "s",
	}
	drv := New(cfg, ts.Client())
	inbound := channel.InboundMessage{
		MessageID:     "om_u1",
		ChatID:        "oc_grp",
		IsGroup:       true,
		DriverContext: feishuThreadMeta{threadID: "omt_thread_1"},
	}

	h := &feishuTurnHandles{driver: drv, inbound: inbound}
	if _, err := h.SendFile(context.Background(), "a.txt", []byte("hi"), "text/plain"); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if _, err := h.SendImage(context.Background(), "a.png", []byte("png"), "image/png"); err != nil {
		t.Fatalf("SendImage: %v", err)
	}
	if err := h.React(context.Background(), "om_u1", "thumbsup"); err != nil {
		t.Fatalf("React: %v", err)
	}
	if _, err := h.ReadHistory(context.Background(), 10); err != nil {
		t.Fatalf("ReadHistory: %v", err)
	}

	mu.Lock()
	if !strings.Contains(historyURL, "container_id_type=thread") || !strings.Contains(historyURL, "container_id=omt_thread_1") {
		mu.Unlock()
		t.Fatalf("expected thread history query, got %q", historyURL)
	}
	if !reactCalled {
		mu.Unlock()
		t.Fatal("expected React API call")
	}
	mu.Unlock()

	// List members tool.
	lm := &feishuListMembersTool{driver: drv, chatID: "oc_grp"}
	res, err := lm.Execute(context.Background(), nil, json.RawMessage(`{"limit":10}`))
	if err != nil || res.IsError || len(res.Parts) == 0 || !strings.Contains(res.Parts[0].Text, "Alice") {
		t.Fatalf("feishuListMembersTool failed: res=%+v err=%v", res, err)
	}

	// Oversized card tool splits across multiple cards cleanly!
	sc := &feishuSendCardTool{driver: drv, inbound: inbound}
	bigMD := strings.Repeat("Card body paragraph line.\n", 1200)
	args, _ := json.Marshal(map[string]string{"title": "Big", "color": "invalid-color", "markdown": bigMD})
	before := cardPosts
	res, err = sc.Execute(context.Background(), nil, args)
	if err != nil || res.IsError || len(res.Parts) == 0 || !strings.Contains(res.Parts[0].Text, "in 2 parts") {
		t.Fatalf("expected 2-part card split, got res=%+v err=%v", res, err)
	}
	if cardPosts-before != 2 {
		t.Fatalf("expected 2 posted cards, got %d", cardPosts-before)
	}
	if sum, _ := lm.Summarize(nil); lm.Mutating() || sum == "" {
		t.Fatalf("unexpected list_members metadata")
	}
}

func TestFeishuHelpersEdgeCases(t *testing.T) {
	// 1. postMentionsUserID & unwrapPostContent (direct content + arbitrary locale fallback).
	postDirect := `{"content":[[{"tag":"at","user_id":"ou_bot","user_name":"Bot"},{"tag":"text","text":" hi"}]]}`
	if !postMentionsUserID(postDirect, "ou_bot") || postMentionsUserID(postDirect, "ou_other") {
		t.Fatal("postMentionsUserID direct check failed")
	}
	postFr := `{"fr_fr":{"title":"Bonjour","content":[[{"tag":"md","text":"**salut**"}]]}}`
	if got := extractFeishuMessageText("post", postFr); !strings.Contains(got, "Bonjour") || !strings.Contains(got, "**salut**") {
		t.Fatalf("unexpected fr_fr post text: %q", got)
	}

	// 2. Card 1.0 & nested interactive card text extraction.
	card1 := `{"header":{"title":{"content":"Alert"}},"elements":[{"tag":"div","text":{"content":"Body"},"fields":[{"text":{"content":"Field1"}}]},{"tag":"column_set","columns":[{"tag":"column","elements":[{"tag":"plain_text","content":"ColText"}]}]}]}`
	gotCard := extractInteractiveCardText(card1)
	for _, want := range []string{"Alert", "Body", "Field1", "ColText"} {
		if !strings.Contains(gotCard, want) {
			t.Fatalf("missing %q in extracted card text: %q", want, gotCard)
		}
	}

	// 3. truncateStreamingMarkdown & buildCardSummary & extFromContentType.
	huge := strings.Repeat("中文行内容测试\n", 4000)
	trunc := truncateStreamingMarkdown(huge, 200)
	if len(trunc) > 200 || !strings.Contains(trunc, "分段发送") {
		t.Fatalf("unexpected streaming truncation: len=%d", len(trunc))
	}
	if sum := buildCardSummary(strings.Repeat("a", 200)); len(sum) > 125 || !strings.HasSuffix(sum, "…") {
		t.Fatalf("unexpected card summary: %q", sum)
	}
	if buildCardSummary("   \n  ") != "回复已完成" {
		t.Fatal("unexpected empty summary fallback")
	}
	for ct, want := range map[string]string{
		"image/jpeg; charset=utf-8": ".jpg",
		"image/gif":                 ".gif",
		"image/bmp":                 ".bmp",
		"image/png":                 ".png",
		"application/octet-stream":  ".png",
	} {
		if got := extFromContentType(ct); got != want {
			t.Errorf("extFromContentType(%q) = %q, want %q", ct, got, want)
		}
	}

	// 4. apiClient.retryWait respects x-ogw-ratelimit-reset and Retry-After headers.
	c := newAPIClient("https://example.com", "a", "b", nil)
	defer c.Close()
	r1 := &http.Response{Header: http.Header{"X-Ogw-Ratelimit-Reset": []string{"3"}}}
	if got := c.retryWait(r1, 0); got != 3*time.Second {
		t.Fatalf("expected 3s from x-ogw-ratelimit-reset, got %s", got)
	}
	r2 := &http.Response{Header: http.Header{"Retry-After": []string{"2"}}}
	if got := c.retryWait(r2, 0); got != 2*time.Second {
		t.Fatalf("expected 2s from Retry-After, got %s", got)
	}
	r3 := &http.Response{Header: http.Header{"X-Ogw-Ratelimit-Reset": []string{"999"}}}
	if got := c.retryWait(r3, 0); got != feishuMaxRetryWait {
		t.Fatalf("expected clamped max retry wait %s, got %s", feishuMaxRetryWait, got)
	}

	// 5. wsClient backoff/pong timeout & panic recovery.
	ws := newWSClient("", "https://example.com/", "a", "b", nil, nil)
	if ws.effectivePongTimeout(120*time.Second) != wsMaxPongWait {
		t.Fatalf("unexpected pong timeout for 120s: %s", ws.effectivePongTimeout(120*time.Second))
	}
	if ws.effectivePongTimeout(10*time.Millisecond) != wsMinPongWait {
		t.Fatalf("unexpected min pong timeout: %s", ws.effectivePongTimeout(10*time.Millisecond))
	}
	ws.reconnectIntervalSec = 5
	ws.reconnectNonceSec = 3
	if base := ws.effectiveBaseBackoff(2*time.Second, 60*time.Second); base != 5*time.Second {
		t.Fatalf("expected server ReconnectInterval=5s, got %s", base)
	}
	if w := ws.jitteredWait(5*time.Second, 60*time.Second); w < 5*time.Second || w > 8*time.Second {
		t.Fatalf("expected nonce-jittered wait in [5s,8s], got %s", w)
	}
	var recovered string
	ws.setLogger(func(format string, args ...any) { recovered = fmt.Sprintf(format, args...) })
	func() {
		defer ws.recoverPanic("unit-test")
		panic("simulated panic")
	}()
	if !strings.Contains(recovered, "simulated panic") {
		t.Fatalf("expected recoverPanic to log panic, got %q", recovered)
	}
}

func TestCleanFeishuMentionsTenPlusUsers(t *testing.T) {
	mentions := make([]feishuMention, 0, 11)
	for i := 1; i <= 11; i++ {
		m := feishuMention{
			Key:  fmt.Sprintf("@_user_%d", i),
			Name: fmt.Sprintf("User%d", i),
		}
		m.ID.OpenID = fmt.Sprintf("ou_%d", i)
		mentions = append(mentions, m)
	}
	// Bot is @_user_1; @_user_10 and @_user_11 must NOT be partially matched by @_user_1!
	mentions[0].Name = "WeftBot"
	got := cleanFeishuMentions("@_user_1 ping @_user_10, @_user_11, and @_user_2", mentions, "ou_1")
	want := "ping @User10, @User11, and @User2"
	if got != want {
		t.Fatalf("bot=@_user_1: got %q, want %q", got, want)
	}

	// Reverse order: @_user_10 appears before @_user_1, and bot is @_user_10.
	got2 := cleanFeishuMentions("@_user_10 ask @_user_1 and @_user_11", mentions, "ou_10")
	want2 := "ask @WeftBot and @User11"
	if got2 != want2 {
		t.Fatalf("bot=@_user_10: got %q, want %q", got2, want2)
	}
}

func TestFeishuAgentApprovalUsersSeparateInteractiveCards(t *testing.T) {
	type sentRecord struct {
		receiveIDType string
		receiveID     string
		msgType       string
		content       string
		msgID         string
	}
	var (
		mu       sync.Mutex
		sent     []sentRecord
		patches  map[string]string = make(map[string]string)
		msgSeq   int
		firstApr = make(chan string, 1)
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 7200})
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReceiveID string `json:"receive_id"`
			MsgType   string `json:"msg_type"`
			Content   string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		msgSeq++
		msgID := fmt.Sprintf("om_apr_%d", msgSeq)
		sent = append(sent, sentRecord{
			receiveIDType: r.URL.Query().Get("receive_id_type"),
			receiveID:     body.ReceiveID,
			msgType:       body.MsgType,
			content:       body.Content,
			msgID:         msgID,
		})
		if len(sent) == 2 {
			// Extract approval ID from card callback value.
			var card map[string]any
			_ = json.Unmarshal([]byte(body.Content), &card)
			if b, ok := card["body"].(map[string]any); ok {
				if els, ok := b["elements"].([]any); ok && len(els) > 1 {
					if cs, ok := els[1].(map[string]any); ok {
						if cols, ok := cs["columns"].([]any); ok && len(cols) > 0 {
							col0 := cols[0].(map[string]any)
							btn := col0["elements"].([]any)[0].(map[string]any)
							bh := btn["behaviors"].([]any)[0].(map[string]any)
							val := bh["value"].(map[string]any)
							if id, _ := val["weft_approval_id"].(string); id != "" {
								select {
								case firstApr <- id:
								default:
								}
							}
						}
					}
				}
			}
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": msgID}})
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			msgID := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			patches[msgID] = body.Content
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	drv := New(&config.ChannelConfig{
		Name:            "feishu-ops",
		Type:            config.ChannelTypeFeishu,
		Domain:          srv.URL,
		AppID:           "cli_a",
		AppSecret:       "sec",
		ApprovalTimeout: 2 * time.Second,
	}, srv.Client())
	defer drv.Close()

	resp, err := drv.NewResponder(context.Background(), channel.InboundMessage{
		ChannelName: "feishu-ops",
		MessageID:   "om_user_1",
		ChatID:      "oc_dm_dev",
		SenderID:    "ou_dev",
	})
	if err != nil {
		t.Fatal(err)
	}
	uReq := resp.(channel.UserApprovalCapableResponder).UserApprovalRequester("sess_1", "ou_dev", false)

	resCh := make(chan struct {
		res tools.UserApprovalResult
		err error
	}, 1)
	go func() {
		r, e := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
			AgentName:     "ops",
			ApprovalUsers: []string{"ou_lead1", "ou_lead2"},
			Title:         "Delete production database",
			Reason:        "User ou_dev requested cleanup",
			Details:       "DROP DATABASE prod;",
		})
		resCh <- struct {
			res tools.UserApprovalResult
			err error
		}{r, e}
	}()

	aprID := <-firstApr

	// Verify 2 separate DM interactive cards were sent with receive_id_type=open_id.
	mu.Lock()
	if len(sent) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 separate cards sent, got %d", len(sent))
	}
	if sent[0].receiveIDType != "open_id" || sent[0].receiveID != "ou_lead1" || sent[1].receiveIDType != "open_id" || sent[1].receiveID != "ou_lead2" {
		mu.Unlock()
		t.Fatalf("unexpected card recipients: %+v", sent)
	}
	if !strings.Contains(sent[0].content, "敏感操作审批请求") || !strings.Contains(sent[0].content, "DROP DATABASE prod;") || strings.Contains(sent[0].content, "本会话允许") {
		mu.Unlock()
		t.Fatalf("unexpected user approval card JSON: %s", sent[0].content)
	}
	msgID2 := sent[1].msgID
	mu.Unlock()

	// Unauthorized click by requester (ou_dev) must be rejected!
	unauthPayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_u_unauth"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_dev"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": aprID, "decision": "once"}},
		},
	})
	unauthResp, _ := drv.handleCardAction("ev_u_unauth", unauthPayload)
	if !strings.Contains(string(unauthResp), "无权") {
		t.Fatalf("requester not in approval_users must be rejected, got %s", string(unauthResp))
	}

	// Authorized click by ou_lead1 approves and updates card in place; ou_lead2's card is patched!
	okPayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_u_ok"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_lead1"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": aprID, "decision": "once"}},
		},
	})
	okResp, _ := drv.handleCardAction("ev_u_ok", okPayload)
	if !strings.Contains(string(okResp), "✅ 已批准") || !strings.Contains(string(okResp), "ou_lead1") {
		t.Fatalf("unexpected approve callback response: %s", string(okResp))
	}

	out := <-resCh
	if out.err != nil || !out.res.Approved || out.res.ApproverID != "ou_lead1" {
		t.Fatalf("expected approved by ou_lead1, got res=%+v err=%v", out.res, out.err)
	}

	// Sibling approver's card (msgID2) must have been patched with the resolved card!
	mu.Lock()
	patched2 := patches[msgID2]
	mu.Unlock()
	if !strings.Contains(patched2, "✅ 已批准") || !strings.Contains(patched2, "ou_lead1") {
		t.Fatalf("expected ou_lead2 card %s to be patched, got %q", msgID2, patched2)
	}

	// Late click by ou_lead2 returns cached resolved card.
	latePayload, _ := json.Marshal(map[string]any{
		"header": map[string]any{"event_id": "ev_u_late"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_lead2"},
			"action":   map[string]any{"value": map[string]any{"weft_approval_id": aprID, "decision": "deny"}},
		},
	})
	lateResp, _ := drv.handleCardAction("ev_u_late", latePayload)
	if !bytes.Equal(lateResp, okResp) {
		t.Fatalf("expected cached resolved card on late click, got %s", string(lateResp))
	}

	// Verify inferFeishuReceiveIDType + timeout patches all sent cards.
	if inferFeishuReceiveIDType("emp_99") != "user_id" || inferFeishuReceiveIDType("on_union") != "union_id" || inferFeishuReceiveIDType("oc_grp") != "chat_id" {
		t.Fatal("unexpected inferFeishuReceiveIDType mapping")
	}
	drv.cfg.ApprovalTimeout = 40 * time.Millisecond
	tRes, tErr := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
		AgentName:     "ops",
		ApprovalUsers: []string{"emp_99"},
		Title:         "Timeout test",
		Reason:        "Wait timeout",
	})
	if tRes.Approved || !errors.Is(tErr, tools.ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout, got res=%+v err=%v", tRes, tErr)
	}
	mu.Lock()
	lastSent := sent[len(sent)-1]
	timeoutPatch := patches[lastSent.msgID]
	mu.Unlock()
	if lastSent.receiveIDType != "user_id" || !strings.Contains(timeoutPatch, "已超时") {
		t.Fatalf("expected user_id delivery and timeout patch, got lastSent=%+v patch=%q", lastSent, timeoutPatch)
	}
}
