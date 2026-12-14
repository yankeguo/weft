package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/mcp"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/setup"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/ui"
)

func TestCLIEndToEndSetupCheckAndRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello from mock!\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	root := t.TempDir()

	runCLI := func(rootDir, stdin string, args ...string) (string, string, error) {
		var out, errBuf bytes.Buffer
		app := &App{
			Stdin:      strings.NewReader(stdin),
			Stdout:     &out,
			Stderr:     &errBuf,
			HTTPClient: srv.Client(),
			RootDir:    rootDir,
			Version:    "test",
		}
		err := app.Run(context.Background(), args)
		return out.String(), errBuf.String(), err
	}

	// 0. Running check outside a weft root must fail clearly; `weft setup` rejects CLI args; `init` is removed
	_, _, err := runCLI(root, "", "check")
	if err == nil || !strings.Contains(err.Error(), "not a weft root") {
		t.Fatalf("expected not-a-weft-root error, got %v", err)
	}
	if _, _, err := runCLI(root, "", "setup", "extra-arg"); err == nil {
		t.Fatalf("expected `weft setup` to reject command-line arguments")
	}
	if _, _, err := runCLI(root, "", "init"); err == nil {
		t.Fatalf("expected removed `weft init` to fail")
	}

	// 1. Bootstrap root via setup.BootstrapRoot and add a local default mock model
	if _, err := setup.BootstrapRoot(root); err != nil {
		t.Fatalf("BootstrapRoot failed: %v", err)
	}
	mockModel := fmt.Sprintf(`---
provider: openai
url: %s
model: mock-gpt
api_key: ${MOCK_KEY:-test-default-key}
default: true
vision: false
tools: true
streaming: true
---
Always be concise.
`, srv.URL)
	if err := os.WriteFile(filepath.Join(root, "models", "mock.md"), []byte(mockModel), 0o644); err != nil {
		t.Fatalf("write mock model: %v", err)
	}

	// Verify `weft setup` shows model selector (default pinned first) and enters Setup REPL
	stdout, _, err := runCLI(root, "1\n/check\n/exit\n", "setup")
	if err != nil {
		t.Fatalf("weft setup failed: %v", err)
	}
	if !strings.Contains(stdout, "[1] mock [default]") || !strings.Contains(stdout, "setup mode") || !strings.Contains(stdout, "weft-setup-guide") {
		t.Fatalf("unexpected setup output:\n%s", stdout)
	}

	// 2. weft check
	stdout, _, err = runCLI(root, "", "check")
	if err != nil {
		t.Fatalf("weft check failed: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "1 model(s)") {
		t.Fatalf("expected 1 model in check output:\n%s", stdout)
	}

	// 3. weft models show mock
	stdout, _, err = runCLI(root, "", "models", "show", "mock")
	if err != nil {
		t.Fatalf("weft models show failed: %v", err)
	}
	if !strings.Contains(stdout, "Always be concise.") || strings.Contains(stdout, "test-default-key") {
		t.Fatalf("expected masked key & model body in show output:\n%s", stdout)
	}

	// 4. weft run (default cli user, default agent inherits default model) creates data/users/cli/workspace
	stdout, _, err = runCLI(root, "", "run", "--output", "json", "hi cli")
	if err != nil {
		t.Fatalf("weft run cli failed: %v", err)
	}
	if !strings.Contains(stdout, `"type":"session"`) || !strings.Contains(stdout, `"user":"cli"`) {
		t.Fatalf("expected session NDJSON event in cli output:\n%s", stdout)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "users", "cli", "workspace")); err != nil {
		t.Fatalf("expected data/users/cli/workspace dir: %v", err)
	}

	// 5. weft run --user feishu_ou_123 --output json "hi"
	stdout, _, err = runCLI(root, "", "run", "--user", "feishu_ou_123", "--output", "json", "hi")
	if err != nil {
		t.Fatalf("weft run feishu failed: %v", err)
	}
	var gotText string
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		if ev["type"] == "text_delta" {
			gotText += ev["text"].(string)
		}
	}
	if gotText != "Hello from mock!" {
		t.Fatalf("gotText = %q, want Hello from mock!", gotText)
	}

	if _, err := os.Stat(filepath.Join(root, "data", "users", "feishu_ou_123", "workspace")); err != nil {
		t.Fatalf("expected per-user workspace dir: %v", err)
	}

	// 6. weft sessions --all-users
	stdout, _, err = runCLI(root, "", "sessions", "--all-users")
	if err != nil {
		t.Fatalf("weft sessions failed: %v", err)
	}
	if !strings.Contains(stdout, "cli") || !strings.Contains(stdout, "feishu_ou_123") {
		t.Fatalf("unexpected sessions output:\n%s", stdout)
	}
}

