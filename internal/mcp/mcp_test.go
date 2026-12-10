package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
)

// TestHelperStdioMCPServer acts as a real stdio JSON-RPC 2.0 MCP server subprocess
// when invoked with GO_WANT_MCP_STDIO_HELPER=1 via os.Executable().
func TestHelperStdioMCPServer(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_STDIO_HELPER") != "1" {
		return
	}

	br := bufio.NewReader(os.Stdin)
	writeMsg := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}

	// Emit a noisy non-JSON banner on stdout to ensure client safely ignores it.
	_, _ = os.Stdout.WriteString("starting mock stdio mcp server...\n")

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &req) != nil {
				continue
			}
			if len(req.ID) == 0 || string(req.ID) == "null" {
				// Notification (e.g. notifications/initialized)
				continue
			}
			switch req.Method {
			case "initialize":
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-03-26",
						"serverInfo":      map[string]any{"name": "mock-stdio-mcp", "version": "1.2.3"},
						"instructions":    "Use stdio mock tools for tests.",
					},
				})
				// Exercise server-initiated ping handling right after initialize.
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"id":      "srv-ping-1",
					"method":  "ping",
				})
			case "tools/list":
				var params struct {
					Cursor string `json:"cursor"`
				}
				_ = json.Unmarshal(req.Params, &params)
				if params.Cursor == "" {
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"tools": []map[string]any{
								{
									"name":        "echo_env",
									"description": "Echo input and CUSTOM_MCP_TOKEN",
									"inputSchema": map[string]any{
										"type":       "object",
										"properties": map[string]any{"msg": map[string]any{"type": "string"}},
									},
									"annotations": map[string]any{"readOnlyHint": true},
								},
								{
									"name":        "mutate_thing",
									"description": "Mutating operation",
									"inputSchema": map[string]any{"type": "object"},
								},
							},
							"nextCursor": "page2",
						},
					})
				} else {
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"tools": []map[string]any{
								{
									"name":        "img_and_res",
									"description": "Returns image and embedded resource",
									"inputSchema": map[string]any{"type": "object"},
									"annotations": map[string]any{"readOnlyHint": true},
								},
								{
									"name":        "blocked_tool",
									"description": "Should be filtered out by disallowed_tools",
									"inputSchema": map[string]any{"type": "object"},
								},
							},
						},
					})
				}
			case "tools/call":
				var p struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.Unmarshal(req.Params, &p)
				switch p.Name {
				case "echo_env":
					msg, _ := p.Arguments["msg"].(string)
					out := fmt.Sprintf("msg=%s token=%s", msg, os.Getenv("CUSTOM_MCP_TOKEN"))
					if varName, _ := p.Arguments["var"].(string); varName != "" {
						out += " " + varName + "=" + os.Getenv(varName)
					}
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "text", "text": out},
							},
						},
					})
				case "mutate_thing":
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": "boom failed"}},
							"isError": true,
						},
					})
				case "img_and_res":
					pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{
								{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(pngBytes)},
								{"type": "resource", "resource": map[string]any{"uri": "file:///note.txt", "text": "embedded body"}},
							},
						},
					})
				default:
					writeMsg(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"error":   map[string]any{"code": -32601, "message": "unknown tool"},
					})
				}
			}
		}
		if err != nil {
			break
		}
	}
	os.Exit(0)
}

func TestStdioTransportEndToEnd(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cfg := &config.MCPServerConfig{
		Name:            "local/stdio-srv",
		Transport:       config.MCPTransportStdio,
		Enabled:         true,
		Timeout:         10 * time.Second,
		Command:         exe,
		Args:            []string{"-test.run=TestHelperStdioMCPServer"},
		Env:             map[string]string{"GO_WANT_MCP_STDIO_HELPER": "1", "CUSTOM_MCP_TOKEN": "tok-42"},
		DisallowedTools: []string{"blocked_*"},
		Approval:        config.MCPApprovalAsk,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Connect(ctx, cfg, ConnectOptions{WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Connect(stdio) failed: %v", err)
	}
	defer client.Close()

	if got := client.InitResult().ServerInfo.Name; got != "mock-stdio-mcp" {
		t.Fatalf("ServerInfo.Name = %q, want mock-stdio-mcp", got)
	}
	if got := client.InitResult().Instructions; got != "Use stdio mock tools for tests." {
		t.Fatalf("Instructions = %q", got)
	}

	// Pagination combined page 1 + page 2 and filtered out blocked_tool -> 3 tools total.
	specs := client.Tools()
	if len(specs) != 3 {
		t.Fatalf("got %d tools (%+v), want 3", len(specs), specs)
	}

	byRemote := map[string]*RemoteTool{}
	for _, s := range specs {
		byRemote[s.Name] = NewRemoteTool(client, s)
	}

	// readOnlyHint=true under approval=ask -> Mutating() == false; missing hint -> Mutating() == true.
	if byRemote["echo_env"].Mutating() {
		t.Fatalf("expected echo_env (readOnlyHint=true) to be non-mutating")
	}
	if !byRemote["mutate_thing"].Mutating() {
		t.Fatalf("expected mutate_thing (no readOnlyHint) to be mutating")
	}
	if got := byRemote["echo_env"].Name(); got != "mcp__local_stdio-srv__echo_env" {
		t.Fatalf("exposed name = %q", got)
	}

	// Call echo_env and verify env pass-through
	res, err := byRemote["echo_env"].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"msg":"hello"}`))
	if err != nil || res.IsError {
		t.Fatalf("echo_env failed: err=%v res=%+v", err, res)
	}
	if got := res.Parts[0].Text; got != "msg=hello token=tok-42" {
		t.Fatalf("echo_env output = %q", got)
	}

	// Call mutate_thing returning isError=true
	errRes, err := byRemote["mutate_thing"].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{}`))
	if err != nil || !errRes.IsError || !strings.Contains(errRes.Parts[0].Text, "boom failed") {
		t.Fatalf("mutate_thing expected IsError=true, got err=%v res=%+v", err, errRes)
	}

	// Call img_and_res with vision=true vs vision=false
	visRes, err := byRemote["img_and_res"].Execute(ctx, &tools.ExecContext{Model: &config.ModelConfig{Vision: true}}, json.RawMessage(`{}`))
	if err != nil || len(visRes.Parts) != 2 || visRes.Parts[0].Type != llm.PartImage || !strings.Contains(visRes.Parts[1].Text, "embedded body") {
		t.Fatalf("vision img_and_res unexpected: err=%v parts=%+v", err, visRes.Parts)
	}
	noVisRes, err := byRemote["img_and_res"].Execute(ctx, &tools.ExecContext{Model: &config.ModelConfig{Vision: false}}, json.RawMessage(`{}`))
	if err != nil || len(noVisRes.Parts) != 2 || noVisRes.Parts[0].Type != llm.PartText {
		t.Fatalf("non-vision img_and_res should downgrade image to text placeholder: err=%v parts=%+v", err, noVisRes.Parts)
	}
}

