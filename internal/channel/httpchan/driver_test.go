package httpchan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

type fakeProvider struct {
	fn func(ctx context.Context, req *llm.GenerateRequest) (*llm.Response, error)
}

func (p *fakeProvider) Stream(ctx context.Context, req *llm.GenerateRequest, emit func(llm.StreamEvent) error) (*llm.Response, error) {
	resp, err := p.fn(ctx, req)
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

func TestHTTPChannelSSEApprovalAndFileFlow(t *testing.T) {
	root := t.TempDir()
	chCfg := &config.ChannelConfig{
		Name:       "api",
		Type:       config.ChannelTypeHTTP,
		Enabled:    true,
		PathPrefix: "/channels/api",
		AuthToken:  "secret-bearer-token",
		Approval:   config.ChannelApprovalAsk,
		Streaming:  true,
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
		Channels:   map[string]*config.ChannelConfig{"api": chCfg},
	}

	drv := New(chCfg)
	call := 0
	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       []channel.Driver{drv},
		IsolationMode: sandbox.ModeOff,
		ProviderFactory: func(*config.ModelConfig) (llm.Provider, error) {
			return &fakeProvider{fn: func(_ context.Context, _ *llm.GenerateRequest) (*llm.Response, error) {
				call++
				switch call {
				case 1:
					// Mutating write_file triggers async approval_required over SSE!
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("tc1", "write_file", json.RawMessage(`{"path":"report.txt","content":"quarterly ok"}`)),
							},
						},
						StopReason: "tool_calls",
					}, nil
				case 2:
					// Deliver the written file via channel__send_file -> emits file_delivered SSE event!
					return &llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Parts: []llm.ContentPart{
								llm.ToolCallPart("tc2", "channel__send_file", json.RawMessage(`{"path":"report.txt"}`)),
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
			}}, nil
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

	// 1. Unauthorized request rejected.
	resp, err := http.Post(ts.URL+"/channels/api/turns", "application/json", strings.NewReader(`{"user":"alice","text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Upload an inbound file via multipart POST /files.
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("user", "alice")
	fw, _ := mw.CreateFormFile("file", "input.csv")
	_, _ = fw.Write([]byte("col\n42\n"))
	_ = mw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/files", &mpBuf)
	upReq.Header.Set("Authorization", "Bearer secret-bearer-token")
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

	// 3. Stream a turn over SSE; when approval_required arrives, resolve it via POST /runs/{id}/approvals/{id}.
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

	var sawSession, sawApproval, sawDelivered, sawText bool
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
		case "approval_required":
			sawApproval = true
			runID, _ := ev["run_id"].(string)
			aprID, _ := ev["approval_id"].(string)
			go func(rID, aID string) {
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/channels/api/runs/"+rID+"/approvals/"+aID, strings.NewReader(`{"decision":"once"}`))
				req.Header.Set("Authorization", "Bearer secret-bearer-token")
				req.Header.Set("Content-Type", "application/json")
				if r, e := http.DefaultClient.Do(req); e == nil {
					_ = r.Body.Close()
				}
			}(runID, aprID)
		case "file_delivered":
			if ev["filename"] == "report.txt" {
				sawDelivered = true
			}
		case "text_delta":
			if txt, _ := ev["text"].(string); strings.Contains(txt, "All done") {
				sawText = true
			}
		}
	}

	if !sawSession || !sawApproval || !sawDelivered || !sawText {
		t.Fatalf("missing SSE events: session=%v approval=%v delivered=%v text=%v", sawSession, sawApproval, sawDelivered, sawText)
	}

	// 4. Download the generated report.txt via GET /files and verify traversal is blocked.
	dlReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/channels/api/files?user=alice&path=report.txt", nil)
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