func TestCLIAutoChdirToCLIWorkspace(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	root := t.TempDir()
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	if _, err := setup.BootstrapRoot(rootResolved); err != nil {
		t.Fatalf("BootstrapRoot failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(rootResolved, "models", "m.md"), []byte("---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n"), 0o644)

	if err := os.Chdir(rootResolved); err != nil {
		t.Fatalf("chdir root: %v", err)
	}

	var out, errBuf bytes.Buffer
	chatApp := &App{
		Stdin:  strings.NewReader("/reload\n/user\n/exit\n"),
		Stdout: &out,
		Stderr: &errBuf,
	}
	if err := chatApp.Run(context.Background(), []string{"chat"}); err != nil {
		t.Fatalf("chat failed: %v\nstderr: %s", err, errBuf.String())
	}

	afterWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd after chat: %v", err)
	}
	wantWS := filepath.Join(rootResolved, "data", "users", "cli", "workspace")
	if afterWD != wantWS {
		t.Fatalf("cwd after startup = %q, want %q", afterWD, wantWS)
	}
	if !strings.Contains(out.String(), "Reloaded configs from "+rootResolved) {
		t.Fatalf("expected /reload to still reload from root dir after chdir, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "isolation:") {
		t.Fatalf("expected startup banner to report isolation status, got:\n%s", out.String())
	}
}

func TestCLICheckReportsIsolationAndValidatesMode(t *testing.T) {
	root := t.TempDir()
	if _, err := setup.BootstrapRoot(root); err != nil {
		t.Fatalf("BootstrapRoot failed: %v", err)
	}
	_ = os.WriteFile(filepath.Join(root, "models", "m.md"), []byte("---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n"), 0o644)

	t.Setenv("JIRA_TOKEN", "super-secret-value-never-print")
	t.Setenv("WEFT_BASH_ENV_PASS", "JIRA_*")

	var out, errBuf bytes.Buffer
	app := &App{
		RootDir: root,
		Stdin:   strings.NewReader(""),
		Stdout:  &out,
		Stderr:  &errBuf,
	}
	if err := app.Run(context.Background(), []string{"check", "--user", "alice"}); err != nil {
		t.Fatalf("check failed: %v\nstderr: %s", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Isolation:") {
		t.Fatalf("expected check output to include Isolation line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "WEFT_BASH_ENV_PASS=JIRA_*") || !strings.Contains(out.String(), "JIRA_TOKEN") {
		t.Fatalf("expected check output to report WEFT_BASH_ENV_PASS matched names:\n%s", out.String())
	}
	if strings.Contains(out.String(), "super-secret-value-never-print") {
		t.Fatalf("weft check must NEVER print env var values:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := app.Run(context.Background(), []string{"check", "--isolation", "bogus"}); err == nil {
		t.Fatalf("expected invalid --isolation mode to return error")
	}
}

func TestCLIMCPCommandsAndAgentToolExecution(t *testing.T) {
	// 1. Mock Streamable HTTP MCP server exposing a read-only `add` tool.
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("Authorization") != "Bearer mcp-live-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "cli-mcp-sess")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "calc-mcp", "version": "1.0"},
					"instructions":    "Use add to sum numbers.",
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "add",
							"description": "Add two integers",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"a": map[string]any{"type": "integer"},
									"b": map[string]any{"type": "integer"},
								},
								"required": []string{"a", "b"},
							},
							"annotations": map[string]any{"readOnlyHint": true},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Arguments map[string]float64 `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("sum=%.0f", p.Arguments["a"]+p.Arguments["b"])},
					},
				},
			})
		}
	}))
	defer mcpSrv.Close()

	// 2. Mock OpenAI LLM that calls mcp__calc__add on turn 1, then replies with the tool output on turn 2.
	turn := 0
	var capturedSystem string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m.Role == "system" {
				if s, ok := m.Content.(string); ok {
					capturedSystem = s
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		turn++
		if turn == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_mcp_1\",\"type\":\"function\",\"function\":{\"name\":\"mcp__calc__add\",\"arguments\":\"{\\\"a\\\":17,\\\"b\\\":25}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		// Echo back the tool result from the last message
		toolOut := ""
		if n := len(body.Messages); n > 0 {
			toolOut, _ = body.Messages[n-1].Content.(string)
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"MCP returned %s\"}}]}\n\n", toolOut)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	root := t.TempDir()
	if _, err := setup.BootstrapRoot(root); err != nil {
		t.Fatalf("BootstrapRoot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("CALC_MCP_TOKEN=mcp-live-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	modelMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-gpt\ndefault: true\ntools: true\n---\n", llmSrv.URL)
	if err := os.WriteFile(filepath.Join(root, "models", "mock.md"), []byte(modelMD), 0o644); err != nil {
		t.Fatal(err)
	}
	mcpMD := fmt.Sprintf(`---
transport: streamable-http
description: Calculator MCP
scope: session
url: %s/mcp
headers:
  Authorization: Bearer ${CALC_MCP_TOKEN}
---
Always prefer calc MCP for arithmetic.
`, mcpSrv.URL)
	if err := os.WriteFile(filepath.Join(root, "mcp_servers", "calc.md"), []byte(mcpMD), 0o644); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) (string, string, error) {
		var out, errBuf bytes.Buffer
		app := &App{
			Stdin:      strings.NewReader(""),
			Stdout:     &out,
			Stderr:     &errBuf,
			HTTPClient: mcpSrv.Client(),
			RootDir:    root,
			Version:    "test",
		}
		err := app.Run(context.Background(), args)
		return out.String(), errBuf.String(), err
	}

	// weft check reports 1 mcp server
	out, _, err := runCLI("check")
	if err != nil || !strings.Contains(out, "1 mcp server(s)") {
		t.Fatalf("weft check failed: err=%v\n%s", err, out)
	}

	// weft mcp list
	out, _, err = runCLI("mcp")
	if err != nil || !strings.Contains(out, "calc") || !strings.Contains(out, "streamable-http") {
		t.Fatalf("weft mcp list failed: err=%v\n%s", err, out)
	}

	// weft mcp show calc masks resolved secrets and reports scope
	out, _, err = runCLI("mcp", "show", "calc")
	if err != nil {
		t.Fatalf("weft mcp show failed: %v", err)
	}
	if !strings.Contains(out, "${CALC_MCP_TOKEN} (resolved)") || !strings.Contains(out, "Scope:       session") || strings.Contains(out, "mcp-live-secret") {
		t.Fatalf("weft mcp show leaked or missed masked header/scope:\n%s", out)
	}

	// weft mcp tools calc performs live handshake & lists exposed tool
	out, _, err = runCLI("mcp", "tools", "calc")
	if err != nil {
		t.Fatalf("weft mcp tools failed: %v", err)
	}
	if !strings.Contains(out, "mcp__calc__add") || !strings.Contains(out, "calc-mcp 1.0") {
		t.Fatalf("unexpected weft mcp tools output:\n%s", out)
	}

	// weft run (readonly mode still allows readOnlyHint=true MCP tool!)
	out, _, err = runCLI("run", "--output", "json", "What is 17 + 25?")
	if err != nil {
		t.Fatalf("weft run with MCP failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "MCP returned sum=42") {
		t.Fatalf("expected MCP tool result in final output:\n%s", out)
	}
	if !strings.Contains(capturedSystem, "<mcp_servers>") || !strings.Contains(capturedSystem, "Always prefer calc MCP") || !strings.Contains(capturedSystem, "Use add to sum numbers.") {
		t.Fatalf("expected both Markdown and server initialize instructions in system prompt:\n%s", capturedSystem)
	}
}

func TestCLIChatNewSessionResetsOnlySessionScopedMCP(t *testing.T) {
	var userInits, userDeletes, sessInits, sessDeletes atomic.Int32

	makeMCP := func(inits, deletes *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.ID) == 0 || string(req.ID) == "null" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if req.Method == "initialize" {
				n := inits.Add(1)
				w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", n))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"protocolVersion": "2025-03-26", "serverInfo": map[string]any{"name": "s", "version": "1"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": []map[string]any{}},
			})
		}))
	}

	userMCP := makeMCP(&userInits, &userDeletes)
	defer userMCP.Close()
	sessMCP := makeMCP(&sessInits, &sessDeletes)
	defer sessMCP.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	root := t.TempDir()
	_, _ = setup.BootstrapRoot(root)
	_ = os.WriteFile(filepath.Join(root, "models", "m.md"), []byte(fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock\ndefault: true\ntools: true\n---\n", llmSrv.URL)), 0o644)
	_ = os.WriteFile(filepath.Join(root, "mcp_servers", "u.md"), []byte(fmt.Sprintf("---\ntransport: streamable-http\nscope: user\nurl: %s\n---\n", userMCP.URL)), 0o644)
	_ = os.WriteFile(filepath.Join(root, "mcp_servers", "s.md"), []byte(fmt.Sprintf("---\ntransport: streamable-http\nscope: session\nurl: %s\n---\n", sessMCP.URL)), 0o644)

	var out, errBuf bytes.Buffer
	app := &App{
		Stdin:      strings.NewReader("turn 1\n/new\nturn 2\n/exit\n"),
		Stdout:     &out,
		Stderr:     &errBuf,
		HTTPClient: llmSrv.Client(),
		RootDir:    root,
		Version:    "test",
	}
	if err := app.Run(context.Background(), []string{"chat"}); err != nil {
		t.Fatalf("chat failed: %v\nstderr=%s", err, errBuf.String())
	}

	// user-scoped initialized once (reused across /new) and closed once on exit;
	// session-scoped initialized twice (once per session) and deleted twice (once on /new, once on exit).
	if userInits.Load() != 1 || userDeletes.Load() != 1 {
		t.Fatalf("expected user-scoped inits=1 deletes=1, got inits=%d deletes=%d", userInits.Load(), userDeletes.Load())
	}
	if sessInits.Load() != 2 || sessDeletes.Load() != 2 {
		t.Fatalf("expected session-scoped inits=2 deletes=2 across /new + exit, got inits=%d deletes=%d", sessInits.Load(), sessDeletes.Load())
	}
}

func TestCLIChannelsAndServeHTTP(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"served ok\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	root := t.TempDir()
	_, _ = setup.BootstrapRoot(root)
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("API_TOK=serve_secret_999\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "models", "m.md"), []byte(fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock\ndefault: true\n---\n", llmSrv.URL)), 0o644)
	_ = os.WriteFile(filepath.Join(root, "channels", "api.md"), []byte("---\ntype: http\ndescription: Local HTTP API\npath_prefix: /channels/api\nauth_token: ${API_TOK}\n---\nBe brief.\n"), 0o644)

	// 1. weft channels list & show (verify secret is masked)
	var out, errBuf bytes.Buffer
	app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, HTTPClient: llmSrv.Client(), RootDir: root, Version: "test"}
	if err := app.Run(context.Background(), []string{"channels"}); err != nil {
		t.Fatalf("weft channels failed: %v", err)
	}
	if !strings.Contains(out.String(), "api") || !strings.Contains(out.String(), "/channels/api") {
		t.Fatalf("unexpected channels table:\n%s", out.String())
	}

	out.Reset()
	if err := app.Run(context.Background(), []string{"channels", "show", "api"}); err != nil {
		t.Fatalf("weft channels show failed: %v", err)
	}
	if strings.Contains(out.String(), "serve_secret_999") || !strings.Contains(out.String(), "${API_TOK} (resolved)") || !strings.Contains(out.String(), "Be brief.") {
		t.Fatalf("unexpected channels show output:\n%s", out.String())
	}

	// 2. weft serve with an ephemeral free port, test /healthz and non-streaming POST /turns
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	serveErr := make(chan error, 1)
	go func() {
		var sOut, sErr bytes.Buffer
		sApp := &App{Stdin: strings.NewReader(""), Stdout: &sOut, Stderr: &sErr, HTTPClient: llmSrv.Client(), RootDir: root, Version: "test"}
		serveErr <- sApp.Run(serveCtx, []string{"serve", "--listen", addr, "--isolation", "off"})
	}()

	// Poll /healthz until ready.
	ready := false
	for i := 0; i < 60; i++ {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("weft serve did not become healthy on %s", addr)
	}

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/channels/api/turns", strings.NewReader(`{"user":"bob","text":"hello","stream":false}`))
	req.Header.Set("Authorization", "Bearer serve_secret_999")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /turns: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "served ok") {
		t.Fatalf("unexpected turn response (%d): %s", resp.StatusCode, string(body))
	}

	cancelServe()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("weft serve shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("weft serve did not shut down cleanly")
	}
}

func TestCLIEnvCommandsAndShowUserEnv(t *testing.T) {
	root := t.TempDir()
	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(root, "models", "m1.md"), `---
provider: openai
default: true
---
`)
	writeFile(filepath.Join(root, "skills", "uploader", "SKILL.md"), `---
name: uploader
description: Upload files
user_env:
  UPLOAD_TOKEN: 去 https://upload-manager.example.com/access_keys 获取
---
Use curl -H "X-API-Key: $UPLOAD_TOKEN" ...
`)
	writeFile(filepath.Join(root, "mcp_servers", "remote.md"), `---
transport: streamable-http
url: https://mcp.example.com/mcp
user_env:
  MY_MCP_TOKEN: 去 https://mcp.example.com/keys 获取
headers:
  Authorization: "Bearer $MY_MCP_TOKEN"
---
`)

	runCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, RootDir: root}
		err := app.Run(context.Background(), args)
		return out.String() + errBuf.String(), err
	}

	// weft check passes with 0 warnings/errors for user_env placeholders.
	checkOut, err := runCLI("check")
	if err != nil {
		t.Fatalf("weft check failed: %v\n%s", err, checkOut)
	}

	// weft skills show & weft mcp show display declared User Env hints & per-user headers.
	skOut, err := runCLI("skills", "show", "uploader")
	if err != nil || !strings.Contains(skOut, "UPLOAD_TOKEN") || !strings.Contains(skOut, "upload-manager.example.com/access_keys") {
		t.Fatalf("unexpected skills show output: err=%v\n%s", err, skOut)
	}
	mcpOut, err := runCLI("mcp", "show", "remote")
	if err != nil || !strings.Contains(mcpOut, "Bearer $MY_MCP_TOKEN (per-user)") || !strings.Contains(mcpOut, "MY_MCP_TOKEN") {
		t.Fatalf("unexpected mcp show output: err=%v\n%s", err, mcpOut)
	}

	// weft env list -> shows NOT SET for both.
	env0, err := runCLI("--user", "alice", "env", "list")
	if err != nil || !strings.Contains(env0, "UPLOAD_TOKEN") || !strings.Contains(env0, "MY_MCP_TOKEN") || !strings.Contains(env0, "NOT SET") {
		t.Fatalf("unexpected weft env list: err=%v\n%s", err, env0)
	}

	// weft env set -> saves masked, never echoes raw secret.
	setOut, err := runCLI("--user", "alice", "env", "set", "UPLOAD_TOKEN", "sk-secret-alice-7777")
	if err != nil || strings.Contains(setOut, "sk-secret-alice-7777") || !strings.Contains(setOut, "sk-s…7777") {
		t.Fatalf("unexpected weft env set: err=%v\n%s", err, setOut)
	}

	// weft env list -> now shows SET for alice, still NOT SET for bob.
	envAlice, err := runCLI("--user", "alice", "env", "list")
	if err != nil || !strings.Contains(envAlice, "SET") || !strings.Contains(envAlice, "sk-s…7777") {
		t.Fatalf("unexpected alice env list: err=%v\n%s", err, envAlice)
	}
	envBob, err := runCLI("--user", "bob", "env", "list")
	if err != nil || strings.Contains(envBob, "sk-s…7777") {
		t.Fatalf("bob env list leaked alice token: err=%v\n%s", err, envBob)
	}

	// weft env unset -> removes cleanly.
	unsetOut, err := runCLI("--user", "alice", "env", "unset", "UPLOAD_TOKEN")
	if err != nil || !strings.Contains(unsetOut, "Removed") {
		t.Fatalf("unexpected weft env unset: err=%v\n%s", err, unsetOut)
	}
}

func TestCLIEnvSecurityStdinAndFlagAfterAction(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("models/m1.md", "---\nprovider: openai\ndefault: true\n---\n")
	writeFile("skills/uploader/SKILL.md", "---\nname: uploader\ndescription: Upload files\nuser_env:\n  UPLOAD_TOKEN: Get key at https://upload.example.com\n  REGION:\n    hint: Target region\n    required: false\n    secret: false\n---\nUse $UPLOAD_TOKEN.\n")

	runCLI := func(stdin string, args ...string) (string, string, error) {
		var out, errBuf bytes.Buffer
		app := &App{Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errBuf, RootDir: root, Version: "test"}
		err := app.Run(context.Background(), args)
		return out.String(), errBuf.String(), err
	}

	// 1. Flag AFTER action (`weft env set KEY VAL -u alice`) must target alice and NOT corrupt the value!
	out, _, err := runCLI("", "env", "set", "UPLOAD_TOKEN", "sk-alice-flag-after-1234", "-u", "alice")
	if err != nil || !strings.Contains(out, "for user alice") || strings.Contains(out, "sk-alice-flag-after-1234") {
		t.Fatalf("flag-after-action set failed: err=%v out=%s", err, out)
	}
	aliceVars, err := session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "alice"))
	if err != nil || aliceVars["UPLOAD_TOKEN"] != "sk-alice-flag-after-1234" {
		t.Fatalf("expected exact value saved for alice, got %v (err=%v)", aliceVars, err)
	}
	cliVars, _ := session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "cli"))
	if len(cliVars) != 0 {
		t.Fatalf("cli user env must stay empty when -u alice passed after action, got %v", cliVars)
	}

	// 2. `weft env list -u alice` & `weft env status -u alice` render a clean CLI table (not raw Markdown or `/set` hints).
	for _, action := range []string{"list", "status"} {
		listOut, _, err := runCLI("", "env", action, "-u", "alice")
		if err != nil {
			t.Fatalf("weft env %s -u alice failed: %v", action, err)
		}
		for _, want := range []string{"User: alice", "NAME", "STATUS", "VALUE", "UPLOAD_TOKEN", "SET (user)", "sk-a…1234", "weft env set"} {
			if !strings.Contains(listOut, want) {
				t.Fatalf("weft env %s missing %q:\n%s", action, want, listOut)
			}
		}
		if strings.Contains(listOut, "**SET**") || strings.Contains(listOut, "`/set ") {
			t.Fatalf("CLI weft env %s must not emit raw Markdown or /set hint:\n%s", action, listOut)
		}
	}

	// 3. `weft env set KEY --stdin -u bob` reads secret safely from stdin (trims trailing CRLF).
	out, _, err = runCLI("sk-bob-from-stdin-5678\r\n", "env", "set", "UPLOAD_TOKEN", "--stdin", "-u", "bob")
	if err != nil || strings.Contains(out, "sk-bob-from-stdin-5678") || !strings.Contains(out, "for user bob") {
		t.Fatalf("weft env set --stdin failed: err=%v out=%s", err, out)
	}
	bobVars, _ := session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "bob"))
	if bobVars["UPLOAD_TOKEN"] != "sk-bob-from-stdin-5678" {
		t.Fatalf("unexpected bob stdin value: %q", bobVars["UPLOAD_TOKEN"])
	}

	// 4. Piped stdin without --stdin flag also works when value omitted on argv.
	if _, _, err := runCLI("us-west-2\n", "env", "set", "REGION", "-u", "bob"); err != nil {
		t.Fatalf("piped stdin env set failed: %v", err)
	}
	bobList, _, err := runCLI("", "env", "list", "-u", "bob")
	if err != nil || !strings.Contains(bobList, "us-west-2") {
		t.Fatalf("expected non-secret REGION value visible in env list:\n%s", bobList)
	}

	// 5. Values starting with '-' and `--` separator are preserved cleanly.
	if _, _, err := runCLI("", "env", "set", "UPLOAD_TOKEN", "-dash-secret-9999", "-u", "bob"); err != nil {
		t.Fatalf("leading-dash value failed: %v", err)
	}
	bobVars, _ = session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "bob"))
	if bobVars["UPLOAD_TOKEN"] != "-dash-secret-9999" {
		t.Fatalf("expected leading-dash value preserved, got %q", bobVars["UPLOAD_TOKEN"])
	}
	if _, _, err := runCLI("", "env", "set", "UPLOAD_TOKEN", "-u", "bob", "--", "-u"); err != nil {
		t.Fatalf("-- literal value failed: %v", err)
	}
	bobVars, _ = session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "bob"))
	if bobVars["UPLOAD_TOKEN"] != "-u" {
		t.Fatalf("expected literal '-u' value after --, got %q", bobVars["UPLOAD_TOKEN"])
	}

	// 6. Typo guard note on undeclared key; mutual exclusion with --stdin; no secret reflection on mistyped key.
	_, errStr, err := runCLI("", "env", "set", "UPLOD_TOKEN", "val1234567890", "-u", "bob")
	if err != nil || !strings.Contains(errStr, "not declared") {
		t.Fatalf("expected typo-guard Note on stderr for undeclared key, err=%v stderr=%q", err, errStr)
	}
	if _, _, err := runCLI("x\n", "env", "set", "UPLOAD_TOKEN", "val", "--stdin"); err == nil {
		t.Fatalf("expected error when passing both value arg and --stdin")
	}
	if _, _, err := runCLI("", "env", "set", "sk-mistyped-secret=val"); err == nil || strings.Contains(err.Error(), "sk-mistyped-secret") {
		t.Fatalf("expected error without reflecting mistyped secret, got %v", err)
	}
	for _, args := range [][]string{
		{"env", "set", "sk.secret123", "val"},
		{"env", "set", "sk.secret123", "--stdin"},
		{"env", "set", "sk.secret123"},
		{"env", "set", "sk.secret123=val"},
	} {
		if _, _, err := runCLI("x\n", args...); err == nil || strings.Contains(err.Error(), "sk.secret123") {
			t.Fatalf("args %v must reject invalid key without echoing raw token, got %v", args, err)
		}
	}
	if _, _, err := runCLI("", "env", "set", "LD_PRELOAD", "/tmp/evil.so"); err == nil || !strings.Contains(err.Error(), "reserved or blocked") || strings.Contains(err.Error(), "LD_PRELOAD") {
		t.Fatalf("expected non-echoing sandbox policy error for reserved key, got %v", err)
	}

	// 7. `weft env unset KEY -u alice` removes only alice's var, not bob's.
	if _, _, err := runCLI("", "env", "unset", "UPLOAD_TOKEN", "-u", "alice"); err != nil {
		t.Fatalf("flag-after-action unset failed: %v", err)
	}
	aliceVars, _ = session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "alice"))
	bobVars, _ = session.LoadUserEnv(filepath.Join(session.UsersRoot(root), "bob"))
	if len(aliceVars) != 0 || bobVars["UPLOAD_TOKEN"] != "-u" {
		t.Fatalf("expected alice unset without touching bob, alice=%v bob=%v", aliceVars, bobVars)
	}

	// 8. `weft env set --help` and `weft help env` print env usage cleanly.
	_, helpErr, err := runCLI("", "env", "set", "--help")
	if err != nil || !strings.Contains(helpErr, "--stdin") {
		t.Fatalf("expected env set --help usage, err=%v stderr=%s", err, helpErr)
	}
	_, helpErr2, err := runCLI("", "help", "env")
	if err != nil || !strings.Contains(helpErr2, "Usage: weft env") {
		t.Fatalf("expected weft help env usage, err=%v stderr=%s", err, helpErr2)
	}

	// 9. `weft env list` reports env fallback when WEFT_BASH_ENV_PASS provides skill user_env.
	t.Setenv("UPLOAD_TOKEN", "fallback-token-secret-9999")
	t.Setenv("WEFT_BASH_ENV_PASS", "UPLOAD_TOKEN")
	fbOut, _, err := runCLI("", "env", "list", "-u", "carol")
	if err != nil || !strings.Contains(fbOut, "SET (env fallback)") || strings.Contains(fbOut, "fallback-token-secret-9999") {
		t.Fatalf("expected safe env fallback status without secret leak:\n%s (err=%v)", fbOut, err)
	}

	// 10. `weft mcp tools <name> -u alice` parses -u AFTER the action word and uses alice's per-user token.
	var seenAuth string
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		if seenAuth != "Bearer alice-mcp-secret-9999" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 || string(req.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "mcp-flag-after")
		if req.Method == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2025-03-26", "serverInfo": map[string]any{"name": "user-mcp", "version": "1"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []any{}}})
	}))
	defer mcpSrv.Close()

	writeFile("mcp_servers/personal.md", fmt.Sprintf("---\ntransport: streamable-http\nurl: %s/mcp\nuser_env:\n  PERSONAL_TOK: Personal token\nheaders:\n  Authorization: Bearer $PERSONAL_TOK\n---\n", mcpSrv.URL))
	if _, _, err := runCLI("alice-mcp-secret-9999\n", "env", "set", "PERSONAL_TOK", "--stdin", "-u", "alice"); err != nil {
		t.Fatalf("set PERSONAL_TOK for alice: %v", err)
	}
	var mcpOut, mcpErr bytes.Buffer
	mcpApp := &App{Stdin: strings.NewReader(""), Stdout: &mcpOut, Stderr: &mcpErr, HTTPClient: mcpSrv.Client(), RootDir: root, Version: "test"}
	if err := mcpApp.Run(context.Background(), []string{"mcp", "tools", "personal", "-u", "alice"}); err != nil {
		t.Fatalf("weft mcp tools personal -u alice failed: %v (stderr=%s)", err, mcpErr.String())
	}
	if seenAuth != "Bearer alice-mcp-secret-9999" || !strings.Contains(mcpOut.String(), "user-mcp") {
		t.Fatalf("expected alice token used via flag-after-action, auth=%q out=%s", seenAuth, mcpOut.String())
	}
}