func TestSSETransportEndToEnd(t *testing.T) {
	var (
		mu          sync.Mutex
		sseEventsCh = make(chan string, 16)
		sawAuth     bool
		sawPingAck  atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sse-secret" {
			mu.Lock()
			sawAuth = true
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			flusher, _ := w.(http.Flusher)
			fmt.Fprint(w, "event: endpoint\ndata: /messages?sessionId=s1\n\n")
			flusher.Flush()

			for {
				select {
				case msg := <-sseEventsCh:
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		case "/messages":
			if r.URL.Query().Get("sessionId") != "s1" {
				http.Error(w, "bad session", http.StatusBadRequest)
				return
			}
			var incoming struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Check ping response from client
			if incoming.Method == "" && string(incoming.ID) == `"srv-ping"` {
				sawPingAck.Store(true)
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if len(incoming.ID) == 0 || string(incoming.ID) == "null" {
				w.WriteHeader(http.StatusAccepted)
				return
			}

			var resp any
			switch incoming.Method {
			case "initialize":
				resp = map[string]any{
					"jsonrpc": "2.0",
					"id":      incoming.ID,
					"result": map[string]any{
						"protocolVersion": "2024-11-05",
						"serverInfo":      map[string]any{"name": "mock-sse-mcp", "version": "0.9"},
					},
				}
				// Also send a server ping over SSE to verify client replies cleanly.
				pingBytes, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "srv-ping", "method": "ping"})
				sseEventsCh <- string(pingBytes)
			case "tools/list":
				resp = map[string]any{
					"jsonrpc": "2.0",
					"id":      incoming.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "sum",
								"description": "Add two numbers",
								"inputSchema": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"a": map[string]any{"type": "number"},
										"b": map[string]any{"type": "number"},
									},
								},
							},
						},
					},
				}
			case "tools/call":
				var p struct {
					Name      string             `json:"name"`
					Arguments map[string]float64 `json:"arguments"`
				}
				_ = json.Unmarshal(incoming.Params, &p)
				resp = map[string]any{
					"jsonrpc": "2.0",
					"id":      incoming.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": fmt.Sprintf("%.0f", p.Arguments["a"]+p.Arguments["b"])},
						},
					},
				}
			}
			b, _ := json.Marshal(resp)
			sseEventsCh <- string(b)
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.MCPServerConfig{
		Name:      "legacy-sse",
		Transport: config.MCPTransportSSE,
		Enabled:   true,
		Timeout:   5 * time.Second,
		URL:       srv.URL + "/sse",
		Headers:   map[string]string{"Authorization": "Bearer sse-secret"},
		Approval:  config.MCPApprovalNever,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Connect(ctx, cfg, ConnectOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("Connect(sse) failed: %v", err)
	}
	defer client.Close()

	if !sawAuth {
		t.Fatalf("expected custom Authorization header on SSE requests")
	}
	if len(client.Tools()) != 1 || client.Tools()[0].Name != "sum" {
		t.Fatalf("unexpected SSE tools: %+v", client.Tools())
	}

	rt := NewRemoteTool(client, client.Tools()[0])
	if rt.Mutating() {
		t.Fatalf("approval=never should make RemoteTool.Mutating() == false")
	}
	res, err := rt.Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"a":19,"b":23}`))
	if err != nil || res.IsError || res.Parts[0].Text != "42" {
		t.Fatalf("SSE sum failed: err=%v res=%+v", err, res)
	}

	deadline := time.Now().Add(1 * time.Second)
	for !sawPingAck.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !sawPingAck.Load() {
		t.Fatalf("expected SSE client to respond to server-initiated ping")
	}
}

func TestResolveSSEEndpointFormats(t *testing.T) {
	base, _ := url.Parse("https://mcp.example.com/v1/sse")
	cases := []struct {
		raw  string
		want string
	}{
		{"/v1/messages?id=1", "https://mcp.example.com/v1/messages?id=1"},
		{`"/v1/messages?id=2"`, "https://mcp.example.com/v1/messages?id=2"},
		{`{"uri":"/v1/messages?id=3"}`, "https://mcp.example.com/v1/messages?id=3"},
		{"https://other.example.com/post", "https://other.example.com/post"},
	}
	for _, tc := range cases {
		got, err := resolveSSEEndpoint(base, tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("resolveSSEEndpoint(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestStreamableHTTPTransportJSONAndSSE(t *testing.T) {
	for _, responseMode := range []string{"json", "sse"} {
		t.Run("mode_"+responseMode, func(t *testing.T) {
			var (
				sawSessionOnList atomic.Bool
				sawProtoOnCall   atomic.Bool
				sawDelete        atomic.Bool
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Key") != "stream-key" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodDelete {
					if r.Header.Get("Mcp-Session-Id") == "sess-xyz" {
						sawDelete.Store(true)
					}
					w.WriteHeader(http.StatusNoContent)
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

				var payload any
				switch req.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "sess-xyz")
					payload = map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"protocolVersion": "2025-03-26",
							"serverInfo":      map[string]any{"name": "mock-http-mcp", "version": "2.0"},
						},
					}
				case "tools/list":
					if r.Header.Get("Mcp-Session-Id") == "sess-xyz" {
						sawSessionOnList.Store(true)
					}
					payload = map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"tools": []map[string]any{
								{
									"name":        "greet",
									"description": "Greet a user",
									"inputSchema": map[string]any{
										"type":       "object",
										"properties": map[string]any{"who": map[string]any{"type": "string"}},
									},
									"annotations": map[string]any{"readOnlyHint": true},
								},
							},
						},
					}
				case "tools/call":
					if r.Header.Get("MCP-Protocol-Version") == "2025-03-26" {
						sawProtoOnCall.Store(true)
					}
					var p struct {
						Arguments map[string]string `json:"arguments"`
					}
					_ = json.Unmarshal(req.Params, &p)
					payload = map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": "hi " + p.Arguments["who"]}},
						},
					}
				}

				if responseMode == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					// Emit an unrelated notification first, then the matching response.
					fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
					b, _ := json.Marshal(payload)
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(b))
					return
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(payload)
			}))
			defer srv.Close()

			cfg := &config.MCPServerConfig{
				Name:      "remote-http",
				Transport: config.MCPTransportStreamableHTTP,
				Enabled:   true,
				Timeout:   5 * time.Second,
				URL:       srv.URL + "/mcp",
				Headers:   map[string]string{"X-Test-Key": "stream-key"},
				Approval:  config.MCPApprovalAlways,
			}

			mgr := NewManager(srv.Client(), "test")
			ctx := context.Background()

			// PrepareTools twice -> should reuse cached connection cleanly.
			tools1, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{cfg}, nil, "alice", "sess-1", t.TempDir())
			if err != nil {
				t.Fatalf("PrepareTools failed: %v", err)
			}
			if len(tools1) != 1 {
				t.Fatalf("got %d tools, want 1", len(tools1))
			}
			if !tools1[0].Mutating() {
				t.Fatalf("approval=always must force Mutating() == true even when readOnlyHint=true")
			}

			res, err := tools1[0].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"who":"weft"}`))
			if err != nil || res.IsError || res.Parts[0].Text != "hi weft" {
				t.Fatalf("streamable-http greet failed: err=%v res=%+v", err, res)
			}

			if !sawSessionOnList.Load() {
				t.Fatalf("expected Mcp-Session-Id header on tools/list")
			}
			if !sawProtoOnCall.Load() {
				t.Fatalf("expected MCP-Protocol-Version header on tools/call")
			}

			if err := mgr.Close(); err != nil {
				t.Fatalf("Manager.Close failed: %v", err)
			}
			if !sawDelete.Load() {
				t.Fatalf("expected DELETE session cleanup on Close()")
			}
		})
	}
}

