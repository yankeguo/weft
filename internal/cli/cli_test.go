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