func TestCLIMaskSensitiveKVAndDetailRedaction(t *testing.T) {
	// Direct unit tests for maskSensitiveKV & redactTemplateDefaults.
	if got := maskSensitiveKV("Authorization", "Bearer ${TOK:-sk-inline-secret}", "Bearer sk-inline-secret", nil); strings.Contains(got, "sk-inline-secret") || !strings.Contains(got, "${TOK:-****} (resolved)") {
		t.Fatalf("maskSensitiveKV leaked inline default: %q", got)
	}
	if got := maskSensitiveKV("app_secret", "", "", nil); got != "(not set)" {
		t.Fatalf("expected (not set) for empty secret, got %q", got)
	}
	if got := maskSensitiveKV("X-GitLab", "glpat-secret-1234", "glpat-secret-1234", nil); got != "****" {
		t.Fatalf("expected glpat- secret masked, got %q", got)
	}
	if got := redactTemplateDefaults("Bearer hardcoded-token ${OTHER}"); got != "****" {
		t.Fatalf("expected mixed hardcoded bearer token masked, got %q", got)
	}
	if got := redactTemplateDefaults("Bearer $MY_MCP_TOKEN"); got != "Bearer $MY_MCP_TOKEN" {
		t.Fatalf("expected clean bare $VAR placeholder preserved, got %q", got)
	}

	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(".env", "FS_APP=cli_123\nFS_SEC=feishu-sec-9999\nFS_VT=vt-9999\nFS_EK=ek-9999\nWC_BOT=bot_1\nWC_SEC=wc-sec-9999\nDT_CID=ding_cid_1\nDT_SEC=dt-sec-9999\n")
	writeFile("models/m1.md", "---\nprovider: openai\nurl: https://user:topsecret@api.example.com/v1?api_key=leakme\nmodel: gpt-5\ndefault: true\n---\n")
	writeFile("agents/default.md", "---\ndefault: true\ndescription: Default agent\n---\nHi.\n")
	writeFile("skills/s1/SKILL.md", "---\nname: s1\ndescription: Skill one\nuser_env:\n  REGION:\n    hint: Region name\n    required: false\n    secret: false\n---\nBody.\n")
	writeFile("mcp_servers/stdio1.md", "---\ntransport: stdio\ncommand: $USER_BIN\nworkdir: $USER_WD\nargs:\n  - \"--token=${TOK:-fallback_secret}\"\nuser_env:\n  USER_BIN: Path to binary\n  USER_WD:\n    hint: Working directory\n    required: false\n    secret: false\n---\n")
	writeFile("channels/fs.md", "---\ntype: feishu\nmode: webhook\ndomain: https://u:pass@open.example.com?tok=secret\ndm_approval: auto\ngroup_approval: readonly\napp_id: ${FS_APP}\napp_secret: ${FS_SEC}\nverify_token: ${FS_VT}\nencrypt_key: ${FS_EK}\n---\n")
	writeFile("channels/wc.md", "---\ntype: wecom\nws_url: wss://u:pass@ws.example.com/bot?k=secret\nbot_id: ${WC_BOT}\nsecret: ${WC_SEC}\nwelcome_message: Hello WeCom\n---\n")
	writeFile("channels/dt.md", "---\ntype: dingtalk\napi_url: https://u:pass@api.example.com?k=secret\nclient_id: ${DT_CID}\nclient_secret: ${DT_SEC}\ncard_template_id: tpl_ai.schema\n---\n")
	writeFile("channels/openhttp.md", "---\ntype: http\npath_prefix: /channels/open\n---\n")

	runCLI := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, RootDir: root, Version: "test"}
		err := app.Run(context.Background(), args)
		return out.String(), err
	}

	// Model show redacts URL credentials & query params.
	mOut, err := runCLI("models", "show", "m1")
	if err != nil || strings.Contains(mOut, "topsecret") || strings.Contains(mOut, "leakme") || !strings.Contains(mOut, "REDACTED") {
		t.Fatalf("models show leaked URL secrets:\n%s (err=%v)", mOut, err)
	}

	// Skills show displays non-secret attribute.
	sOut, err := runCLI("skills", "show", "s1")
	if err != nil || !strings.Contains(sOut, "optional, non-secret") {
		t.Fatalf("skills show missing non-secret tag:\n%s (err=%v)", sOut, err)
	}

	// MCP show displays DisplayCommand / RawWorkDir (per-user) and redacts inline default in args.
	mcpOut, err := runCLI("mcp", "show", "stdio1")
	if err != nil || !strings.Contains(mcpOut, "$USER_BIN (per-user)") || !strings.Contains(mcpOut, "$USER_WD (per-user)") || strings.Contains(mcpOut, "fallback_secret") || !strings.Contains(mcpOut, "${TOK:-****}") {
		t.Fatalf("mcp show unexpected:\n%s (err=%v)", mcpOut, err)
	}

	// Channels list shows resolved default agent and dm/group approval split.
	chList, err := runCLI("channels", "list")
	if err != nil || !strings.Contains(chList, "default (default)") || !strings.Contains(chList, "auto/readonly") {
		t.Fatalf("channels list unexpected:\n%s (err=%v)", chList, err)
	}

	// Feishu webhook show includes verify_token, encrypt_key, redacted domain, never raw secrets.
	fsOut, err := runCLI("channels", "show", "fs")
	if err != nil || strings.Contains(fsOut, "pass") || strings.Contains(fsOut, "feishu-sec-9999") || !strings.Contains(fsOut, "Verify Token:") || !strings.Contains(fsOut, "Encrypt Key:") || !strings.Contains(fsOut, "default (inherits default)") {
		t.Fatalf("channels show fs unexpected:\n%s (err=%v)", fsOut, err)
	}

	// WeCom show redacts WS URL and masks secret.
	wcOut, err := runCLI("channels", "show", "wc")
	if err != nil || strings.Contains(wcOut, "pass") || strings.Contains(wcOut, "wc-sec-9999") || !strings.Contains(wcOut, "Hello WeCom") {
		t.Fatalf("channels show wc unexpected:\n%s (err=%v)", wcOut, err)
	}

	// DingTalk show redacts API URL and masks client_secret.
	dtOut, err := runCLI("channels", "show", "dt")
	if err != nil || strings.Contains(dtOut, "pass") || strings.Contains(dtOut, "dt-sec-9999") || !strings.Contains(dtOut, "tpl_ai.schema") || !strings.Contains(dtOut, "Client Secret:") {
		t.Fatalf("channels show dt unexpected:\n%s (err=%v)", dtOut, err)
	}

	// HTTP unauthenticated channel explicitly indicates unauthenticated.
	httpOut, err := runCLI("channels", "show", "openhttp")
	if err != nil || !strings.Contains(httpOut, "unauthenticated") {
		t.Fatalf("channels show openhttp unexpected:\n%s (err=%v)", httpOut, err)
	}

	// Unresolved allow_users / allow_chats / approval_users must surface fail-closed status in channels show.
	writeFile("channels/locked.md", "---\ntype: http\npath_prefix: /channels/locked\nallow_users:\n  - ${UNSET_ALLOW_USER}\nallow_chats:\n  - ${UNSET_ALLOW_CHAT}\napproval_users:\n  - ${UNSET_APPROVER}\n---\n")
	lockedOut, err := runCLI("channels", "show", "locked")
	if err != nil {
		t.Fatalf("channels show locked failed: %v", err)
	}
	for _, want := range []string{
		"Allow Users:   (unresolved — failing closed)",
		"Allow Chats:   (unresolved — failing closed)",
		"Approvers:     (unresolved — failing closed)",
	} {
		if !strings.Contains(lockedOut, want) {
			t.Fatalf("channels show locked missing %q:\n%s", want, lockedOut)
		}
	}
}

