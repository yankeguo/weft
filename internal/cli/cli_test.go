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
	"testing"
)

func TestCLIEndToEndRootInitCheckAndRun(t *testing.T) {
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

	// 0. Running outside a weft root must fail clearly
	_, _, err := runCLI(root, "", "check")
	if err == nil || !strings.Contains(err.Error(), "not a weft root") {
		t.Fatalf("expected not-a-weft-root error, got %v", err)
	}

	// 1. weft init
	stdout, _, err := runCLI(root, "", "init")
	if err != nil {
		t.Fatalf("weft init failed: %v", err)
	}
	if !strings.Contains(stdout, "AGENTS.md") || !strings.Contains(stdout, "models/claude-sonnet.md") {
		t.Fatalf("unexpected init output: %s", stdout)
	}

	// Add a local mock model and an agent strongly bound to it
	mockModel := fmt.Sprintf(`---
provider: openai
url: %s
model: mock-gpt
api_key: ${MOCK_KEY:-test-default-key}
vision: false
tools: true
streaming: true
---
Always be concise.
`, srv.URL)
	if err := os.WriteFile(filepath.Join(root, "models", "mock.md"), []byte(mockModel), 0o644); err != nil {
		t.Fatalf("write mock model: %v", err)
	}
	mockAgent := `---
description: Mock test agent
model: mock
---
You are a mock test agent.
`
	if err := os.WriteFile(filepath.Join(root, "agents", "mock-agent.md"), []byte(mockAgent), 0o644); err != nil {
		t.Fatalf("write mock agent: %v", err)
	}

	// 2. weft check
	stdout, _, err = runCLI(root, "", "check")
	if err != nil {
		t.Fatalf("weft check failed: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "5 model(s)") {
		t.Fatalf("expected 5 models in check output:\n%s", stdout)
	}

	// 3. weft models show mock
	stdout, _, err = runCLI(root, "", "models", "show", "mock")
	if err != nil {
		t.Fatalf("weft models show failed: %v", err)
	}
	if !strings.Contains(stdout, "Always be concise.") || strings.Contains(stdout, "test-default-key") {
		t.Fatalf("expected masked key & model body in show output:\n%s", stdout)
	}

	// 4. weft run (default cli user, via bound agent) creates data/users/cli/workspace
	stdout, _, err = runCLI(root, "", "run", "--agent", "mock-agent", "--output", "json", "hi cli")
	if err != nil {
		t.Fatalf("weft run cli failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "users", "cli", "workspace")); err != nil {
		t.Fatalf("expected data/users/cli/workspace dir: %v", err)
	}

	// 5. weft run --user feishu_ou_123 --agent mock-agent --output json "hi"
	stdout, _, err = runCLI(root, "", "run", "--user", "feishu_ou_123", "--agent", "mock-agent", "--output", "json", "hi")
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
	// Resolve symlinks (macOS /var -> /private/var) for exact comparison with os.Getwd()
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	if err := os.Chdir(rootResolved); err != nil {
		t.Fatalf("chdir root: %v", err)
	}

	var out, errBuf bytes.Buffer
	initApp := &App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf}
	if err := initApp.Run(context.Background(), []string{"init"}); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	out.Reset()
	errBuf.Reset()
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
}