func TestExposedToolNameSanitizationAndLength(t *testing.T) {
	if got := ExposedToolName("corp/jira.v2", "issue:create/item"); got != "mcp__corp_jira_v2__issue_create_item" {
		t.Fatalf("unexpected sanitized name: %q", got)
	}
	longA := ExposedToolName("very-long-organization-server-name", "extremely_long_remote_tool_name_version_one_extra")
	longB := ExposedToolName("very-long-organization-server-name", "extremely_long_remote_tool_name_version_two_extra")
	if len(longA) != maxExposedToolNameLen || len(longB) != maxExposedToolNameLen {
		t.Fatalf("expected truncated length %d, got %d and %d", maxExposedToolNameLen, len(longA), len(longB))
	}
	if longA == longB {
		t.Fatalf("expected distinct hashed suffixes for colliding long names: %q", longA)
	}
}

func TestManagerScopeUserVsSession(t *testing.T) {
	var (
		userInits   atomic.Int32
		userDeletes atomic.Int32
		sessInits   atomic.Int32
		sessDeletes atomic.Int32
		sessCounter atomic.Int32
		deletedSids sync.Map
	)

	makeServer := func(inits, deletes *atomic.Int32, prefix string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				deletedSids.Store(r.Header.Get("Mcp-Session-Id"), true)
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
			switch req.Method {
			case "initialize":
				n := inits.Add(1)
				w.Header().Set("Mcp-Session-Id", fmt.Sprintf("%s-%d", prefix, n))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-03-26",
						"serverInfo":      map[string]any{"name": prefix, "version": "1.0"},
					},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{"name": "ping", "inputSchema": map[string]any{"type": "object"}}},
					},
				})
			default:
				_ = sessCounter.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}},
				})
			}
		}))
	}

	userSrv := makeServer(&userInits, &userDeletes, "user-mcp")
	defer userSrv.Close()
	sessSrv := makeServer(&sessInits, &sessDeletes, "sess-mcp")
	defer sessSrv.Close()

	userCfg := &config.MCPServerConfig{
		Name:      "stateless",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		Scope:     config.MCPScopeUser,
		URL:       userSrv.URL,
	}
	sessCfg := &config.MCPServerConfig{
		Name:      "stateful",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		Scope:     config.MCPScopeSession,
		URL:       sessSrv.URL,
	}

	mgr := NewManager(userSrv.Client(), "test")
	defer mgr.Close()

	ctx := context.Background()
	wd := t.TempDir()

	// Session A: initializes both user-scoped and session-scoped servers once.
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{userCfg, sessCfg}, nil, "alice", "sess-A", wd); err != nil {
		t.Fatalf("PrepareTools sess-A failed: %v", err)
	}
	// Repeat in Session A: both cached, zero extra initializes.
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{userCfg, sessCfg}, nil, "alice", "sess-A", wd); err != nil {
		t.Fatalf("PrepareTools sess-A repeat failed: %v", err)
	}
	if userInits.Load() != 1 || sessInits.Load() != 1 {
		t.Fatalf("expected 1 init each in sess-A, got user=%d sess=%d", userInits.Load(), sessInits.Load())
	}

	// Session B (same user): user-scoped reuses connection, session-scoped opens a new one!
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{userCfg, sessCfg}, nil, "alice", "sess-B", wd); err != nil {
		t.Fatalf("PrepareTools sess-B failed: %v", err)
	}
	if userInits.Load() != 1 || sessInits.Load() != 2 {
		t.Fatalf("expected user=1, sess=2 across sess-A & sess-B, got user=%d sess=%d", userInits.Load(), sessInits.Load())
	}

	// CloseSession(alice, sess-A): must close ONLY sess-A's session-scoped client, leaving user-scoped & sess-B intact.
	if err := mgr.CloseSession("alice", "sess-A"); err != nil {
		t.Fatalf("CloseSession failed: %v", err)
	}
	if userDeletes.Load() != 0 || sessDeletes.Load() != 1 {
		t.Fatalf("expected userDeletes=0, sessDeletes=1 after CloseSession(sess-A), got user=%d sess=%d", userDeletes.Load(), sessDeletes.Load())
	}
	if _, ok := deletedSids.Load("sess-mcp-1"); !ok {
		t.Fatalf("expected sess-mcp-1 to be deleted on CloseSession(sess-A)")
	}

	// Session B still cached (no new init); returning to Session A re-initializes session-scoped server.
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{userCfg, sessCfg}, nil, "alice", "sess-B", wd); err != nil {
		t.Fatalf("PrepareTools sess-B after CloseSession(sess-A) failed: %v", err)
	}
	if sessInits.Load() != 2 {
		t.Fatalf("expected sess-B to remain cached (sessInits=2), got %d", sessInits.Load())
	}
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{userCfg, sessCfg}, nil, "alice", "sess-A", wd); err != nil {
		t.Fatalf("PrepareTools sess-A reconnect failed: %v", err)
	}
	if userInits.Load() != 1 || sessInits.Load() != 3 {
		t.Fatalf("expected user=1, sess=3 after reconnecting sess-A, got user=%d sess=%d", userInits.Load(), sessInits.Load())
	}

	// Close() tears down everything remaining (user-mcp-1 + sess-mcp-2 + sess-mcp-3).
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close failed: %v", err)
	}
	if userDeletes.Load() != 1 || sessDeletes.Load() != 3 {
		t.Fatalf("expected all clients closed on mgr.Close, got userDeletes=%d sessDeletes=%d", userDeletes.Load(), sessDeletes.Load())
	}
}