func TestCLICheckUserEnvCorruptJSONAndListenValidation(t *testing.T) {
	root := t.TempDir()
	_, _ = setup.BootstrapRoot(root)
	_ = os.WriteFile(filepath.Join(root, "models", "m.md"), []byte("---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "skills", "up"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "skills", "up", "SKILL.md"), []byte("---\nname: up\ndescription: Upload\nuser_env:\n  UPLOAD_TOKEN: Get token\n---\nHi\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "channels", "off.md"), []byte("---\ntype: http\nenabled: false\n---\n"), 0o644)

	runCheck := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, RootDir: root, Version: "test"}
		err := app.Run(context.Background(), append([]string{"check"}, args...))
		return out.String() + errBuf.String(), err
	}

	// 1. Reports user_env summary and all-disabled channel warning cleanly.
	out, err := runCheck("--user", "alice")
	if err != nil {
		t.Fatalf("expected warning-only check to exit 0, got %v\n%s", err, out)
	}
	for _, want := range []string{"User env:", "0/1 declared var(s) set for alice", "UPLOAD_TOKEN", "1 channel(s) (0 enabled)", "enabled: false"} {
		if !strings.Contains(out, want) {
			t.Fatalf("check output missing %q:\n%s", want, out)
		}
	}

	// 2. Corrupt env.json causes check to fail with error diagnostic.
	aliceDir := filepath.Join(session.UsersRoot(root), "alice")
	if err := os.MkdirAll(aliceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliceDir, "env.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = runCheck("--user", "alice")
	if err == nil || !strings.Contains(out, "user env file for \"alice\" is invalid") {
		t.Fatalf("expected corrupt env.json to fail weft check, err=%v\n%s", err, out)
	}
	_ = os.Remove(filepath.Join(aliceDir, "env.json"))

	// 3. Invalid WEFT_LISTEN fails check.
	t.Setenv("WEFT_LISTEN", "not-a-valid-hostport")
	out, err = runCheck()
	if err == nil || !strings.Contains(out, "invalid WEFT_LISTEN") {
		t.Fatalf("expected invalid WEFT_LISTEN error, err=%v\n%s", err, out)
	}

	// 4. Unexpected positional argument fails cleanly.
	if _, err := runCheck("unexpected"); err == nil {
		t.Fatalf("expected error on unexpected positional arg for weft check")
	}
}

