package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

// mockDingTalkServer simulates DingTalk New OpenAPI, OAPI, sessionWebhook, media CDN,
// and the Stream Mode WebSocket gateway in a single httptest.Server.
type mockDingTalkServer struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex

	// Stream WebSocket state
	wsConn      *websocket.Conn
	wsConnected chan struct{}
	acks        []streamResponse
	ackCh       chan streamResponse

	// Recorded HTTP calls
	v1TokenCalls   int
	oapiTokenCalls int
	expireFirstV1  bool
	expireFirstOA  bool
	failCreateCard bool

	webhookCalls   []map[string]any
	otoCalls       []map[string]any
	groupCalls     []map[string]any
	cardCreates    []map[string]any
	cardStreams    []map[string]any
	cardUpdates    []map[string]any
	mediaUploads   []string
	mediaPayload   map[string][]byte
	downloadCodes  map[string]string // downloadCode -> path
}

func newMockDingTalkServer(t *testing.T) *mockDingTalkServer {
	t.Helper()
	m := &mockDingTalkServer{
		t:             t,
		wsConnected:   make(chan struct{}, 4),
		ackCh:         make(chan streamResponse, 32),
		mediaPayload:  make(map[string][]byte),
		downloadCodes: make(map[string]string),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.0/oauth2/accessToken", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.v1TokenCalls++
		call := m.v1TokenCalls
		m.mu.Unlock()
		tok := "v1_tok_" + string(rune('0'+call))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken": tok,
			"expireIn":    7200,
		})
	})

	mux.HandleFunc("/gettoken", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.oapiTokenCalls++
		call := m.oapiTokenCalls
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errcode":      0,
			"errmsg":       "ok",
			"access_token": "oapi_tok_" + string(rune('0'+call)),
			"expires_in":   7200,
		})
	})

	mux.HandleFunc("/v1.0/gateway/connections/open", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["clientId"] == "" || req["clientSecret"] == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"InvalidClient","message":"bad credentials"}`))
			return
		}
		wsURL := "ws" + strings.TrimPrefix(m.srv.URL, "http") + "/stream"
		_ = json.NewEncoder(w).Encode(map[string]string{
			"endpoint": wsURL,
			"ticket":   "mock_ticket_1",
		})
	})

	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ticket") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		m.mu.Lock()
		m.wsConn = conn
		m.mu.Unlock()
		select {
		case m.wsConnected <- struct{}{}:
		default:
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var ack streamResponse
			if json.Unmarshal(raw, &ack) == nil {
				m.mu.Lock()
				m.acks = append(m.acks, ack)
				m.mu.Unlock()
				select {
				case m.ackCh <- ack:
				default:
				}
			}
		}
	})

	mux.HandleFunc("/session-webhook", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.webhookCalls = append(m.webhookCalls, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "errmsg": "ok"})
	})

	mux.HandleFunc("/v1.0/robot/oToMessages/batchSend", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.otoCalls = append(m.otoCalls, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"processQueryKey": "pqk_oto"})
	})

	mux.HandleFunc("/v1.0/robot/groupMessages/send", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.groupCalls = append(m.groupCalls, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"processQueryKey": "pqk_grp"})
	})

	mux.HandleFunc("/v1.0/robot/messageFiles/download", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		var req struct {
			DownloadCode string `json:"downloadCode"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		p := m.downloadCodes[req.DownloadCode]
		m.mu.Unlock()
		if p == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalidParameter","message":"unknown downloadCode"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"downloadUrl": m.srv.URL + p,
		})
	})

	mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		data, ok := m.mediaPayload[r.URL.Path]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="from_header.bin"`)
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/media/upload", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		if m.expireFirstOA {
			m.expireFirstOA = false
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 40014, "errmsg": "invalid access_token"})
			return
		}
		m.mu.Unlock()

		f, hdr, err := r.FormFile("media")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(f)
		f.Close()
		m.mu.Lock()
		m.mediaUploads = append(m.mediaUploads, r.URL.Query().Get("type")+":"+hdr.Filename+":"+string(rune('0'+len(data))))
		idx := len(m.mediaUploads)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errcode":  0,
			"errmsg":   "ok",
			"media_id": "@lAD_media_" + string(rune('0'+idx)),
		})
	})

	mux.HandleFunc("/v1.0/card/instances/createAndDeliver", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		m.mu.Lock()
		fail := m.failCreateCard
		m.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"Forbidden.AccessDenied","message":"missing Card.Instance.Write"}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.cardCreates = append(m.cardCreates, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"outTrackId": body["outTrackId"]}})
	})

	mux.HandleFunc("/v1.0/card/streaming", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.cardStreams = append(m.cardStreams, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	})

	mux.HandleFunc("/v1.0/card/instances", func(w http.ResponseWriter, r *http.Request) {
		if !m.checkV1Auth(w, r) {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.cardUpdates = append(m.cardUpdates, body)
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	})

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockDingTalkServer) checkV1Auth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("x-acs-dingtalk-access-token") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"InvalidAuthentication","message":"missing token"}`))
		return false
	}
	m.mu.Lock()
	if m.expireFirstV1 {
		m.expireFirstV1 = false
		m.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"InvalidAuthentication","message":"token expired"}`))
		return false
	}
	m.mu.Unlock()
	return true
}

func (m *mockDingTalkServer) pushFrame(frame streamFrame) {
	m.t.Helper()
	m.mu.Lock()
	conn := m.wsConn
	m.mu.Unlock()
	if conn == nil {
		m.t.Fatal("websocket not connected")
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		m.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		m.t.Fatalf("pushFrame write failed: %v", err)
	}
}

func (m *mockDingTalkServer) waitAck(t *testing.T) streamResponse {
	t.Helper()
	select {
	case ack := <-m.ackCh:
		return ack
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream ACK")
		return streamResponse{}
	}
}

func (m *mockDingTalkServer) config() *config.ChannelConfig {
	return &config.ChannelConfig{
		Name:            "ding",
		Type:            config.ChannelTypeDingTalk,
		Enabled:         true,
		Streaming:       true,
		Approval:        config.ChannelApprovalAsk,
		GroupPolicy:     config.GroupPolicyMention,
		ApprovalTimeout: 5 * time.Second,
		ClientID:        "ding_client_id",
		ClientSecret:    "ding_client_secret",
		APIURL:          m.srv.URL,
		OAPIURL:         m.srv.URL,
	}
}

func TestStreamPingBotMessageAndMarkdownReply(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	d := New(cfg, srv.srv.Client())
	d.ws.initialBackoff = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotMsg := make(chan channel.InboundMessage, 4)
	go func() {
		_ = d.Start(ctx, func(_ context.Context, msg channel.InboundMessage) {
			gotMsg <- msg
		})
	}()
	defer d.Close()

	select {
	case <-srv.wsConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dingtalk stream connect")
	}

	// 1. Verify SYSTEM/ping echoes opaque payload and messageId verbatim.
	srv.pushFrame(streamFrame{
		SpecVersion: "1.0",
		Type:        "SYSTEM",
		Headers: map[string]string{
			"topic":     "ping",
			"messageId": "ping_msg_1",
		},
		Data: `{"opaque":"ping-opaque-42"}`,
	})
	ack := srv.waitAck(t)
	if ack.Code != 200 || ack.Headers["messageId"] != "ping_msg_1" || ack.Data != `{"opaque":"ping-opaque-42"}` {
		t.Fatalf("unexpected ping ACK: %+v", ack)
	}

	// 2. Push a DM text message with a valid sessionWebhook.
	dmPayload, _ := json.Marshal(map[string]any{
		"msgId":                     "dm_1",
		"createAt":                  time.Now().UnixMilli(),
		"conversationId":            "cid_dm_1",
		"conversationType":          "1",
		"robotCode":                 "ding_client_id",
		"msgtype":                   "text",
		"senderStaffId":             "staff_alice",
		"senderId":                  "$:LWCP_v1:$alice",
		"senderNick":                "Alice",
		"sessionWebhook":            srv.srv.URL + "/session-webhook",
		"sessionWebhookExpiredTime": time.Now().Add(10 * time.Minute).UnixMilli(),
		"text":                      map[string]string{"content": "hello dingtalk"},
	})
	srv.pushFrame(streamFrame{
		SpecVersion: "1.0",
		Type:        "CALLBACK",
		Headers: map[string]string{
			"topic":     topicBotMessage,
			"messageId": "cb_dm_1",
		},
		Data: string(dmPayload),
	})
	ack = srv.waitAck(t)
	if ack.Code != 200 || ack.Headers["messageId"] != "cb_dm_1" {
		t.Fatalf("unexpected bot callback ACK: %+v", ack)
	}

	var in channel.InboundMessage
	select {
	case in = <-gotMsg:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inbound DM message")
	}
	if in.ChannelType != config.ChannelTypeDingTalk || in.SenderID != "staff_alice" || in.SenderName != "Alice" || in.IsGroup || in.Text != "hello dingtalk" {
		t.Fatalf("unexpected inbound DM: %+v", in)
	}

	// Duplicate msgId must be ignored.
	srv.pushFrame(streamFrame{
		SpecVersion: "1.0",
		Type:        "CALLBACK",
		Headers:     map[string]string{"topic": topicBotMessage, "messageId": "cb_dm_1_dup"},
		Data:        string(dmPayload),
	})
	_ = srv.waitAck(t)
	select {
	case dup := <-gotMsg:
		t.Fatalf("expected duplicate msgId to be dropped, got %+v", dup)
	case <-time.After(150 * time.Millisecond):
	}

	// Finish responder replies via sessionWebhook (Markdown).
	resp, err := d.NewResponder(context.Background(), in)
	if err != nil {
		t.Fatalf("NewResponder failed: %v", err)
	}
	if err := resp.Finish(context.Background(), "# Greeting\n\nHi from weft!", nil); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	srv.mu.Lock()
	whCount := len(srv.webhookCalls)
	srv.mu.Unlock()
	if whCount != 1 {
		t.Fatalf("expected 1 sessionWebhook call, got %d", whCount)
	}

	// 3. Expired sessionWebhook falls back to OpenAPI group send.
	grpPayload, _ := json.Marshal(map[string]any{
		"msgId":                     "grp_1",
		"conversationId":            "cid_group_1",
		"conversationType":          "2",
		"msgtype":                   "text",
		"senderStaffId":             "staff_bob",
		"senderNick":                "Bob",
		"sessionWebhook":            srv.srv.URL + "/session-webhook",
		"sessionWebhookExpiredTime": time.Now().Add(-1 * time.Minute).UnixMilli(),
		"text":                      map[string]string{"content": "@WeftBot check status"},
	})
	srv.pushFrame(streamFrame{
		SpecVersion: "1.0",
		Type:        "CALLBACK",
		Headers:     map[string]string{"topic": topicBotMessage, "messageId": "cb_grp_1"},
		Data:        string(grpPayload),
	})
	_ = srv.waitAck(t)

	var grpIn channel.InboundMessage
	select {
	case grpIn = <-gotMsg:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inbound group message")
	}
	if !grpIn.IsGroup || grpIn.ChatID != "cid_group_1" || grpIn.Text != "check status" {
		t.Fatalf("unexpected inbound group msg: %+v", grpIn)
	}

	grpResp, _ := d.NewResponder(context.Background(), grpIn)
	if err := grpResp.Finish(context.Background(), "All systems operational.", nil); err != nil {
		t.Fatalf("group Finish failed: %v", err)
	}
	srv.mu.Lock()
	grpCalls := len(srv.groupCalls)
	srv.mu.Unlock()
	if grpCalls != 1 {
		t.Fatalf("expected 1 OpenAPI group send fallback, got %d", grpCalls)
	}
}

func TestInboundRichTextFileAudioAndACL(t *testing.T) {
	srv := newMockDingTalkServer(t)
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	srv.mediaPayload["/files/pic1"] = pngBytes
	srv.mediaPayload["/files/doc1"] = []byte("hello report content")
	srv.downloadCodes["dc_pic1"] = "/files/pic1"
	srv.downloadCodes["dc_doc1"] = "/files/doc1"

	cfg := srv.config()
	cfg.AllowUsers = []string{"staff_allowed"}
	d := New(cfg, srv.srv.Client())

	gotMsg := make(chan channel.InboundMessage, 4)
	d.mu.Lock()
	d.onMsg = func(_ context.Context, msg channel.InboundMessage) { gotMsg <- msg }
	d.mu.Unlock()

	// Unauthorized user must be dropped before media download.
	unauthRaw, _ := json.Marshal(map[string]any{
		"msgId":            "m_unauth",
		"conversationType": "1",
		"senderStaffId":    "staff_intruder",
		"msgtype":          "picture",
		"content":          map[string]string{"downloadCode": "dc_pic1"},
	})
	d.handleBotMessage(context.Background(), string(unauthRaw))
	select {
	case msg := <-gotMsg:
		t.Fatalf("expected unauthorized message dropped, got %+v", msg)
	default:
	}

	// RichText with text + embedded picture.
	rtRaw, _ := json.Marshal(map[string]any{
		"msgId":            "m_rt",
		"conversationId":   "cid_1",
		"conversationType": "1",
		"senderStaffId":    "staff_allowed",
		"msgtype":          "richText",
		"content": map[string]any{
			"richText": []map[string]string{
				{"text": "inspect this image"},
				{"type": "picture", "downloadCode": "dc_pic1"},
			},
		},
	})
	d.handleBotMessage(context.Background(), string(rtRaw))
	in := <-gotMsg
	if in.Text != "inspect this image" || len(in.Attachments) != 1 || in.Attachments[0].Kind != "image" || !bytes.Equal(in.Attachments[0].Data, pngBytes) {
		t.Fatalf("unexpected richText inbound: text=%q atts=%d", in.Text, len(in.Attachments))
	}

	// File attachment with fileName.
	fileRaw, _ := json.Marshal(map[string]any{
		"msgId":            "m_file",
		"conversationId":   "cid_1",
		"conversationType": "1",
		"senderStaffId":    "staff_allowed",
		"msgtype":          "file",
		"content":          map[string]string{"downloadCode": "dc_doc1", "fileName": "report.txt"},
	})
	d.handleBotMessage(context.Background(), string(fileRaw))
	fin := <-gotMsg
	if len(fin.Attachments) != 1 || fin.Attachments[0].Filename != "report.txt" || string(fin.Attachments[0].Data) != "hello report content" {
		t.Fatalf("unexpected file inbound: %+v", fin.Attachments)
	}

	// Audio with speech recognition uses recognition text directly.
	audioRaw, _ := json.Marshal(map[string]any{
		"msgId":            "m_audio",
		"conversationId":   "cid_1",
		"conversationType": "1",
		"senderStaffId":    "staff_allowed",
		"msgtype":          "audio",
		"content":          map[string]string{"recognition": "deploy staging now"},
	})
	d.handleBotMessage(context.Background(), string(audioRaw))
	ain := <-gotMsg
	if ain.Text != "deploy staging now" {
		t.Fatalf("unexpected audio recognition text: %q", ain.Text)
	}
}

func TestAICardStreamingAndFallback(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	cfg.CardTemplateID = "382e4302-551d-4880-bf29-a30acfab2e71.schema"
	cfg.CardTemplateKey = "content"
	d := New(cfg, srv.srv.Client())

	in := channel.InboundMessage{
		ChannelName:   cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		ChatID:        "cid_dm",
		SenderID:      "staff_alice",
		DriverContext: dingtalkTurnMeta{sessionWebhook: srv.srv.URL + "/session-webhook"},
	}

	// Instant slash command (Finish without OnRunStart) must NOT create an AI Card.
	slashResp, _ := d.NewResponder(context.Background(), in)
	if err := slashResp.Finish(context.Background(), "Your ID is `staff_alice`", nil); err != nil {
		t.Fatalf("slash Finish failed: %v", err)
	}
	srv.mu.Lock()
	if len(srv.cardCreates) != 0 || len(srv.webhookCalls) != 1 {
		srv.mu.Unlock()
		t.Fatalf("expected 0 card creates and 1 webhook reply for slash command, got creates=%d wh=%d", len(srv.cardCreates), len(srv.webhookCalls))
	}
	srv.mu.Unlock()

	// Real LLM turn: OnRunStart creates AI Card, deltas stream, Finish finalizes.
	resp, _ := d.NewResponder(context.Background(), in)
	resp.(channel.SessionAwareResponder).OnRunStart("run_1", "u1", "s1", "default", "m1")
	resp.OnToolCallStart("t1", "bash", "ls -la")
	resp.OnTextDelta("Hello ")
	resp.OnTextDelta("World!")
	if err := resp.Finish(context.Background(), "Hello World!", nil); err != nil {
		t.Fatalf("AI Card Finish failed: %v", err)
	}

	srv.mu.Lock()
	creates := len(srv.cardCreates)
	streams := len(srv.cardStreams)
	updates := len(srv.cardUpdates)
	var lastStream map[string]any
	if streams > 0 {
		lastStream = srv.cardStreams[streams-1]
	}
	srv.mu.Unlock()
	if creates != 1 || streams < 1 || updates != 1 {
		t.Fatalf("expected 1 create, >=1 streams, 1 update; got creates=%d streams=%d updates=%d", creates, streams, updates)
	}
	if lastStream["isFinalize"] != true || lastStream["isFull"] != true || lastStream["content"] != "Hello World!" {
		t.Fatalf("unexpected final stream frame: %+v", lastStream)
	}

	// When createAndDeliver fails (e.g. missing Card.Instance.Write), fall back cleanly to Markdown.
	srv.mu.Lock()
	srv.failCreateCard = true
	beforeWH := len(srv.webhookCalls)
	srv.mu.Unlock()

	fbResp, _ := d.NewResponder(context.Background(), in)
	fbResp.(channel.SessionAwareResponder).OnRunStart("run_2", "u1", "s1", "default", "m1")
	if err := fbResp.Finish(context.Background(), "Fallback reply", nil); err != nil {
		t.Fatalf("Fallback Finish failed: %v", err)
	}
	srv.mu.Lock()
	afterWH := len(srv.webhookCalls)
	srv.mu.Unlock()
	if afterWH != beforeWH+1 {
		t.Fatalf("expected Markdown fallback webhook call, before=%d after=%d", beforeWH, afterWH)
	}
}

func TestZeroTemplateTextApprovalsAndUserApproval(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	d := New(cfg, srv.srv.Client())

	in := channel.InboundMessage{
		ChannelName:   cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		ChatID:        "cid_dm_alice",
		SenderID:      "staff_alice",
		DriverContext: dingtalkTurnMeta{sessionWebhook: srv.srv.URL + "/session-webhook"},
	}
	resp, _ := d.NewResponder(context.Background(), in)
	approver := resp.(channel.ApprovalCapableResponder).Approver("sess_1", "staff_alice", false)

	// 1. Tool approval resolved via chat reply "y".
	approveDone := make(chan bool, 1)
	go func() {
		ok, err := approver.Approve(context.Background(), tools.ApprovalRequest{
			ToolName: "bash",
			Summary:  "rm -rf ./tmp",
		})
		if err != nil {
			t.Errorf("Approve returned unexpected error: %v", err)
		}
		approveDone <- ok
	}()

	// Wait for prompt to be registered.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(d.matchingPendingApprovals("staff_alice", "cid_dm_alice", false)) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(d.matchingPendingApprovals("staff_alice", "cid_dm_alice", false)) != 1 {
		t.Fatal("expected 1 pending tool approval")
	}

	// Simulate Alice replying "y" in DM.
	replyRaw, _ := json.Marshal(map[string]any{
		"msgId":            "m_approve_y",
		"conversationId":   "cid_dm_alice",
		"conversationType": "1",
		"senderStaffId":    "staff_alice",
		"msgtype":          "text",
		"sessionWebhook":   srv.srv.URL + "/session-webhook",
		"text":             map[string]string{"content": "y"},
	})
	d.handleBotMessage(context.Background(), string(replyRaw))

	select {
	case ok := <-approveDone:
		if !ok {
			t.Fatal("expected tool approval to be granted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool approval resolution")
	}

	// 2. Agent approval_users (RequestUserApproval) sends proactive DM to each approver,
	// enforces strict approver membership, resolves on "同意", and notifies sibling approver.
	uReq := resp.(channel.UserApprovalCapableResponder).UserApprovalRequester("sess_1", "staff_alice", true)
	userResCh := make(chan tools.UserApprovalResult, 1)
	userErrCh := make(chan error, 1)
	go func() {
		res, err := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
			AgentName:     "deployer",
			Title:         "Deploy to production",
			Reason:        "Release v2.0",
			Details:       "target=prod",
			ApprovalUsers: []string{"staff_mgr1", "staff_mgr2"},
		})
		userResCh <- res
		userErrCh <- err
	}()

	// Wait for both proactive OTO DMs to be delivered.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		n := len(srv.otoCalls)
		srv.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.mu.Lock()
	if len(srv.otoCalls) < 2 {
		srv.mu.Unlock()
		t.Fatalf("expected 2 proactive DM calls for approval_users, got %d", len(srv.otoCalls))
	}
	srv.mu.Unlock()

	// Find approval ID to test explicit unauthorized attempt first.
	matches := d.matchingPendingApprovals("staff_mgr1", "", false)
	if len(matches) != 1 {
		t.Fatalf("expected 1 matching agent approval for staff_mgr1, got %d", len(matches))
	}
	aprID := matches[0].approvalID

	// Unauthorized user (staff_alice) attempting /approve <aprID> must NOT resolve it.
	unauthApprove, _ := json.Marshal(map[string]any{
		"msgId":            "m_unauth_apr",
		"conversationId":   "cid_dm_alice",
		"conversationType": "1",
		"senderStaffId":    "staff_alice",
		"msgtype":          "text",
		"text":             map[string]string{"content": "/approve " + aprID},
	})
	d.handleBotMessage(context.Background(), string(unauthApprove))
	select {
	case <-userResCh:
		t.Fatal("unauthorized user should not have resolved approval_users request")
	case <-time.After(100 * time.Millisecond):
	}

	// Authorized approver staff_mgr1 replies "同意" in DM.
	mgrApprove, _ := json.Marshal(map[string]any{
		"msgId":            "m_mgr1_ok",
		"conversationId":   "cid_dm_mgr1",
		"conversationType": "1",
		"senderStaffId":    "staff_mgr1",
		"msgtype":          "text",
		"sessionWebhook":   srv.srv.URL + "/session-webhook",
		"text":             map[string]string{"content": "同意"},
	})
	d.handleBotMessage(context.Background(), string(mgrApprove))

	select {
	case res := <-userResCh:
		err := <-userErrCh
		if err != nil || !res.Approved || res.ApproverID != "staff_mgr1" {
			t.Fatalf("unexpected user approval result: res=%+v err=%v", res, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for user approval result")
	}

	// Sibling approver staff_mgr2 should receive a follow-up OTO notice (total >= 3 OTO calls).
	srv.mu.Lock()
	otoTotal := len(srv.otoCalls)
	srv.mu.Unlock()
	if otoTotal < 3 {
		t.Fatalf("expected sibling approver notice OTO call (total >= 3), got %d", otoTotal)
	}
}

func TestNativeInteractiveApprovalCardCallback(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	cfg.ApprovalCardTemplateID = "approval_tpl_001.schema"
	d := New(cfg, srv.srv.Client())

	in := channel.InboundMessage{
		ChannelName: cfg.Name,
		ChannelType: config.ChannelTypeDingTalk,
		ChatID:      "cid_group_ops",
		IsGroup:     true,
		SenderID:    "staff_alice",
	}
	resp, _ := d.NewResponder(context.Background(), in)
	uReq := resp.(channel.UserApprovalCapableResponder).UserApprovalRequester("sess_ops", "staff_alice", true)

	resCh := make(chan tools.UserApprovalResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, err := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
			AgentName:     "ops",
			Title:         "Restart DB",
			Reason:        "Memory pressure",
			ApprovalUsers: []string{"staff_lead1", "staff_lead2"},
		})
		resCh <- res
		errCh <- err
	}()

	// Wait for 2 createAndDeliver card calls.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		n := len(srv.cardCreates)
		srv.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.mu.Lock()
	if len(srv.cardCreates) != 2 {
		srv.mu.Unlock()
		t.Fatalf("expected 2 approval cards created, got %d", len(srv.cardCreates))
	}
	track1, _ := srv.cardCreates[0]["outTrackId"].(string)
	track2, _ := srv.cardCreates[1]["outTrackId"].(string)
	cbType, _ := srv.cardCreates[0]["callbackType"].(string)
	srv.mu.Unlock()
	if cbType != "STREAM" || track1 == "" || track2 == "" {
		t.Fatalf("unexpected card creation metadata: callbackType=%q track1=%q track2=%q", cbType, track1, track2)
	}

	// Simulate staff_lead1 clicking Deny via Stream card callback.
	cbData, _ := json.Marshal(map[string]any{
		"type":       "actionCallback",
		"outTrackId": track1,
		"userId":     "staff_lead1",
		"content":    `{"cardPrivateData":{"actionIds":["btn_deny"],"params":{"decision":"deny"}}}`,
	})
	ackData, code := d.handleCardCallback(context.Background(), string(cbData))
	if code != 200 || !strings.Contains(ackData, "已拒绝") {
		t.Fatalf("unexpected card callback ACK: code=%d data=%s", code, ackData)
	}

	select {
	case res := <-resCh:
		err := <-errCh
		if err != nil || res.Approved || res.ApproverID != "staff_lead1" {
			t.Fatalf("unexpected user approval deny result: res=%+v err=%v", res, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for native card approval result")
	}

	// Sibling card track2 must have been updated in place via PUT /v1.0/card/instances.
	srv.mu.Lock()
	updated := len(srv.cardUpdates)
	var updatedTrack string
	if updated > 0 {
		updatedTrack, _ = srv.cardUpdates[0]["outTrackId"].(string)
	}
	srv.mu.Unlock()
	if updated != 1 || updatedTrack != track2 {
		t.Fatalf("expected sibling card %q updated in place, got count=%d track=%q", track2, updated, updatedTrack)
	}

	// Clicking stale sibling card track2 later returns the cached resolved card state cleanly.
	staleCB, _ := json.Marshal(map[string]any{
		"type":       "actionCallback",
		"outTrackId": track2,
		"userId":     "staff_lead2",
		"content":    `{"cardPrivateData":{"actionIds":["btn_approve"],"params":{"decision":"once"}}}`,
	})
	staleAck, staleCode := d.handleCardCallback(context.Background(), string(staleCB))
	if staleCode != 200 || !strings.Contains(staleAck, "已拒绝") || !strings.Contains(staleAck, "staff_lead1") {
		t.Fatalf("unexpected stale card callback response: code=%d data=%s", staleCode, staleAck)
	}
}

func TestDynamicToolsAndTokenRefresh(t *testing.T) {
	srv := newMockDingTalkServer(t)
	srv.expireFirstV1 = true
	srv.expireFirstOA = true

	cfg := srv.config()
	d := New(cfg, srv.srv.Client())

	workDir := t.TempDir()
	pngData := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	if err := os.WriteFile(filepath.Join(workDir, "chart.png"), pngData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "notes.pdf"), []byte("%PDF-1.4 test"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb, err := sandbox.OpenFS(workDir, nil, sandbox.Credential{})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	ectx := &tools.ExecContext{Sandbox: sb}

	in := channel.InboundMessage{
		ChannelName:   cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		ChatID:        "cid_dm",
		SenderID:      "staff_alice",
		DriverContext: dingtalkTurnMeta{sessionWebhook: srv.srv.URL + "/session-webhook"},
	}
	toolList := d.ToolsForTurn(in, nil)
	byName := make(map[string]tools.Tool, len(toolList))
	for _, tl := range toolList {
		byName[tl.Name()] = tl
	}
	for _, req := range []string{"channel__send_file", "channel__send_image", "channel__dingtalk_send_card"} {
		if byName[req] == nil {
			t.Fatalf("missing expected dynamic tool %q", req)
		}
	}

	// 1. Send image (also exercises OAPI token refresh AND v1 token refresh on first attempt!).
	resImg, err := byName["channel__send_image"].Execute(context.Background(), ectx, json.RawMessage(`{"path":"chart.png"}`))
	if err != nil || resImg.IsError {
		t.Fatalf("send_image failed: res=%+v err=%v", resImg, err)
	}

	// 2. Send file.
	resFile, err := byName["channel__send_file"].Execute(context.Background(), ectx, json.RawMessage(`{"path":"notes.pdf"}`))
	if err != nil || resFile.IsError {
		t.Fatalf("send_file failed: res=%+v err=%v", resFile, err)
	}

	// 3. Send ActionCard with valid URL.
	resCard, err := byName["channel__dingtalk_send_card"].Execute(context.Background(), ectx, json.RawMessage(`{
		"title": "Build Succeeded",
		"markdown": "Release **v1.2.3** is live.",
		"button_title": "View Pipeline",
		"button_url": "https://ci.example.com/builds/42"
	}`))
	if err != nil || resCard.IsError {
		t.Fatalf("send_card actionCard failed: res=%+v err=%v", resCard, err)
	}

	// 4. Reject non-http(s) URL in ActionCard.
	resBadCard, err := byName["channel__dingtalk_send_card"].Execute(context.Background(), ectx, json.RawMessage(`{
		"title": "Bad",
		"markdown": "x",
		"button_title": "Click",
		"button_url": "javascript:alert(1)"
	}`))
	if err != nil || !resBadCard.IsError {
		t.Fatalf("expected error for javascript: URL, got res=%+v err=%v", resBadCard, err)
	}

	srv.mu.Lock()
	v1Calls := srv.v1TokenCalls
	oaCalls := srv.oapiTokenCalls
	otoCalls := len(srv.otoCalls)
	uploads := len(srv.mediaUploads)
	srv.mu.Unlock()
	if v1Calls != 2 || oaCalls != 2 {
		t.Fatalf("expected token refresh retry (v1=%d oapi=%d, want 2 each)", v1Calls, oaCalls)
	}
	if uploads != 2 || otoCalls != 3 {
		t.Fatalf("expected 2 media uploads and 3 OTO calls (image + file + actionCard), got uploads=%d oto=%d", uploads, otoCalls)
	}
}

func TestApprovalTimeoutNotice(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	cfg.ApprovalTimeout = 80 * time.Millisecond
	d := New(cfg, srv.srv.Client())

	in := channel.InboundMessage{
		ChannelName:   cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		ChatID:        "cid_dm_to",
		SenderID:      "staff_alice",
		DriverContext: dingtalkTurnMeta{sessionWebhook: srv.srv.URL + "/session-webhook"},
	}
	resp, _ := d.NewResponder(context.Background(), in)
	approver := resp.(channel.ApprovalCapableResponder).Approver("sess_to", "staff_alice", false)

	ok, err := approver.Approve(context.Background(), tools.ApprovalRequest{
		ToolName: "bash",
		Summary:  "echo hi",
	})
	if ok || !errors.Is(err, channel.ErrApprovalTimeout) {
		t.Fatalf("expected ErrApprovalTimeout, got ok=%v err=%v", ok, err)
	}

	srv.mu.Lock()
	whCount := len(srv.webhookCalls)
	srv.mu.Unlock()
	if whCount < 2 {
		t.Fatalf("expected prompt + timeout notice webhook calls (>=2), got %d", whCount)
	}
}

func TestStreamDisconnectReconnectAndMultiPendingDisambiguation(t *testing.T) {
	srv := newMockDingTalkServer(t)
	cfg := srv.config()
	d := New(cfg, srv.srv.Client())
	d.ws.initialBackoff = 30 * time.Millisecond
	d.ws.maxBackoff = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotMsg := make(chan channel.InboundMessage, 4)
	go func() {
		_ = d.Start(ctx, func(_ context.Context, msg channel.InboundMessage) {
			gotMsg <- msg
		})
	}()
	defer d.Close()

	select {
	case <-srv.wsConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial connect")
	}

	// Server requests SYSTEM/disconnect; client must ACK and reconnect cleanly.
	srv.pushFrame(streamFrame{
		SpecVersion: "1.0",
		Type:        "SYSTEM",
		Headers:     map[string]string{"topic": "disconnect", "messageId": "disc_1"},
		Data:        "{}",
	})
	ack := srv.waitAck(t)
	if ack.Headers["messageId"] != "disc_1" || ack.Code != 200 {
		t.Fatalf("unexpected disconnect ACK: %+v", ack)
	}
	select {
	case <-srv.wsConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect after SYSTEM/disconnect")
	}

	// Multi-pending approval disambiguation: bare "y" must NOT pick arbitrarily.
	in := channel.InboundMessage{
		ChannelName:   cfg.Name,
		ChannelType:   config.ChannelTypeDingTalk,
		ChatID:        "cid_multi",
		SenderID:      "staff_alice",
		DriverContext: dingtalkTurnMeta{sessionWebhook: srv.srv.URL + "/session-webhook"},
	}
	resp, _ := d.NewResponder(context.Background(), in)
	uReq := resp.(channel.UserApprovalCapableResponder).UserApprovalRequester("sess_m", "staff_alice", false)

	res1Ch := make(chan tools.UserApprovalResult, 1)
	res2Ch := make(chan tools.UserApprovalResult, 1)
	go func() {
		r, _ := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
			Title: "Action 1", ApprovalUsers: []string{"staff_mgr"},
		})
		res1Ch <- r
	}()
	go func() {
		r, _ := uReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
			Title: "Action 2", ApprovalUsers: []string{"staff_mgr"},
		})
		res2Ch <- r
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(d.matchingPendingApprovals("staff_mgr", "", false)) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	matches := d.matchingPendingApprovals("staff_mgr", "", false)
	if len(matches) != 2 {
		t.Fatalf("expected 2 pending approvals, got %d", len(matches))
	}

	// Bare "y" should prompt for explicit ID and leave both pending.
	bareY, _ := json.Marshal(map[string]any{
		"msgId":            "m_bare_y",
		"conversationId":   "cid_mgr",
		"conversationType": "1",
		"senderStaffId":    "staff_mgr",
		"msgtype":          "text",
		"sessionWebhook":   srv.srv.URL + "/session-webhook",
		"text":             map[string]string{"content": "y"},
	})
	d.handleBotMessage(context.Background(), string(bareY))
	if len(d.matchingPendingApprovals("staff_mgr", "", false)) != 2 {
		t.Fatal("bare y should not have resolved when multiple approvals are pending")
	}

	// Explicit /approve <id1> resolves only the first one, then bare "n" resolves the remaining one.
	exp1, _ := json.Marshal(map[string]any{
		"msgId":            "m_exp_1",
		"conversationId":   "cid_mgr",
		"conversationType": "1",
		"senderStaffId":    "staff_mgr",
		"msgtype":          "text",
		"sessionWebhook":   srv.srv.URL + "/session-webhook",
		"text":             map[string]string{"content": "/approve " + matches[0].approvalID},
	})
	d.handleBotMessage(context.Background(), string(exp1))

	bareN, _ := json.Marshal(map[string]any{
		"msgId":            "m_bare_n",
		"conversationId":   "cid_mgr",
		"conversationType": "1",
		"senderStaffId":    "staff_mgr",
		"msgtype":          "text",
		"sessionWebhook":   srv.srv.URL + "/session-webhook",
		"text":             map[string]string{"content": "n"},
	})
	d.handleBotMessage(context.Background(), string(bareN))

	r1 := <-res1Ch
	r2 := <-res2Ch
	if r1.Approved == r2.Approved {
		t.Fatalf("expected one approved and one denied, got r1=%+v r2=%+v", r1, r2)
	}
}
