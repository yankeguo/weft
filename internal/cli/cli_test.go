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

func TestCLIEndToEndInitCheckModelsAndRun(t *testing.T) {
	// Mock OpenAI Chat Completions server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello from mock!\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ws := t.TempDir()
	home := t.TempDir()

	runCLI := func(stdin string, args ...string) (string, string, error) {
		var out, errBuf bytes.Buffer
		app := &App{
			Stdin:      strings.NewReader(stdin),
			Stdout:     &out,
			Stderr:     &errBuf,
			HTTPClient: srv.Client(),
			HomeDir:    home,
			Version:    "test",
		}
		err := app.Run(context.Background(), args)
		return out.String(), errBuf.String(), err
	}

	// 1. weft init
	stdout, _, err := runCLI("", "init", ws)
	if err != nil {
		t.Fatalf("weft init failed: %v", err)
	}
	if !strings.Contains(stdout, "models/claude-sonnet.md") {
		t.Fatalf("unexpected init output: %s", stdout)
	}

	// Add a local mock model pointing to srv.URL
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
	if err := os.WriteFile(filepath.Join(ws, "models", "mock.md"), []byte(mockModel), 0o644); err != nil {
		t.Fatalf("write mock model: %v", err)
	}

	// 2. weft check
	stdout, _, err = runCLI("", "--dir", ws, "check")
	if err != nil {
		t.Fatalf("weft check failed: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "5 model(s)") {
		t.Fatalf("expected 5 models in check output:\n%s", stdout)
	}

	// 3. weft models show mock
	stdout, _, err = runCLI("", "models", "--dir", ws, "show", "mock")
	if err != nil {
		t.Fatalf("weft models show failed: %v", err)
	}
	if !strings.Contains(stdout, "Always be concise.") || strings.Contains(stdout, "test-default-key") {
		t.Fatalf("expected masked key & model body in show output:\n%s", stdout)
	}

	// 4. weft run --user feishu_ou_123 --output json "hi"
	stdout, _, err = runCLI("", "run", "--dir", ws, "--user", "feishu_ou_123", "--model", "mock", "--output", "json", "hi")
	if err != nil {
		t.Fatalf("weft run failed: %v", err)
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

	// Verify user workspace and session were created under ws/users/feishu_ou_123/
	if _, err := os.Stat(filepath.Join(ws, "users", "feishu_ou_123", "workspace")); err != nil {
		t.Fatalf("expected per-user workspace dir: %v", err)
	}

	// 5. weft sessions --all-users
	stdout, _, err = runCLI("", "sessions", "--dir", ws, "--all-users")
	if err != nil {
		t.Fatalf("weft sessions failed: %v", err)
	}
	if !strings.Contains(stdout, "feishu_ou_123") || !strings.Contains(stdout, "mock") {
		t.Fatalf("unexpected sessions output:\n%s", stdout)
	}
}