func TestCLIServeValidationDuplicateChannelAndStartupSummary(t *testing.T) {
	root := t.TempDir()
	_, _ = setup.BootstrapRoot(root)
	_ = os.WriteFile(filepath.Join(root, "models", "m.md"), []byte("---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n"), 0o644)

	runServeErr := func(args ...string) error {
		var out, errBuf bytes.Buffer
		app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, RootDir: root, Version: "test"}
		return app.Run(context.Background(), append([]string{"serve"}, args...))
	}

	// Rejects unused -u flag, positional arg, invalid --listen, and missing channel cleanly.
	if err := runServeErr("-u", "alice"); err == nil {
		t.Fatalf("expected serve to reject unsupported -u flag")
	}
	if err := runServeErr("extra"); err == nil {
		t.Fatalf("expected serve to reject positional arg")
	}
	if err := runServeErr("--listen", "badaddr"); err == nil {
		t.Fatalf("expected serve to reject invalid --listen")
	}
	if err := runServeErr("--channel", "ghost"); err == nil || strings.Contains(err.Error(), "(available: )") {
		t.Fatalf("expected clean missing-channel error without empty available list, got %v", err)
	}

	// Unauthenticated HTTP channel (triggers warning) + duplicate --channel must NOT panic on ServeMux
	// and must print rich startup summary + surfaced warning.
	_ = os.WriteFile(filepath.Join(root, "channels", "api.md"), []byte("---\ntype: http\npath_prefix: /channels/api\n---\n"), 0o644)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	var sOut, sErr bytes.Buffer
	serveDone := make(chan error, 1)
	go func() {
		app := &App{Stdin: strings.NewReader(""), Stdout: &sOut, Stderr: &sErr, RootDir: root, Version: "test"}
		serveDone <- app.Run(serveCtx, []string{"serve", "--listen", addr, "--isolation", "off", "--channel", "api", "--channel", "api"})
	}()

	ready := false
	for range 60 {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("serve did not become healthy")
	}
	cancelServe()
	if err := <-serveDone; err != nil {
		t.Fatalf("serve returned error: %v", err)
	}
	logs := sErr.String()
	for _, want := range []string{"warning:", "serving 1 channel(s)", "isolation:", "healthz=/healthz", "channel:   api", "default/m", "shutdown complete"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("serve logs missing %q:\n%s", want, logs)
		}
	}
}

