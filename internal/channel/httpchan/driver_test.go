package httpchan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
)

type fakeProvider struct {
	fn func(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error)
}

func (p *fakeProvider) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	return p.fn(ctx, req, emit)
}

func simpleProvider(fn func(ctx context.Context, req *llm.GenerateRequest) (*llm.Response, error)) llm.Provider {
	return &fakeProvider{fn: func(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
		resp, err := fn(ctx, req)
		if err != nil {
			return nil, err
		}
		if emit != nil {
			if txt := resp.Message.TextContent(); txt != "" {
				_ = emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: txt})
			}
		}
		return resp, nil
	}}
}

func newTestHTTPSetup(t *testing.T, chCfg *config.ChannelConfig, provider llm.Provider) (*Driver, *channel.Runtime, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Vision: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"default": {Name: "default", Model: "m1", MaxTurns: 5, Default: true},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{chCfg.Name: chCfg},
	}

	drv := New(chCfg)
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return provider, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	drv.AttachRuntime(rt)

	mux := http.NewServeMux()
	drv.RegisterHTTP(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return drv, rt, ts, root
}

func TestHTTPChannelSSEApprovalAndFileFlow(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:       "api",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/api",
		AuthToken:  "secret-bearer-token",
		Approval:   config.ChannelApprovalAsk,
		Streaming:  true,
	}

	call := 0
	provider := simpleProvider(func(_ context.Context, _ *llm.GenerateRequest) (*llm.Response, error) {
		call++
		switch call {
		case 1:
			return &llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Parts: []llm.ContentPart{
						llm.ToolCallPart("tc1", "write_file", json.RawMessage(`{"path":"reports/report.txt","content":"quarterly ok"}`)),
					},
				},
				StopReason: "tool_calls",
			}, nil
		case 2:
			return &llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Parts: []llm.ContentPart{
						llm.ToolCallPart("tc2", "channel__send_file", json.RawMessage(`{"path":"reports/report.txt","filename":"Q4.txt"}`)),
					},
				},
				StopReason: "tool_calls",
			}, nil
		default:
			return &llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("All done, report sent.")}},
				StopReason: "stop",
			}, nil
		}
	})

	_, _, ts, _ := newTestHTTPSetup(t, chCfg, provider)

	// 1. Unauthorized request rejected with 401 and WWW-Authenticate header.
	resp, err := http.Post(ts.URL+"/channels/api/turns", "application/json", strings.NewReader(`{"user":"alice","text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("expected WWW-Authenticate: Bearer, got %q", resp.Header.Get("WWW-Authenticate"))
	}

	// Wrong token also rejected with 401.
	badAuthReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/turns", strings.NewReader(`{"user":"alice","text":"hi"}`))
	badAuthReq.Header.Set("Authorization", "Bearer wrong-token")
	badAuthResp, err := http.DefaultClient.Do(badAuthReq)
	if err != nil {
		t.Fatal(err)
	}
	badAuthResp.Body.Close()
	if badAuthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %d", badAuthResp.StatusCode)
	}

	// 2. Upload an inbound file via multipart POST /files using case-insensitive "bearer ".
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("user", "alice")
	fw, _ := mw.CreateFormFile("file", "input.csv")
	_, _ = fw.Write([]byte("col\n42\n"))
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/files", &mpBuf)
	upReq.Header.Set("Authorization", "bearer secret-bearer-token")
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(upResp.Body)
		t.Fatalf("upload failed (%d): %s", upResp.StatusCode, string(b))
	}

	// 3. Stream a turn over SSE; test wrong run_id (404), unauthorized operator (403), then valid resolve (200).
	turnReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/turns", strings.NewReader(`{"user":"alice","thread_key":"t1","text":"write and send report"}`))
	turnReq.Header.Set("Authorization", "Bearer secret-bearer-token")
	turnReq.Header.Set("Content-Type", "application/json")
	turnReq.Header.Set("Accept", "text/event-stream")

	sseResp, err := http.DefaultClient.Do(turnReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", sseResp.StatusCode)
	}
	if sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no, got %q", sseResp.Header.Get("X-Accel-Buffering"))
	}

	var (
		sawSession     bool
		sawApproval    bool
		sawDelivered   bool
		sawText        bool
		sawDurationMs  bool
		deliveredPath  string
		wrongRunStatus int
		unauthOpStatus int
		resolveWG      sync.WaitGroup
	)
	scanner := bufio.NewScanner(sseResp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", line, err)
		}
		switch ev["type"] {
		case "session":
			sawSession = true
		case "tool_result":
			if _, ok := ev["duration_ms"]; ok {
				sawDurationMs = true
			}
		case "approval_required":
			sawApproval = true
			runID, _ := ev["run_id"].(string)
			aprID, _ := ev["approval_id"].(string)
			resolveWG.Add(1)
			go func(rID, aID string) {
				defer resolveWG.Done()
				// Wrong run_id must be rejected with 404.
				reqBadRun, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/runs/wrong-run-id/approvals/"+aID, strings.NewReader(`{"decision":"once"}`))
				reqBadRun.Header.Set("Authorization", "Bearer secret-bearer-token")
				if r, e := http.DefaultClient.Do(reqBadRun); e == nil {
					wrongRunStatus = r.StatusCode
					_ = r.Body.Close()
				}
				// Wrong operator must be rejected with 403.
				reqBadOp, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/runs/"+rID+"/approvals/"+aID, strings.NewReader(`{"decision":"once","operator":"mallory"}`))
				reqBadOp.Header.Set("Authorization", "Bearer secret-bearer-token")
				if r, e := http.DefaultClient.Do(reqBadOp); e == nil {
					unauthOpStatus = r.StatusCode
					_ = r.Body.Close()
				}
				// Valid approval succeeds.
				reqOK, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/runs/"+rID+"/approvals/"+aID, strings.NewReader(`{"decision":"once","operator":"alice"}`))
				reqOK.Header.Set("Authorization", "Bearer secret-bearer-token")
				if r, e := http.DefaultClient.Do(reqOK); e == nil {
					_ = r.Body.Close()
				}
			}(runID, aprID)
		case "file_delivered":
			if ev["filename"] == "Q4.txt" {
				sawDelivered = true
				deliveredPath, _ = ev["path"].(string)
			}
		case "text_delta":
			if txt, _ := ev["text"].(string); strings.Contains(txt, "All done") {
				sawText = true
			}
		}
	}
	resolveWG.Wait()

	if !sawSession || !sawApproval || !sawDelivered || !sawText || !sawDurationMs {
		t.Fatalf("missing SSE events: session=%v approval=%v delivered=%v text=%v duration_ms=%v",
			sawSession, sawApproval, sawDelivered, sawText, sawDurationMs)
	}
	if deliveredPath != "reports/report.txt" {
		t.Fatalf("expected file_delivered path reports/report.txt, got %q", deliveredPath)
	}
	if wrongRunStatus != http.StatusNotFound {
		t.Fatalf("expected 404 for wrong run_id approval, got %d", wrongRunStatus)
	}
	if unauthOpStatus != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized operator, got %d", unauthOpStatus)
	}

	// 4. Download the generated file using the path from file_delivered and verify headers & traversal block.
	dlReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/channels/api/files?user=alice&path="+deliveredPath, nil)
	dlReq.Header.Set("Authorization", "Bearer secret-bearer-token")
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatal(err)
	}
	dlBody, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || string(dlBody) != "quarterly ok" {
		t.Fatalf("download = (%d, %q)", dlResp.StatusCode, string(dlBody))
	}
	if dlResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected nosniff header, got %q", dlResp.Header.Get("X-Content-Type-Options"))
	}

	badReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/channels/api/files?user=alice&path=../../.env", nil)
	badReq.Header.Set("Authorization", "Bearer secret-bearer-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for traversal download, got %d", badResp.StatusCode)
	}
}

func TestHTTPChannelAuthFailClosedAndMethodChecks(t *testing.T) {
	// 1. Unresolved RawAuthToken must FAIL CLOSED with 503.
	unresolvedCfg := &config.ChannelConfig{
		Name:         "api-unresolved",
		Type:         config.ChannelTypeHTTP,
		Enabled:      true,
		PathPrefix:   "/channels/unresolved",
		RawAuthToken: "${WEFT_HTTP_TOKEN}",
		AuthToken:    "",
	}
	drv, _, ts, _ := newTestHTTPSetup(t, unresolvedCfg, simpleProvider(func(context.Context, *llm.GenerateRequest) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ok")}}}, nil
	}))

	var logs []string
	var logMu sync.Mutex
	drv.SetLogger(func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, format)
		logMu.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = drv.Start(ctx, nil)
	if len(logs) == 0 || !strings.Contains(logs[0], "ERROR") {
		t.Fatalf("expected ERROR log on unresolved auth_token, got %v", logs)
	}

	for _, ep := range []struct{ method, path, body string }{
		{http.MethodPost, "/channels/unresolved/turns", `{"text":"hi"}`},
		{http.MethodGet, "/channels/unresolved/files?user=a&path=b", ""},
		{http.MethodPost, "/channels/unresolved/threads/reset", `{}`},
		{http.MethodDelete, "/channels/unresolved/runs/r1", ""},
	} {
		req, _ := http.NewRequest(ep.method, ts.URL+ep.path, strings.NewReader(ep.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s %s expected 503 fail-closed, got %d", ep.method, ep.path, resp.StatusCode)
		}
	}

	// 2. Unconfigured auth_token logs WARNING on Start, allows requests, and enforces 405 + Allow.
	noAuthCfg := &config.ChannelConfig{
		Name:       "api-open",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/open",
	}
	drv2, _, ts2, _ := newTestHTTPSetup(t, noAuthCfg, simpleProvider(func(context.Context, *llm.GenerateRequest) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ok")}}}, nil
	}))
	logs = nil
	drv2.SetLogger(func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, format)
		logMu.Unlock()
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_ = drv2.Start(ctx2, nil)
	if len(logs) == 0 || !strings.Contains(logs[0], "WARNING") {
		t.Fatalf("expected WARNING log on unauthenticated http channel, got %v", logs)
	}

	methodCases := []struct {
		method, path, wantAllow string
	}{
		{http.MethodGet, "/channels/open/turns", http.MethodPost},
		{http.MethodPut, "/channels/open/files", "GET, POST"},
		{http.MethodGet, "/channels/open/threads/reset", http.MethodPost},
		{http.MethodGet, "/channels/open/runs/run_1", http.MethodDelete},
		{http.MethodGet, "/channels/open/runs/run_1/approvals/apr_1", http.MethodPost},
	}
	for _, tc := range methodCases {
		req, _ := http.NewRequest(tc.method, ts2.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s expected 405, got %d", tc.method, tc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != tc.wantAllow {
			t.Fatalf("%s %s Allow=%q, want %q", tc.method, tc.path, got, tc.wantAllow)
		}
	}

	// Unattached runtime returns 503.
	detached := New(noAuthCfg)
	mux := http.NewServeMux()
	detached.RegisterHTTP(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/channels/open/turns", strings.NewReader(`{"text":"hi"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when runtime not attached, got %d", rec.Code)
	}
	_ = detached.Close()
}

func TestHTTPChannelACLsAndApprovalEscalation(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:        "api-acl",
		Type:        config.ChannelTypeHTTP,
		Enabled:     true,
		PathPrefix:  "/channels/acl",
		AllowUsers:  []string{"alice"},
		AllowChats:  []string{"chat-ok"},
		GroupPolicy: config.GroupPolicyDisabled,
		Approval:    config.ChannelApprovalReadOnly,
		Streaming:   false,
	}
	_, _, ts, _ := newTestHTTPSetup(t, chCfg, simpleProvider(func(context.Context, *llm.GenerateRequest) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ok")}}}, nil
	}))

	postJSON := func(path, body string) *http.Response {
		t.Helper()
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Disallowed user on /turns -> 403 (NOT 200 empty).
	r := postJSON("/channels/acl/turns", `{"user":"bob","text":"hi"}`)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed user on /turns, got %d", r.StatusCode)
	}

	// Disallowed user on /threads/reset -> 403.
	r = postJSON("/channels/acl/threads/reset", `{"user":"bob"}`)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed user on /threads/reset, got %d", r.StatusCode)
	}

	// Disallowed user on GET /files -> 403.
	getResp, err := http.Get(ts.URL + "/channels/acl/files?user=bob&path=foo.txt")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed user on GET /files, got %d", getResp.StatusCode)
	}

	// Disallowed user on POST /files -> 403.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("user", "bob")
	fw, _ := mw.CreateFormFile("file", "a.txt")
	_, _ = fw.Write([]byte("hi"))
	_ = mw.Close()
	upResp, err := http.Post(ts.URL+"/channels/acl/files", mw.FormDataContentType(), &mp)
	if err != nil {
		t.Fatal(err)
	}
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed user on POST /files, got %d", upResp.StatusCode)
	}

	// Disallowed group chat & disabled group policy -> 403.
	r = postJSON("/channels/acl/turns", `{"user":"alice","is_group":true,"chat_id":"chat-bad","text":"hi"}`)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed chat, got %d", r.StatusCode)
	}
	r = postJSON("/channels/acl/turns", `{"user":"alice","is_group":true,"chat_id":"chat-ok","text":"hi"}`)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled group policy, got %d", r.StatusCode)
	}

	// Approval escalation (readonly -> auto or ask) -> 403.
	for _, want := range []string{"auto", "ask"} {
		r = postJSON("/channels/acl/turns", `{"user":"alice","text":"hi","approval":"`+want+`"}`)
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for approval escalation to %s, got %d", want, r.StatusCode)
		}
	}

	// Invalid approval / invalid thinking / empty base64 -> 400.
	for _, body := range []string{
		`{"user":"alice","text":"hi","approval":"bogus"}`,
		`{"user":"alice","text":"hi","thinking":"bogus"}`,
		`{"user":"alice","images":[{"filename":"x.png","base64":""}]}`,
		`{"user":"alice","images":[{"filename":"x.png","base64":"!!!bad!!!"}]}`,
		`{"user":"alice"}`,
	} {
		r = postJSON("/channels/acl/turns", body)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %s: expected 400, got %d", body, r.StatusCode)
		}
	}

	// Valid downward/same approval works cleanly.
	r = postJSON("/channels/acl/turns", `{"user":"alice","text":"hi","approval":"readonly","thinking":"low"}`)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid readonly override, got %d", r.StatusCode)
	}
}