func TestMCPSessionExpiryReconnectAndToolSafety(t *testing.T) {
	var inits atomic.Int32
	var failNextCall atomic.Bool
	var capturedBigID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		_ = dec.Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			n := inits.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", n))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "expiring", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "echo_big",
						"description": "Echo big output",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			if failNextCall.Swap(false) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`session expired`))
				return
			}
			if args, ok := req.Params["arguments"].(map[string]any); ok {
				if idNum, ok := args["big_id"].(json.Number); ok {
					capturedBigID = idNum.String()
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": strings.Repeat("你", 30000)},
						{"type": "image", "mimeType": "image/svg+xml", "data": "PHN2Zz48L3N2Zz4="},
					},
				},
			})
		}
	}))
	defer srv.Close()

	cfg := &config.MCPServerConfig{
		Name:      "exp",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		URL:       srv.URL,
	}
	mgr := NewManager(srv.Client(), "test")
	defer mgr.Close()

	ctx := context.Background()
	wd := t.TempDir()
	mcpTools, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{cfg}, nil, "u1", "s1", wd)
	if err != nil || len(mcpTools) != 1 {
		t.Fatalf("PrepareTools failed: err=%v len=%d", err, len(mcpTools))
	}

	// Non-object JSON arguments rejected.
	visionCtx := &tools.ExecContext{Model: &config.ModelConfig{Vision: true}}
	if res, err := mcpTools[0].Execute(ctx, visionCtx, json.RawMessage(`[1,2,3]`)); err != nil || !res.IsError {
		t.Fatalf("expected non-object args error, got err=%v res=%+v", err, res)
	}

	// 64-bit integer preserved, oversized UTF-8 truncated cleanly, unsupported image downgraded to notice.
	res, err := mcpTools[0].Execute(ctx, visionCtx, json.RawMessage(`{"big_id":9007199254740993}`))
	if err != nil || res.IsError {
		t.Fatalf("Execute failed: err=%v res=%+v", err, res)
	}
	if capturedBigID != "9007199254740993" {
		t.Fatalf("64-bit int precision lost: got %q", capturedBigID)
	}
	if len(res.Parts) != 2 || !strings.Contains(res.Parts[0].Text, "truncated") || !strings.Contains(res.Parts[1].Text, "unsupported image format") {
		t.Fatalf("unexpected truncated/downgraded parts: %+v", res.Parts)
	}

	// Simulate HTTP 404 session expiry: tool call reports error & invalidates cache so next PrepareTools reconnects.
	failNextCall.Store(true)
	resExp, err := mcpTools[0].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{}`))
	if err != nil || !resExp.IsError {
		t.Fatalf("expected error result on 404 expiry, got err=%v res=%+v", err, resExp)
	}
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{cfg}, nil, "u1", "s1", wd); err != nil {
		t.Fatalf("PrepareTools reconnect failed: %v", err)
	}
	if inits.Load() != 2 {
		t.Fatalf("expected reconnect after 404 expiry (inits=2), got %d", inits.Load())
	}
}

func TestManagerPerUserEnvHTTPHeaderAndStdioIsolation(t *testing.T) {
	// 1. Remote streamable-http MCP using bare $MY_MCP_TOKEN in Authorization header.
	var (
		authMu      sync.Mutex
		seenAuths   []string
		initCounter atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		authMu.Lock()
		seenAuths = append(seenAuths, auth)
		authMu.Unlock()

		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			initCounter.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": DefaultProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "per-user-http", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "whoami", "description": "return bearer", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": auth}},
				},
			})
		}
	}))
	defer srv.Close()

	httpCfg := &config.MCPServerConfig{
		Name:       "remote",
		Transport:  config.MCPTransportStreamableHTTP,
		Enabled:    true,
		Timeout:    5 * time.Second,
		URL:        srv.URL,
		RawURL:     srv.URL,
		RawHeaders: map[string]string{"Authorization": "Bearer $MY_MCP_TOKEN"},
		UserEnv: []config.UserEnvSpec{
			{Name: "MY_MCP_TOKEN", Hint: "Get token at https://mcp.example.com", Required: true, Secret: true},
		},
	}

	// 2. Stdio MCP declaring CUSTOM_MCP_TOKEN (must receive it, and must NOT receive UNRELATED_SKILL_TOKEN).
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stdioCfg := &config.MCPServerConfig{
		Name:       "local",
		Transport:  config.MCPTransportStdio,
		Enabled:    true,
		Timeout:    10 * time.Second,
		Command:    exe,
		RawCommand: exe,
		Args:       []string{"-test.run=TestHelperStdioMCPServer"},
		RawArgs:    []string{"-test.run=TestHelperStdioMCPServer"},
		RawEnv:     map[string]string{"GO_WANT_MCP_STDIO_HELPER": "1"},
		UserEnv: []config.UserEnvSpec{
			{Name: "CUSTOM_MCP_TOKEN", Hint: "Stdio user token", Required: true, Secret: true},
		},
	}

	mgr := NewManager(srv.Client(), "test")
	defer mgr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wd := t.TempDir()

	// Missing required user_env -> deferred cleanly in UnavailableMCP without HTTP/stdio connect!
	prep0, err := mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{httpCfg, stdioCfg}, nil, "alice", "s1", wd, nil, nil)
	if err != nil {
		t.Fatalf("PrepareToolsWithEnv with missing user_env should not fail: %v", err)
	}
	if len(prep0.Tools) != 0 || len(prep0.UnavailableMCP) != 2 {
		t.Fatalf("expected 0 tools and 2 unavailable MCPs, got tools=%d unavailable=%+v", len(prep0.Tools), prep0.UnavailableMCP)
	}
	if initCounter.Load() != 0 {
		t.Fatalf("expected 0 HTTP init calls while token unset, got %d", initCounter.Load())
	}

	// Alice sets her own tokens + an unrelated skill token.
	aliceEnv := map[string]string{
		"MY_MCP_TOKEN":          "tok_alice_v1",
		"CUSTOM_MCP_TOKEN":      "stdio_alice",
		"UNRELATED_SKILL_TOKEN": "skill_secret_must_not_leak",
	}
	aliceIso := (&sandbox.UserIsolation{Mode: sandbox.ModeOff, User: "alice", WorkDir: wd}).WithUserEnv(aliceEnv)
	prep1, err := mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{httpCfg, stdioCfg}, aliceIso, "alice", "s1", wd, aliceEnv, nil)
	if err != nil {
		t.Fatalf("PrepareToolsWithEnv alice v1: %v", err)
	}
	if len(prep1.UnavailableMCP) != 0 {
		t.Fatalf("expected 0 unavailable MCPs for alice, got %+v", prep1.UnavailableMCP)
	}

	byName := map[string]tools.Tool{}
	for _, tl := range prep1.Tools {
		byName[tl.Name()] = tl
	}
	resHTTP, err := byName["mcp__remote__whoami"].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{}`))
	if err != nil || resHTTP.IsError || resHTTP.Parts[0].Text != "Bearer tok_alice_v1" {
		t.Fatalf("unexpected HTTP MCP whoami: err=%v res=%+v", err, resHTTP)
	}
	resStdio, err := byName["mcp__local__echo_env"].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"msg":"hi","var":"UNRELATED_SKILL_TOKEN"}`))
	if err != nil || resStdio.IsError {
		t.Fatalf("stdio echo_env failed: err=%v res=%+v", err, resStdio)
	}
	if !strings.Contains(resStdio.Parts[0].Text, "token=stdio_alice") {
		t.Fatalf("expected stdio MCP to receive declared CUSTOM_MCP_TOKEN, got %q", resStdio.Parts[0].Text)
	}
	if strings.Contains(resStdio.Parts[0].Text, "skill_secret_must_not_leak") {
		t.Fatalf("stdio MCP must NOT receive unrelated skill token from UserIsolation.UserEnv, got %q", resStdio.Parts[0].Text)
	}

	// Alice rotates MY_MCP_TOKEN -> fingerprint changes -> cached connection replaced cleanly.
	aliceEnv2 := map[string]string{
		"MY_MCP_TOKEN":     "tok_alice_v2",
		"CUSTOM_MCP_TOKEN": "stdio_alice",
	}
	prep2, err := mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{httpCfg}, aliceIso, "alice", "s1", wd, aliceEnv2, nil)
	if err != nil {
		t.Fatalf("PrepareToolsWithEnv alice v2: %v", err)
	}
	resHTTP2, err := prep2.Tools[0].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{}`))
	if err != nil || resHTTP2.Parts[0].Text != "Bearer tok_alice_v2" {
		t.Fatalf("expected rotated token Bearer tok_alice_v2, got err=%v res=%+v", err, resHTTP2)
	}
	if initCounter.Load() != 2 {
		t.Fatalf("expected 2 HTTP inits after token rotation, got %d", initCounter.Load())
	}

	// Verify Snapshot and CloseUser work cleanly.
	snap := mgr.Snapshot("alice", "s1")
	if !snap["remote"].Connected || snap["remote"].ToolCount != 1 {
		t.Fatalf("unexpected Snapshot for alice: %+v", snap)
	}
	if err := mgr.CloseUser("alice"); err != nil {
		t.Fatalf("CloseUser: %v", err)
	}
	if snapAfter := mgr.Snapshot("alice", "s1"); len(snapAfter) != 0 {
		t.Fatalf("expected empty Snapshot after CloseUser, got %+v", snapAfter)
	}
}