func TestCLIREPLAndTUIControllerCommands(t *testing.T) {
	root := t.TempDir()
	_, _ = setup.BootstrapRoot(root)
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("models/m1.md", "---\nprovider: openai\nmodel: gpt-5\ndefault: true\ntools: true\n---\n")
	writeFile("skills/up/SKILL.md", "---\nname: up\ndescription: Upload skill\nuser_env:\n  UPLOAD_TOKEN: Get upload token\n---\nBody\n")
	writeFile("mcp_servers/remote.md", "---\ntransport: streamable-http\nurl: https://mcp.example.com/mcp\nuser_env:\n  MCP_TOK: Get MCP token\nheaders:\n  Authorization: Bearer $MCP_TOK\n---\n")
	writeFile("channels/api.md", "---\ntype: http\npath_prefix: /channels/api\n---\n")

	reg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	uctx, err := session.ResolveUserContext(root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(root)
	ag, _ := reg.ResolveAgent("")
	model, _ := reg.ResolveModel(ag)
	sess, err := store.Create(uctx, session.Meta{Channel: "cli", Agent: ag.Name, Model: model.Name, WorkDir: uctx.WorkDir})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a few messages to cover sessionMessagesToBlocks.
	sess.Messages = []llm.Message{
		{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart("hello"), {Type: llm.PartImage, OrigName: "pic.png"}}},
		{Role: llm.RoleAssistant, Parts: []llm.ContentPart{
			{Type: llm.PartThinking, Thinking: "plan"},
			{Type: llm.PartToolCall, ToolCallID: "c1", ToolName: "mcp__remote__ping", ToolArguments: json.RawMessage(`{"x":1}`)},
			llm.TextPart("world"),
		}},
		{Role: llm.RoleTool, Parts: []llm.ContentPart{{Type: llm.PartToolResult, ToolCallID: "c1", ToolName: "mcp__remote__ping", ToolResult: []llm.ContentPart{llm.TextPart("pong")}}}},
	}

	var out, errBuf bytes.Buffer
	app := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf, RootDir: root, Version: "test"}
	mcpMgr := mcp.NewManager(nil, "test")
	defer mcpMgr.Close()
	st := &replState{
		app:          app,
		rootDir:      root,
		reg:          reg,
		store:        store,
		uctx:         uctx,
		mcpMgr:       mcpMgr,
		sess:         sess,
		ag:           ag,
		model:        model,
		approvalMode: tools.ApprovalReadOnly,
		renderer:     ui.NewTerminalRenderer(&out, &out, true),
	}

	// 1. Plain banner reports missing required user_env.
	st.printBanner()
	if !strings.Contains(out.String(), "user_env:") || !strings.Contains(out.String(), "UPLOAD_TOKEN") {
		t.Fatalf("expected plain banner to mention missing user_env:\n%s", out.String())
	}

	// 2. Plain REPL slash commands (/env table, /mcp missing user_env, /prompt UnavailableMCP, /set, /unset, /help, /whoami, /id).
	st.uctx.Meta.Channel = "feishu"
	st.uctx.Meta.ExternalID = "ou_alice_ext"
	for _, cmd := range []string{"/help", "/agent", "/thinking", "/thinking high", "/tools", "/skills", "/mcp", "/env", "/prompt", "/user", "/whoami", "/id", "/sessions", "/usage", "/set\tEXTRA_KEY extra-val-12345678", "/unset EXTRA_KEY", "/unset NOT_SET"} {
		out.Reset()
		quit, herr := st.handleSlashCommand(context.Background(), cmd)
		if herr != nil || quit {
			t.Fatalf("plain handleSlashCommand(%q) failed: quit=%v err=%v", cmd, quit, herr)
		}
		got := out.String()
		switch cmd {
		case "/help":
			if !strings.Contains(got, "./channels") || !strings.Contains(got, "/whoami") {
				t.Fatalf("plain /help missing ./channels or /whoami:\n%s", got)
			}
		case "/whoami", "/id":
			if !strings.Contains(got, "User ID: alice") || !strings.Contains(got, "Channel: feishu") || !strings.Contains(got, "External ID: ou_alice_ext") {
				t.Fatalf("plain %s unexpected output:\n%s", cmd, got)
			}
		case "/mcp":
			if !strings.Contains(got, "missing user_env: MCP_TOK") {
				t.Fatalf("plain /mcp should report missing user_env:\n%s", got)
			}
		case "/env":
			if !strings.Contains(got, "UPLOAD_TOKEN") || strings.Contains(got, "**NOT SET**") {
				t.Fatalf("plain /env should render CLI table without raw Markdown:\n%s", got)
			}
		case "/prompt":
			if !strings.Contains(got, "MCP_TOK") || !strings.Contains(got, "missing user credentials") {
				t.Fatalf("plain /prompt should include UnavailableMCP guidance:\n%s", got)
			}
		}
	}

	// 3. TUI controller coverage.
	ctrl := &chatTUIController{st: st}
	if s := ctrl.Status(); s.Mode != "chat" || s.User != "alice" {
		t.Fatalf("unexpected TUI Status: %+v", s)
	}
	if !strings.HasSuffix(ctrl.HistoryFile(), ".history") {
		t.Fatalf("unexpected HistoryFile: %q", ctrl.HistoryFile())
	}
	initBlocks := ctrl.InitialBlocks()
	if len(initBlocks) < 4 || !strings.Contains(initBlocks[0].Body, "User Env") || !strings.Contains(initBlocks[0].Body, "UPLOAD_TOKEN") {
		t.Fatalf("unexpected InitialBlocks: %+v", initBlocks)
	}

	// Set an extra key so CompleteArg("/set", ...) returns BOTH declared and extra keys!
	res := ctrl.HandleCommand(context.Background(), "/set\tCUSTOM_KEY custom-val-12345678")
	if !res.IsSuccess || strings.Contains(res.Output, "custom-val-12345678") {
		t.Fatalf("TUI /set failed or leaked secret: %+v", res)
	}
	setCands := ctrl.CompleteArg("/set", "")
	if !strings.Contains(strings.Join(setCands, ","), "UPLOAD_TOKEN") || !strings.Contains(strings.Join(setCands, ","), "CUSTOM_KEY") {
		t.Fatalf("expected CompleteArg(/set) to include declared and existing extra keys, got %v", setCands)
	}
	unsetCands := ctrl.CompleteArg("/unset", "CUS")
	if len(unsetCands) != 1 || unsetCands[0] != "CUSTOM_KEY" {
		t.Fatalf("expected CompleteArg(/unset, CUS) = [CUSTOM_KEY], got %v", unsetCands)
	}

	// TUI /unset on missing var is neutral (not red IsError).
	if ures := ctrl.HandleCommand(context.Background(), "/unset MISSING_VAR"); ures.IsError || !strings.Contains(ures.Output, "is not set") {
		t.Fatalf("expected neutral output for missing /unset var, got %+v", ures)
	}
	if ures := ctrl.HandleCommand(context.Background(), "/unset CUSTOM_KEY"); !ures.IsSuccess {
		t.Fatalf("expected success removing CUSTOM_KEY, got %+v", ures)
	}

	// TUI /mcp, /reload (with channel count), /prompt (with UnavailableMCP), /env, /help, /skills, /tools, /agent, /thinking, /user, /whoami, /id, /sessions, /usage, /new, /exit.
	for _, cmd := range []string{"/help", "/agent", "/thinking", "/thinking low", "/tools", "/skills", "/mcp", "/env", "/reload", "/user", "/whoami", "/id", "/sessions", "/usage", "/prompt", "/new"} {
		r := ctrl.HandleCommand(context.Background(), cmd)
		if r.IsError {
			t.Fatalf("TUI HandleCommand(%q) error: %s", cmd, r.Output)
		}
		switch cmd {
		case "/help":
			if !strings.Contains(r.Output, "/whoami") {
				t.Fatalf("TUI /help missing /whoami:\n%s", r.Output)
			}
		case "/whoami", "/id":
			if !strings.Contains(r.Output, "`alice`") || !strings.Contains(r.Output, "`feishu`") || !strings.Contains(r.Output, "`ou_alice_ext`") {
				t.Fatalf("TUI %s unexpected output:\n%s", cmd, r.Output)
			}
		case "/mcp":
			if !strings.Contains(r.Output, "missing user_env: MCP_TOK") {
				t.Fatalf("TUI /mcp missing user_env status:\n%s", r.Output)
			}
		case "/reload":
			if !strings.Contains(r.Output, "channel(s)") {
				t.Fatalf("TUI /reload missing channel count:\n%s", r.Output)
			}
		case "/prompt":
			if !strings.Contains(r.Output, "missing user credentials") || !strings.Contains(r.Output, "MCP_TOK") {
				t.Fatalf("TUI /prompt missing UnavailableMCP guidance:\n%s", r.Output)
			}
		}
	}
	if r := ctrl.HandleCommand(context.Background(), "/exit"); !r.Quit {
		t.Fatalf("expected TUI /exit Quit=true")
	}
}