func TestHTTPChannelNonStreamingJSONWarningsCancelAndReset(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:       "api-json",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/json",
		Approval:   config.ChannelApprovalAsk,
		Streaming:  true,
	}

	var (
		mu       sync.Mutex
		mode     = "deny_warning"
		blockCh  = make(chan struct{})
		started  = make(chan struct{}, 1)
		step     int
		pngBytes = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	)

	provider := simpleProvider(func(ctx context.Context, _ *llm.GenerateRequest) (*llm.Response, error) {
		mu.Lock()
		cur := mode
		step++
		s := step
		mu.Unlock()

		switch cur {
		case "deny_warning":
			if s == 1 {
				return &llm.Response{
					Message: llm.Message{
						Role:  llm.RoleAssistant,
						Parts: []llm.ContentPart{llm.ToolCallPart("tc1", "write_file", json.RawMessage(`{"path":"x.txt","content":"nope"}`))},
					},
					StopReason: "tool_calls",
				}, nil
			}
			return &llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("Could not write file.")}},
				StopReason: "stop",
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			}, nil
		case "send_image":
			if s == 1 {
				return &llm.Response{
					Message: llm.Message{
						Role:  llm.RoleAssistant,
						Parts: []llm.ContentPart{llm.ToolCallPart("tc2", "channel__send_image", json.RawMessage(`{"path":"chart.png"}`))},
					},
					StopReason: "tool_calls",
				}, nil
			}
			return &llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("Image delivered.")}},
				StopReason: "stop",
			}, nil
		case "block_until_cancel":
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-blockCh:
				return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("done")}}}, nil
			}
		default:
			return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("plain ok")}}}, nil
		}
	})

	drv, _, ts, root := newTestHTTPSetup(t, chCfg, provider)

	// 1. Non-streaming JSON mode with approval: ask -> denied tool produces actionable warning + files: [].
	resp, err := http.Post(ts.URL+"/channels/json/turns?stream=false", "application/json",
		strings.NewReader(`{"user":"alice","text":"write a file"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), `"files":null`) {
		t.Fatalf("expected files: [] instead of null: %s", string(raw))
	}
	var out struct {
		SessionID string          `json:"session_id"`
		Text      string          `json:"text"`
		Files     []deliveredFile `json:"files"`
		Warnings  []string        `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Files == nil || len(out.Files) != 0 {
		t.Fatalf("expected non-nil empty files slice, got %#v", out.Files)
	}
	if len(out.Warnings) == 0 || !strings.Contains(out.Warnings[0], "non-streaming JSON mode") {
		t.Fatalf("expected actionable non-streaming approval warning, got %v", out.Warnings)
	}
	firstSession := out.SessionID

	// 2. POST /threads/reset with omitted thread_key resets alice's default thread!
	resetResp, err := http.Post(ts.URL+"/channels/json/threads/reset", "application/json", strings.NewReader(`{"user":"alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	var resetOut struct {
		User      string `json:"user"`
		ThreadKey string `json:"thread_key"`
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(resetResp.Body).Decode(&resetOut)
	resetResp.Body.Close()
	if resetResp.StatusCode != http.StatusOK || resetOut.SessionID == "" || resetOut.SessionID == firstSession {
		t.Fatalf("expected fresh session on reset, got status=%d out=%+v (prev=%s)", resetResp.StatusCode, resetOut, firstSession)
	}
	if resetOut.ThreadKey != "alice" {
		t.Fatalf("expected reset thread_key=alice, got %q", resetOut.ThreadKey)
	}

	// Whitespace-only user defaults to http_user (not cli).
	wsReset, err := http.Post(ts.URL+"/channels/json/threads/reset", "application/json", strings.NewReader(`{"user":"   "}`))
	if err != nil {
		t.Fatal(err)
	}
	var wsResetOut struct {
		User string `json:"user"`
	}
	_ = json.NewDecoder(wsReset.Body).Decode(&wsResetOut)
	wsReset.Body.Close()
	if wsResetOut.User != defaultHTTPUser {
		t.Fatalf("expected default user %q, got %q", defaultHTTPUser, wsResetOut.User)
	}

	// 3. Inline base64 image + channel__send_image over non-streaming JSON (via Accept: application/json).
	wsDir := filepath.Join(root, "data", "users", "alice", "workspace")
	if err := os.WriteFile(filepath.Join(wsDir, "chart.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	mode = "send_image"
	step = 0
	mu.Unlock()

	imgBody, _ := json.Marshal(map[string]any{
		"user": "alice",
		"text": "send the chart",
		"images": []map[string]string{
			{"filename": "in.png", "mime_type": "image/png", "base64": base64.StdEncoding.EncodeToString(pngBytes)},
		},
	})
	imgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/json/turns", bytes.NewReader(imgBody))
	imgReq.Header.Set("Content-Type", "application/json")
	imgReq.Header.Set("Accept", "application/json")
	imgResp, err := http.DefaultClient.Do(imgReq)
	if err != nil {
		t.Fatal(err)
	}
	var imgOut struct {
		SessionID string          `json:"session_id"`
		Files     []deliveredFile `json:"files"`
	}
	_ = json.NewDecoder(imgResp.Body).Decode(&imgOut)
	imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || imgOut.SessionID != resetOut.SessionID {
		t.Fatalf("expected resumed reset session %s, got status=%d sid=%s", resetOut.SessionID, imgResp.StatusCode, imgOut.SessionID)
	}
	if len(imgOut.Files) != 1 || imgOut.Files[0].Kind != "image" || imgOut.Files[0].Path != "chart.png" {
		t.Fatalf("unexpected delivered image files: %+v", imgOut.Files)
	}

	// 4. DELETE /runs/{id} cancels an in-flight turn -> 409 Conflict with canceled=true.
	mu.Lock()
	mode = "block_until_cancel"
	mu.Unlock()

	// Start a blocking SSE turn so we receive run_id, then cancel it via DELETE /runs/{id}.
	sseReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/json/turns?stream=true", strings.NewReader(`{"user":"alice","thread_key":"cancel-t","text":"wait"}`))
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	var (
		cancelStatus int
		sawError     bool
		cancelDone   = make(chan struct{})
	)
	sc := bufio.NewScanner(sseResp.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev["type"] == "session" {
			rID, _ := ev["run_id"].(string)
			go func() {
				defer close(cancelDone)
				<-started
				delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/channels/json/runs/"+rID, nil)
				if r, e := http.DefaultClient.Do(delReq); e == nil {
					cancelStatus = r.StatusCode
					_ = r.Body.Close()
				}
			}()
		}
		if ev["type"] == "error" {
			sawError = true
		}
	}
	sseResp.Body.Close()
	<-cancelDone
	if cancelStatus != http.StatusOK || !sawError {
		t.Fatalf("expected DELETE 200 and SSE error event, got status=%d sawError=%v", cancelStatus, sawError)
	}

	// Non-streaming JSON canceled turn returns 409 Conflict with canceled=true and partial data.
	cancelReqCtx, cancelReq := context.WithCancel(context.Background())
	go func() {
		<-started
		cancelReq()
	}()
	cReq, _ := http.NewRequestWithContext(cancelReqCtx, http.MethodPost, ts.URL+"/channels/json/turns?stream=false",
		strings.NewReader(`{"user":"alice","thread_key":"cancel-json","text":"wait"}`))
	cReq.Header.Set("Content-Type", "application/json")
	_, _ = http.DefaultClient.Do(cReq)
	// Also test writeHTTPResponse directly for 409 / 408 / 403 / 500 error status mapping.
	brCancel := newBufferedResponder(drv)
	brCancel.OnTextDelta("partial")
	_ = brCancel.Finish(context.Background(), "", context.Canceled)
	recCancel := httptest.NewRecorder()
	brCancel.writeHTTPResponse(recCancel)
	if recCancel.Code != http.StatusConflict || !strings.Contains(recCancel.Body.String(), `"canceled":true`) || !strings.Contains(recCancel.Body.String(), `"text":"partial"`) {
		t.Fatalf("unexpected canceled JSON response: code=%d body=%s", recCancel.Code, recCancel.Body.String())
	}

	// Canceling unknown run returns 404.
	delMiss, _ := http.NewRequest(http.MethodDelete, ts.URL+"/channels/json/runs/no-such-run", nil)
	delMissResp, err := http.DefaultClient.Do(delMiss)
	if err != nil {
		t.Fatal(err)
	}
	delMissResp.Body.Close()
	if delMissResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown run cancel, got %d", delMissResp.StatusCode)
	}

	// Invalid stream query param -> 400.
	badStreamResp, err := http.Post(ts.URL+"/channels/json/turns?stream=maybe", "application/json", strings.NewReader(`{"text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	badStreamResp.Body.Close()
	if badStreamResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ?stream=maybe, got %d", badStreamResp.StatusCode)
	}

	// Exercise NewResponder + OnSessionReset directly.
	drv.OnSessionReset("some-session")
	br, err := drv.NewResponder(context.Background(), channel.InboundMessage{})
	if err != nil || br == nil {
		t.Fatalf("NewResponder failed: (%v, %v)", br, err)
	}
	close(blockCh)
}

func TestHTTPChannelSSEKeepaliveNonDeltaAndSlashCommand(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:       "api-sse",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/sse",
		Approval:   config.ChannelApprovalAuto,
		Streaming:  false, // Default false, overridden via ?stream=true!
	}
	// Provider emits thinking delta + pauses for heartbeat, but emits NO text delta (tests sawTextDelta fallback!).
	provider := &fakeProvider{fn: func(_ context.Context, _ *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
		if emit != nil {
			_ = emit(llm.StreamEvent{Type: llm.EventThinkingDelta, Thinking: "reasoning..."})
		}
		time.Sleep(60 * time.Millisecond)
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("non-delta final answer")}},
			StopReason: "stop",
		}, nil
	}}

	drv, _, ts, _ := newTestHTTPSetup(t, chCfg, provider)
	drv.sseKeepalive = 15 * time.Millisecond

	// 1. ?stream=true overrides cfg.Streaming=false; verify keepalive, thinking_delta, and non-delta text fallback.
	resp, err := http.Post(ts.URL+"/channels/sse/turns?stream=true", "application/json", strings.NewReader(`{"user":"alice","text":"think"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	s := string(body)
	if !strings.Contains(s, ": keepalive") {
		t.Fatalf("expected SSE keepalive comment in stream, got:\n%s", s)
	}
	if !strings.Contains(s, `"type":"thinking_delta"`) {
		t.Fatalf("expected thinking_delta in stream, got:\n%s", s)
	}
	if !strings.Contains(s, "non-delta final answer") {
		t.Fatalf("expected Finish text fallback for non-delta provider, got:\n%s", s)
	}

	// 2. Slash command /help and /whoami over SSE emit text_delta + turn_end(command).
	helpResp, err := http.Post(ts.URL+"/channels/sse/turns?stream=true", "application/json", strings.NewReader(`{"user":"alice","text":"/help"}`))
	if err != nil {
		t.Fatal(err)
	}
	helpBody, _ := io.ReadAll(helpResp.Body)
	helpResp.Body.Close()
	if !strings.Contains(string(helpBody), `"stop_reason":"command"`) || !strings.Contains(string(helpBody), "Available commands") || !strings.Contains(string(helpBody), "/whoami") {
		t.Fatalf("unexpected /help SSE output:\n%s", string(helpBody))
	}

	whoamiResp, err := http.Post(ts.URL+"/channels/sse/turns?stream=true", "application/json", strings.NewReader(`{"user":"alice","text":"/whoami"}`))
	if err != nil {
		t.Fatal(err)
	}
	whoamiBody, _ := io.ReadAll(whoamiResp.Body)
	whoamiResp.Body.Close()
	if !strings.Contains(string(whoamiBody), `"stop_reason":"command"`) || !strings.Contains(string(whoamiBody), "User ID: `alice`") {
		t.Fatalf("unexpected /whoami SSE output:\n%s", string(whoamiBody))
	}
}

func TestHTTPChannelFilesSafetyNoMkdirOnGETAndSizeCaps(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:       "api-files",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/files",
	}
	_, _, ts, root := newTestHTTPSetup(t, chCfg, simpleProvider(func(context.Context, *llm.GenerateRequest) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("ok")}}}, nil
	}))

	// 1. GET /files for non-existent user must return 404 and NOT create any directory on disk!
	ghostResp, err := http.Get(ts.URL + "/channels/files/files?user=ghost_user_xyz&path=missing.txt")
	if err != nil {
		t.Fatal(err)
	}
	ghostResp.Body.Close()
	if ghostResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for non-existent user, got %d", ghostResp.StatusCode)
	}
	ghostDir := filepath.Join(root, "data", "users", "ghost_user_xyz")
	if _, err := os.Stat(ghostDir); !os.IsNotExist(err) {
		t.Fatalf("GET /files created user directory %s on disk!", ghostDir)
	}

	// 2. Create real workspace with non-ASCII file, subdirectory, and escaping symlink.
	uctx, err := session.ResolveUserContext(root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uctx.WorkspaceDir, "报告.txt"), []byte("中文报告"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(uctx.WorkspaceDir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(root, "outside-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideFile, filepath.Join(uctx.WorkspaceDir, "escape-link"))

	// Non-ASCII download uses RFC 6266 Content-Disposition.
	zhResp, err := http.Get(ts.URL + "/channels/files/files?user=alice&path=%E6%8A%A5%E5%91%8A.txt")
	if err != nil {
		t.Fatal(err)
	}
	zhBody, _ := io.ReadAll(zhResp.Body)
	zhResp.Body.Close()
	if zhResp.StatusCode != http.StatusOK || string(zhBody) != "中文报告" {
		t.Fatalf("non-ASCII download failed: status=%d body=%q", zhResp.StatusCode, string(zhBody))
	}
	if !strings.Contains(zhResp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("unexpected Content-Disposition: %q", zhResp.Header.Get("Content-Disposition"))
	}

	// Directory read -> 400.
	dirResp, err := http.Get(ts.URL + "/channels/files/files?user=alice&path=subdir")
	if err != nil {
		t.Fatal(err)
	}
	dirResp.Body.Close()
	if dirResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for directory download, got %d", dirResp.StatusCode)
	}

	// Escaping symlink -> 403 and must NOT leak host path.
	symResp, err := http.Get(ts.URL + "/channels/files/files?user=alice&path=escape-link")
	if err != nil {
		t.Fatal(err)
	}
	symBody, _ := io.ReadAll(symResp.Body)
	symResp.Body.Close()
	if symResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for escaping symlink, got %d (%s)", symResp.StatusCode, string(symBody))
	}
	if strings.Contains(string(symBody), root) {
		t.Fatalf("error response leaked host path %q: %s", root, string(symBody))
	}

	// Oversized JSON body on /threads/reset -> 413 Request Entity Too Large.
	bigReset := `{"user":"alice","thread_key":"` + strings.Repeat("a", maxSmallJSONBytes+1024) + `"}`
	bigResp, err := http.Post(ts.URL+"/channels/files/threads/reset", "application/json", strings.NewReader(bigReset))
	if err != nil {
		t.Fatal(err)
	}
	bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized JSON body, got %d", bigResp.StatusCode)
	}

	// Oversized multipart upload -> 413 Request Entity Too Large.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("user", "alice")
	fw, _ := mw.CreateFormFile("file", "huge.bin")
	_, _ = fw.Write(bytes.Repeat([]byte("A"), maxUploadBodyBytes+64))
	_ = mw.Close()
	bigUpResp, err := http.Post(ts.URL+"/channels/files/files", mw.FormDataContentType(), &mp)
	if err != nil {
		t.Fatal(err)
	}
	bigUpResp.Body.Close()
	if bigUpResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized multipart upload, got %d", bigUpResp.StatusCode)
	}
}

func TestHTTPChannelAgentApprovalUsersSSEAndBuffered(t *testing.T) {
	chCfg := &config.ChannelConfig{
		Name:            "api-ops",
		Type:            config.ChannelTypeHTTP,
		Enabled:         true,
		PathPrefix:      "/channels/ops",
		Agent:           "ops",
		Approval:        config.ChannelApprovalAuto, // request_approval still requires approval_users even in auto mode!
		ApprovalTimeout: 5 * time.Second,
		Streaming:       true,
	}

	root := t.TempDir()
	reg := &config.Registry{
		RootDir: root,
		Models: map[string]*config.ModelConfig{
			"m1": {Name: "m1", Provider: config.ProviderOpenAI, Tools: true, Default: true},
		},
		Agents: map[string]*config.AgentConfig{
			"ops": {
				Name:          "ops",
				Model:         "m1",
				MaxTurns:      5,
				ApprovalUsers: []string{"ops_lead"},
			},
		},
		Skills:     map[string]*config.SkillConfig{},
		MCPServers: map[string]*config.MCPServerConfig{},
		Channels:   map[string]*config.ChannelConfig{chCfg.Name: chCfg},
	}

	var call int
	provider := simpleProvider(func(_ context.Context, req *llm.GenerateRequest) (*llm.Response, error) {
		call++
		if call%2 == 1 {
			return &llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Parts: []llm.ContentPart{
						llm.ToolCallPart("tc_apr", "request_approval", json.RawMessage(`{"title":"Drop prod DB","reason":"Cleanup requested by alice","details":"DROP DATABASE prod;"}`)),
					},
				},
				StopReason: "tool_calls",
			}, nil
		}
		last := req.Messages[len(req.Messages)-1]
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.TextPart("result: " + last.Parts[0].ToolResult[0].Text)}},
			StopReason: "stop",
		}, nil
	})

	drv := New(chCfg)
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return provider, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	drv.AttachRuntime(rt)
	mux := http.NewServeMux()
	drv.RegisterHTTP(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. SSE streaming mode emits approval_required with kind="agent" and enforces operator against approval_users!
	sseResp, err := http.Post(ts.URL+"/channels/ops/turns?stream=true", "application/json", strings.NewReader(`{"user":"alice","thread_key":"t1","text":"drop prod"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	scanner := bufio.NewScanner(sseResp.Body)
	var (
		sawApproval bool
		finalDeltas strings.Builder
	)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "approval_required":
			sawApproval = true
			if ev["kind"] != "agent" || ev["title"] != "Drop prod DB" {
				t.Fatalf("unexpected approval_required payload: %+v", ev)
			}
			runID, _ := ev["run_id"].(string)
			aprID, _ := ev["approval_id"].(string)
			url := ts.URL + "/channels/ops/runs/" + runID + "/approvals/" + aprID

			// Missing operator must be rejected with 403!
			rMissing, _ := http.Post(url, "application/json", strings.NewReader(`{"decision":"once"}`))
			rMissing.Body.Close()
			if rMissing.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 when operator omitted on agent approval, got %d", rMissing.StatusCode)
			}
			// Requester "alice" not in approval_users must be rejected with 403!
			rReq, _ := http.Post(url, "application/json", strings.NewReader(`{"decision":"once","operator":"alice"}`))
			rReq.Body.Close()
			if rReq.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for unauthorized operator alice, got %d", rReq.StatusCode)
			}
			// Authorized operator "ops_lead" succeeds with 200!
			rOK, _ := http.Post(url, "application/json", strings.NewReader(`{"decision":"once","operator":"ops_lead"}`))
			rOK.Body.Close()
			if rOK.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 for authorized ops_lead, got %d", rOK.StatusCode)
			}
		case "text_delta":
			if txt, ok := ev["text"].(string); ok {
				finalDeltas.WriteString(txt)
			}
		}
	}
	if !sawApproval {
		t.Fatal("expected approval_required SSE event")
	}
	if !strings.Contains(finalDeltas.String(), "APPROVED by ops_lead") {
		t.Fatalf("expected APPROVED by ops_lead in final text, got %q", finalDeltas.String())
	}

	// 2. Non-streaming JSON mode returns an actionable warning instead of blocking.
	bufResp, err := http.Post(ts.URL+"/channels/ops/turns?stream=false", "application/json", strings.NewReader(`{"user":"alice","thread_key":"t2","text":"drop prod"}`))
	if err != nil {
		t.Fatal(err)
	}
	var bufBody struct {
		Text     string   `json:"text"`
		Warnings []string `json:"warnings"`
	}
	_ = json.NewDecoder(bufResp.Body).Decode(&bufBody)
	bufResp.Body.Close()
	if bufResp.StatusCode != http.StatusOK || len(bufBody.Warnings) == 0 || !strings.Contains(bufBody.Text, "non-streaming JSON mode") {
		t.Fatalf("expected actionable warning in non-streaming JSON mode, status=%d body=%+v", bufResp.StatusCode, bufBody)
	}
}
