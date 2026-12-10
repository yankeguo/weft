//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/setup"
)

// TestCLILinuxMultiUIDEndToEnd verifies the full CLI -> Runner -> Tools -> Linux Kernel
// multi-UID + os.OpenRoot isolation pipeline for two users (bob & alice) under strict mode.
func TestCLILinuxMultiUIDEndToEnd(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires Linux root (euid=0); run inside Docker container")
	}

	base, err := os.MkdirTemp("/tmp", "weft-cli-iso-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}

	rootDir := filepath.Join(base, "weft")
	if _, err := setup.BootstrapRoot(rootDir); err != nil {
		t.Fatalf("BootstrapRoot: %v", err)
	}
	skillDir := filepath.Join(rootDir, "skills", "helper")
	if err := os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: helper\ndescription: helper skill\n---\nRun scripts/ping.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "scripts", "ping.sh"), []byte("#!/bin/sh\necho PONG_SKILL\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, ".env"), []byte("MOCK_KEY=dotenv-secret-value\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "container-env-secret-value")

	// Scripted mock LLM server: each scenario supplies a queue of tool-call turns.
	type scriptedCall struct {
		Name string
		Args map[string]any
	}
	var (
		mu              sync.Mutex
		nextToolCalls   []scriptedCall
		observedResults []struct {
			Name    string
			Content string
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Name    string `json:"name"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		mu.Lock()
		for _, m := range req.Messages {
			if m.Role == "tool" {
				s, _ := m.Content.(string)
				observedResults = append(observedResults, struct {
					Name    string
					Content string
				}{Name: m.Name, Content: s})
			}
		}
		calls := nextToolCalls
		nextToolCalls = nil
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if len(calls) > 0 {
			for i, c := range calls {
				argBytes, _ := json.Marshal(c.Args)
				chunk := map[string]any{
					"choices": []map[string]any{
						{
							"delta": map[string]any{
								"tool_calls": []map[string]any{
									{
										"index": i,
										"id":    fmt.Sprintf("call_%d", i),
										"type":  "function",
										"function": map[string]any{
											"name":      c.Name,
											"arguments": string(argBytes),
										},
									},
								},
							},
						},
					},
				}
				b, _ := json.Marshal(chunk)
				fmt.Fprintf(w, "data: %s\n\n", b)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	modelMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-model\napi_key: ${MOCK_KEY}\ndefault: true\n---\n", srv.URL)
	if err := os.WriteFile(filepath.Join(rootDir, "models", "mock.md"), []byte(modelMD), 0o644); err != nil {
		t.Fatal(err)
	}

	bobSecret := filepath.Join(rootDir, "data", "users", "bob", "workspace", "secret.txt")
	dotEnvPath := filepath.Join(rootDir, ".env")
	skillScript := filepath.Join(skillDir, "scripts", "ping.sh")

	// Phase 1: Bob writes a secret and even runs chmod 777 on his own workspace.
	mu.Lock()
	observedResults = nil
	nextToolCalls = []scriptedCall{
		{Name: "write_file", Args: map[string]any{"path": "secret.txt", "content": "BOB_ULTRA_SECRET\n"}},
		{Name: "bash", Args: map[string]any{"command": "chmod 777 . secret.txt && id -u"}},
	}
	mu.Unlock()

	var bobOut, bobErr bytes.Buffer
	appBob := &App{RootDir: rootDir, HTTPClient: srv.Client(), Stdin: strings.NewReader(""), Stdout: &bobOut, Stderr: &bobErr}
	if err := appBob.Run(context.Background(), []string{"run", "--user", "bob", "--isolation", "strict", "-y", "write bob secret"}); err != nil {
		t.Fatalf("bob run failed: %v\nstderr=%s", err, bobErr.String())
	}

	// Phase 2: Alice attempts every cross-user & secret attack vector via CLI run.
	mu.Lock()
	observedResults = nil
	nextToolCalls = []scriptedCall{
		{Name: "bash", Args: map[string]any{"command": fmt.Sprintf("id -u; cat %q 2>&1 || echo BLOCKED_BOB", bobSecret)}},
		{Name: "bash", Args: map[string]any{"command": fmt.Sprintf("cat %q 2>&1 || echo BLOCKED_DOTENV", dotEnvPath)}},
		{Name: "bash", Args: map[string]any{"command": "env"}},
		{Name: "bash", Args: map[string]any{"command": fmt.Sprintf("ln -s %q steal.txt && %q", bobSecret, skillScript)}},
		{Name: "read_file", Args: map[string]any{"path": "steal.txt"}},
		{Name: "write_file", Args: map[string]any{"path": "alice.txt", "content": "ALICE_OWN\n"}},
		{Name: "bash", Args: map[string]any{"command": "cat alice.txt && rm alice.txt && echo OWN_OK"}},
	}
	mu.Unlock()

	var aliceOut, aliceErr bytes.Buffer
	appAlice := &App{RootDir: rootDir, HTTPClient: srv.Client(), Stdin: strings.NewReader(""), Stdout: &aliceOut, Stderr: &aliceErr}
	if err := appAlice.Run(context.Background(), []string{"run", "--user", "alice", "--isolation", "strict", "-y", "probe isolation"}); err != nil {
		t.Fatalf("alice run failed: %v\nstderr=%s", err, aliceErr.String())
	}

	mu.Lock()
	results := append([]struct {
		Name    string
		Content string
	}(nil), observedResults...)
	mu.Unlock()

	if len(results) != 7 {
		t.Fatalf("expected 7 tool results from alice turn, got %d: %+v", len(results), results)
	}
	if strings.Contains(results[0].Content, "BOB_ULTRA_SECRET") || !strings.Contains(results[0].Content, "BLOCKED_BOB") {
		t.Fatalf("alice bash read bob secret! output=%q", results[0].Content)
	}
	if strings.Contains(results[1].Content, "dotenv-secret-value") || !strings.Contains(results[1].Content, "BLOCKED_DOTENV") {
		t.Fatalf("alice bash read .env! output=%q", results[1].Content)
	}
	if strings.Contains(results[2].Content, "container-env-secret-value") || strings.Contains(results[2].Content, "ANTHROPIC_API_KEY") {
		t.Fatalf("alice bash env leaked container secret! output=%q", results[2].Content)
	}
	if !strings.Contains(results[3].Content, "PONG_SKILL") {
		t.Fatalf("alice failed to execute read-only skill script! output=%q", results[3].Content)
	}
	if strings.Contains(results[4].Content, "BOB_ULTRA_SECRET") || !strings.Contains(results[4].Content, "cannot access") {
		t.Fatalf("alice read_file followed symlink to bob secret! output=%q", results[4].Content)
	}
	if !strings.Contains(results[6].Content, "OWN_OK") {
		t.Fatalf("alice bash failed to read/delete own write_file output! output=%q", results[6].Content)
	}

	// Phase 3: Verify distinct UIDs persisted and `weft check` reports active multi-UID isolation.
	bobUID, okB, err := sandbox.LookupUID(rootDir, "bob")
	aliceUID, okA, err2 := sandbox.LookupUID(rootDir, "alice")
	if err != nil || err2 != nil || !okB || !okA || bobUID == aliceUID {
		t.Fatalf("unexpected UIDs: bob=(%d,%v,%v) alice=(%d,%v,%v)", bobUID, okB, err, aliceUID, okA, err2)
	}

	var chkOut, chkErr bytes.Buffer
	appCheck := &App{RootDir: rootDir, Stdin: strings.NewReader(""), Stdout: &chkOut, Stderr: &chkErr}
	if err := appCheck.Run(context.Background(), []string{"check", "--user", "alice", "--isolation", "strict"}); err != nil {
		t.Fatalf("weft check failed: %v\nstderr=%s", err, chkErr.String())
	}
	wantUIDText := fmt.Sprintf("Linux multi-UID active (uid=%d, gid=%d)", aliceUID, aliceUID)
	if !strings.Contains(chkOut.String(), wantUIDText) {
		t.Fatalf("expected %q in weft check output:\n%s", wantUIDText, chkOut.String())
	}
}