func TestCLIAgentsShowApproversAndLocalRequester(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("models/m1.md", "---\nprovider: openai\nmodel: gpt-4o\ndefault: true\n---\n")
	writeFile("agents/ops.md", "---\ndescription: Ops agent\napproval_users:\n  - ou_lead1\n---\n")
	writeFile("agents/broken.md", "---\ndescription: Broken approver agent\napproval_users:\n  - ${UNSET_CLI_APPROVER}\n---\n")

	var out, errBuf bytes.Buffer
	app := &App{RootDir: root, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf}
	if err := app.Run(context.Background(), []string{"agents", "show", "ops"}); err != nil {
		t.Fatalf("agents show ops failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Approvers:   [ou_lead1]") {
		t.Fatalf("expected Approvers in agents show ops:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := app.Run(context.Background(), []string{"agents", "show", "broken"}); err != nil {
		t.Fatalf("agents show broken failed: %v (%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "unresolved — fail-closed") {
		t.Fatalf("expected fail-closed Approvers indicator in agents show broken:\n%s", out.String())
	}

	// cliUserApprovalRequester: rejects local user not in approval_users; allows listed local user with one-shot prompt.
	unauthReq := &cliUserApprovalRequester{
		currentUser: "cli",
		prompt:      ui.NewTerminalApprover(strings.NewReader("y\n"), &bytes.Buffer{}),
	}
	if _, err := unauthReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
		AgentName:     "ops",
		ApprovalUsers: []string{"ou_lead1"},
		Title:         "Deploy",
		Reason:        "Prod release",
	}); err == nil || !strings.Contains(err.Error(), "not in agent approval_users") {
		t.Fatalf("expected unauthorized local user error, got %v", err)
	}

	var promptOut bytes.Buffer
	authReq := &cliUserApprovalRequester{
		currentUser: "alice",
		prompt:      ui.NewTerminalApprover(strings.NewReader("y\n"), &promptOut),
	}
	res, err := authReq.RequestUserApproval(context.Background(), tools.UserApprovalRequest{
		AgentName:     "ops",
		ApprovalUsers: []string{"alice"},
		Title:         "Deploy",
		Reason:        "Prod release",
		Details:       "deploy v2",
	})
	if err != nil || !res.Approved || res.ApproverID != "alice" {
		t.Fatalf("expected local approval by alice, got res=%+v err=%v", res, err)
	}
	if strings.Contains(promptOut.String(), "[a]lways") {
		t.Fatalf("local approval_users prompt must be one-shot (no [a]lways):\n%s", promptOut.String())
	}
}