func TestStdioMCPDoesNotInheritBashEnvPass(t *testing.T) {
	t.Setenv("WEFT_BASH_ENV_PASS", "BASH_ONLY_SECRET")
	t.Setenv("BASH_ONLY_SECRET", "top_secret_bash_only")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.MCPServerConfig{
		Name:      "local-isolated",
		Transport: config.MCPTransportStdio,
		Enabled:   true,
		Timeout:   10 * time.Second,
		Command:   exe,
		Args:      []string{"-test.run=TestHelperStdioMCPServer"},
		Env:       map[string]string{"GO_WANT_MCP_STDIO_HELPER": "1", "CUSTOM_MCP_TOKEN": "ok-mcp"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	iso := (&sandbox.UserIsolation{
		Mode:    sandbox.ModeOff,
		User:    "alice",
		RootDir: t.TempDir(),
		WorkDir: t.TempDir(),
	}).WithUserEnv(map[string]string{
		"SKILL_ONLY_SECRET": "must_not_leak_to_mcp",
	})

	client, err := Connect(ctx, cfg, ConnectOptions{Isolation: iso, WorkDir: iso.WorkDir})
	if err != nil {
		t.Fatalf("Connect stdio: %v", err)
	}
	defer client.Close()

	var echoSpec ToolSpec
	for _, s := range client.Tools() {
		if s.Name == "echo_env" {
			echoSpec = s
		}
	}
	rt := NewRemoteTool(client, echoSpec)

	res1, err := rt.Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"msg":"check","var":"BASH_ONLY_SECRET"}`))
	if err != nil || res1.IsError {
		t.Fatalf("echo_env BASH_ONLY_SECRET failed: err=%v res=%+v", err, res1)
	}
	if strings.Contains(res1.Parts[0].Text, "top_secret_bash_only") {
		t.Fatalf("SECURITY BREACH: stdio MCP inherited WEFT_BASH_ENV_PASS secret: %q", res1.Parts[0].Text)
	}

	res2, err := rt.Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{"msg":"check","var":"SKILL_ONLY_SECRET"}`))
	if err != nil || res2.IsError {
		t.Fatalf("echo_env SKILL_ONLY_SECRET failed: err=%v res=%+v", err, res2)
	}
	if strings.Contains(res2.Parts[0].Text, "must_not_leak_to_mcp") {
		t.Fatalf("SECURITY BREACH: stdio MCP inherited unscoped UserEnv secret: %q", res2.Parts[0].Text)
	}
}

