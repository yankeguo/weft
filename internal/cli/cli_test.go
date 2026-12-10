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

	"github.com/yankeguo/weft/internal/setup"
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