func TestManagerInFlightCloseUserAndFingerprintMismatch(t *testing.T) {
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var initCount atomic.Int32
	var deletedCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletedCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", n))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": DefaultProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "inflight-test", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "whoami", "inputSchema": map[string]any{"type": "object"}}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": r.Header.Get("Authorization")}},
				},
			})
		}
	}))
	defer srv.Close()

	cfg := &config.MCPServerConfig{
		Name:       "remote",
		Transport:  config.MCPTransportStreamableHTTP,
		Enabled:    true,
		Timeout:    5 * time.Second,
		URL:        srv.URL,
		RawURL:     srv.URL,
		RawHeaders: map[string]string{"Authorization": "Bearer $TOK"},
		UserEnv:    []config.UserEnvSpec{{Name: "TOK", Required: true, Secret: true}},
	}

	mgr := NewManager(srv.Client(), "test")
	defer mgr.Close()
	ctx := context.Background()
	wd := t.TempDir()

	// 1. In-flight connect invalidated by CloseUser must NOT populate cache and must close stale session.
	res1Ch := make(chan *PrepareResult, 1)
	go func() {
		res, _ := mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{cfg}, nil, "alice", "s1", wd, map[string]string{"TOK": "v1"}, nil)
		res1Ch <- res
	}()

	<-firstEntered
	if err := mgr.CloseUser("alice"); err != nil {
		t.Fatalf("CloseUser: %v", err)
	}
	close(releaseFirst)

	res1 := <-res1Ch
	if res1 == nil || len(res1.Tools) != 0 || res1.Failed["remote"] == nil {
		t.Fatalf("expected invalidated in-flight connect to fail cleanly, got %+v", res1)
	}
	if snap := mgr.Snapshot("alice", "s1"); len(snap) != 0 {
		t.Fatalf("revoked in-flight client resurrected into cache: %+v", snap)
	}
	if deletedCount.Load() != 1 {
		t.Fatalf("expected stale in-flight HTTP session to be closed (DELETE=1), got %d", deletedCount.Load())
	}

	// 2. Concurrent coalescing with mismatched envFingerprint must NEVER hand v1 client to v2 caller.
	initCount.Store(0)
	firstEntered = make(chan struct{})
	releaseFirst = make(chan struct{})

	var wg sync.WaitGroup
	var p1, p2 *PrepareResult
	wg.Add(2)
	go func() {
		defer wg.Done()
		p1, _ = mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{cfg}, nil, "bob", "s1", wd, map[string]string{"TOK": "bob_v1"}, nil)
	}()
	<-firstEntered
	go func() {
		defer wg.Done()
		p2, _ = mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{cfg}, nil, "bob", "s1", wd, map[string]string{"TOK": "bob_v2"}, nil)
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()

	if p1 == nil || p2 == nil || len(p2.Tools) != 1 {
		t.Fatalf("expected p2 to connect with v2, got p1=%+v p2=%+v", p1, p2)
	}
	callRes, err := p2.Tools[0].Execute(ctx, &tools.ExecContext{}, json.RawMessage(`{}`))
	if err != nil || callRes.IsError || callRes.Parts[0].Text != "Bearer bob_v2" {
		t.Fatalf("v2 caller got stale token! err=%v res=%+v", err, callRes)
	}
}

func TestPrepareToolsWithEnvPerServerFailureIsolationAndConnectOne(t *testing.T) {
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": DefaultProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "good", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "ok_tool", "description": "Works", "inputSchema": map[string]any{"type": "object"}}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": r.Header.Get("Authorization")}}},
			})
		}
	}))
	defer goodSrv.Close()

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer badSrv.Close()

	goodCfg := &config.MCPServerConfig{
		Name:      "good",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		URL:       goodSrv.URL,
		RawURL:    goodSrv.URL,
	}
	badCfg := &config.MCPServerConfig{
		Name:      "bad",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		URL:       badSrv.URL,
		RawURL:    badSrv.URL,
	}

	mgr := NewManager(goodSrv.Client(), "test")
	defer mgr.Close()
	ctx := context.Background()
	wd := t.TempDir()

	// PrepareToolsWithEnv isolates badCfg into Failed while returning goodCfg's tools.
	res, err := mgr.PrepareToolsWithEnv(ctx, []*config.MCPServerConfig{goodCfg, badCfg}, nil, "alice", "s1", wd, nil, nil)
	if err != nil {
		t.Fatalf("PrepareToolsWithEnv should isolate per-server failures, got fatal err: %v", err)
	}
	if len(res.Tools) != 1 || res.Tools[0].Name() != "mcp__good__ok_tool" {
		t.Fatalf("expected healthy server tools, got %+v", res.Tools)
	}
	if res.Failed["bad"] == nil {
		t.Fatalf("expected bad server recorded in res.Failed, got %+v", res.Failed)
	}

	// PrepareTools keeps backward-compatible error return when any server fails.
	if _, _, err := mgr.PrepareTools(ctx, []*config.MCPServerConfig{goodCfg, badCfg}, nil, "alice", "s1", wd); err == nil {
		t.Fatal("expected legacy PrepareTools to return error when a server fails")
	}

	// ConnectOne + direct Connect with UserEnv.
	authCfg := &config.MCPServerConfig{
		Name:       "auth-srv",
		Transport:  config.MCPTransportStreamableHTTP,
		Enabled:    true,
		URL:        goodSrv.URL,
		RawURL:     goodSrv.URL,
		RawHeaders: map[string]string{"Authorization": "Bearer $MY_TOK"},
		UserEnv:    []config.UserEnvSpec{{Name: "MY_TOK", Hint: "get key", Required: true, Secret: true}},
	}
	if _, err := ConnectOne(ctx, authCfg, ConnectOptions{HTTPClient: goodSrv.Client()}); err == nil || !strings.Contains(err.Error(), "MY_TOK") {
		t.Fatalf("expected missing user_env error from ConnectOne, got %v", err)
	}
	c1, err := ConnectOne(ctx, authCfg, ConnectOptions{HTTPClient: goodSrv.Client(), UserEnv: map[string]string{"MY_TOK": "tok-one"}})
	if err != nil {
		t.Fatalf("ConnectOne with UserEnv failed: %v", err)
	}
	defer c1.Close()
	callRes, err := c1.CallTool(ctx, "ok_tool", nil)
	if err != nil || len(callRes.Content) == 0 || callRes.Content[0].Text != "Bearer tok-one" {
		t.Fatalf("unexpected ConnectOne CallTool result: err=%v res=%+v", err, callRes)
	}

	// Direct Connect also honors ConnectOptions.UserEnv when cfg.UserEnv is declared.
	c2, err := Connect(ctx, authCfg, ConnectOptions{HTTPClient: goodSrv.Client(), UserEnv: map[string]string{"MY_TOK": "tok-direct"}})
	if err != nil {
		t.Fatalf("direct Connect with UserEnv failed: %v", err)
	}
	defer c2.Close()
	callRes2, err := c2.CallTool(ctx, "ok_tool", nil)
	if err != nil || callRes2.Content[0].Text != "Bearer tok-direct" {
		t.Fatalf("unexpected direct Connect CallTool result: err=%v res=%+v", err, callRes2)
	}
}

func TestHTTPAndSSESecurityRedactionHeadersAndRedirects(t *testing.T) {
	ctx := context.Background()

	// 1. Invalid URL with secret must NOT leak raw URL in error.
	for _, tr := range []string{config.MCPTransportStreamableHTTP, config.MCPTransportSSE} {
		cfg := &config.MCPServerConfig{
			Name:      "bad-url",
			Transport: tr,
			URL:       "https://mcp.example.com/\nSECRET_URL_TOKEN_123",
		}
		_, err := Connect(ctx, cfg, ConnectOptions{})
		if err == nil {
			t.Fatalf("%s: expected error for invalid URL", tr)
		}
		if strings.Contains(err.Error(), "SECRET_URL_TOKEN_123") {
			t.Fatalf("%s: invalid URL error leaked secret: %v", tr, err)
		}
	}

	// 2. Unreachable URL (*url.Error) must NOT leak query string or userinfo secrets.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedAddr := closedSrv.Listener.Addr().String()
	closedSrv.Close()
	for _, tr := range []string{config.MCPTransportStreamableHTTP, config.MCPTransportSSE} {
		cfg := &config.MCPServerConfig{
			Name:      "dead-srv",
			Transport: tr,
			Timeout:   2 * time.Second,
			URL:       fmt.Sprintf("http://user:SECRET_PASS_777@%s/mcp?token=SECRET_QUERY_888", closedAddr),
		}
		_, err := Connect(ctx, cfg, ConnectOptions{})
		if err == nil {
			t.Fatalf("%s: expected dial error", tr)
		}
		if strings.Contains(err.Error(), "SECRET_PASS_777") || strings.Contains(err.Error(), "SECRET_QUERY_888") {
			t.Fatalf("%s: *url.Error leaked secret: %v", tr, err)
		}
	}

	// 3. Header CRLF / NUL values rejected without echoing secret header values.
	for _, tr := range []string{config.MCPTransportStreamableHTTP, config.MCPTransportSSE} {
		cfg := &config.MCPServerConfig{
			Name:      "bad-hdr",
			Transport: tr,
			URL:       "https://mcp.example.com/mcp",
			Headers:   map[string]string{"Authorization": "Bearer tok\r\nX-Evil: SECRET_HDR_999"},
		}
		_, err := Connect(ctx, cfg, ConnectOptions{})
		if err == nil {
			t.Fatalf("%s: expected header validation error", tr)
		}
		if strings.Contains(err.Error(), "SECRET_HDR_999") {
			t.Fatalf("%s: header validation error leaked secret: %v", tr, err)
		}
	}

	// 4. Cross-origin redirect strips Authorization and custom secret headers on both Streamable HTTP and SSE.
	var (
		mu              sync.Mutex
		leakedAuth      string
		leakedCustomKey string
	)
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leakedAuth = r.Header.Get("Authorization")
		leakedCustomKey = r.Header.Get("X-API-Key")
		mu.Unlock()
		http.Error(w, "stopped at target", http.StatusForbidden)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	for _, tr := range []string{config.MCPTransportStreamableHTTP, config.MCPTransportSSE} {
		mu.Lock()
		leakedAuth = ""
		leakedCustomKey = ""
		mu.Unlock()

		cfg := &config.MCPServerConfig{
			Name:      "redir",
			Transport: tr,
			Timeout:   5 * time.Second,
			URL:       redirectSrv.URL + "/mcp",
			Headers: map[string]string{
				"Authorization": "Bearer super-secret-auth",
				"X-API-Key":     "super-secret-custom-key",
			},
		}
		_, _ = Connect(ctx, cfg, ConnectOptions{HTTPClient: redirectSrv.Client()})
		mu.Lock()
		gotAuth, gotKey := leakedAuth, leakedCustomKey
		mu.Unlock()
		if gotAuth != "" || gotKey != "" {
			t.Fatalf("%s cross-origin redirect leaked headers: Authorization=%q X-API-Key=%q", tr, gotAuth, gotKey)
		}
	}
}

func TestRemoteToolMetadataAndDisambiguation(t *testing.T) {
	c := &Client{
		cfg: &config.MCPServerConfig{Name: "srv/a"},
	}
	rt := NewRemoteTool(c, ToolSpec{
		Name:        "do_work",
		Description: "Do useful work",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}}}`),
	})
	if !strings.Contains(rt.Description(), "[mcp:srv/a] Do useful work") {
		t.Fatalf("unexpected Description: %q", rt.Description())
	}
	if !strings.Contains(string(rt.Parameters()), `"properties"`) {
		t.Fatalf("unexpected Parameters: %s", rt.Parameters())
	}
	sum, detail := rt.Summarize(json.RawMessage(`{"x":"hello"}`))
	if !strings.Contains(sum, "mcp:srv/a/do_work") || !strings.Contains(detail, `"x": "hello"`) {
		t.Fatalf("unexpected Summarize: sum=%q detail=%q", sum, detail)
	}
	d1 := disambiguatedExposedToolName("srv/a", "foo")
	d2 := disambiguatedExposedToolName("srv_a", "foo")
	if d1 == d2 || len(d1) > maxExposedToolNameLen || len(d2) > maxExposedToolNameLen {
		t.Fatalf("expected distinct disambiguated names <= %d: %q vs %q", maxExposedToolNameLen, d1, d2)
	}
	if msg := (&rpcError{Code: -32601, Message: "not found", Data: json.RawMessage(`{"x":1}`)}).Error(); !strings.Contains(msg, "-32601") || !strings.Contains(msg, `{"x":1}`) {
		t.Fatalf("unexpected rpcError.Error(): %q", msg)
	}
}
