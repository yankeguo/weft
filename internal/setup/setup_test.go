package setup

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

	tea "github.com/charmbracelet/bubbletea"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/modelsdev"
	"github.com/yankeguo/weft/internal/tools"
)

func TestBootstrapRoot(t *testing.T) {
	t.Run("empty dir populates placeholders except models", func(t *testing.T) {
		root := t.TempDir()
		res, err := BootstrapRoot(root)
		if err != nil {
			t.Fatalf("BootstrapRoot failed: %v", err)
		}
		if !res.PopulatedPlaceholders {
			t.Fatalf("expected PopulatedPlaceholders=true")
		}
		// models/ must exist and be empty
		entries, err := os.ReadDir(filepath.Join(root, "models"))
		if err != nil {
			t.Fatalf("read models dir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected models/ to stay empty, got %d entries", len(entries))
		}
		// AGENTS.md, agents/, skills/ must be populated
		for _, rel := range []string{"AGENTS.md", ".gitignore", ".env.example", "agents/default.md", "skills/code-review/SKILL.md"} {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				t.Fatalf("expected %s to exist: %v", rel, err)
			}
		}
	})

	t.Run("non-empty dir does not populate placeholders", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("Custom agents"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := BootstrapRoot(root)
		if err != nil {
			t.Fatalf("BootstrapRoot failed: %v", err)
		}
		if res.PopulatedPlaceholders || len(res.CreatedFiles) != 0 {
			t.Fatalf("expected no placeholders written, got %+v", res)
		}
		for _, d := range []string{"models", "agents", "skills"} {
			if info, err := os.Stat(filepath.Join(root, d)); err != nil || !info.IsDir() {
				t.Fatalf("expected dir %s created", d)
			}
		}
	})
}

func TestWriteModelDraftAndDotEnvUpsert(t *testing.T) {
	root := t.TempDir()
	_, _ = BootstrapRoot(root)

	// Pre-populate .env with a comment and another key
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("# keep me\nOTHER=1\nANTHROPIC_API_KEY=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	written, err := WriteModelDraft(root, ModelDraft{
		LocalName:      "claude-sonnet",
		Provider:       config.ProviderAnthropic,
		URL:            "https://api.anthropic.com",
		ModelID:        "claude-sonnet-4-6",
		EnvVar:         "ANTHROPIC_API_KEY",
		APIKeyValue:    "sk-ant-new-secret",
		Default:        true,
		Vision:         true,
		Tools:          true,
		Streaming:      true,
		ContextWindow:  200000,
		MaxTokens:      16384,
		ThinkingEffort: config.EffortMedium,
	})
	if err != nil {
		t.Fatalf("WriteModelDraft failed: %v", err)
	}

	rawMD, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawMD), "sk-ant-new-secret") {
		t.Fatalf("raw API key must not be written into markdown file:\n%s", string(rawMD))
	}
	if !strings.Contains(string(rawMD), "${ANTHROPIC_API_KEY}") || !strings.Contains(string(rawMD), "default: true") {
		t.Fatalf("unexpected model markdown:\n%s", string(rawMD))
	}

	rawEnv, err := os.ReadFile(filepath.Join(root, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEnv), "# keep me") || !strings.Contains(string(rawEnv), "OTHER=1") || !strings.Contains(string(rawEnv), "ANTHROPIC_API_KEY=sk-ant-new-secret") {
		t.Fatalf("unexpected .env content:\n%s", string(rawEnv))
	}

	// Verify config.Load reads it cleanly
	reg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := reg.ExplicitDefaultModel()
	if !ok || m.Name != "claude-sonnet" || m.APIKey != "sk-ant-new-secret" || !m.Vision || m.Thinking.Effort != config.EffortMedium {
		t.Fatalf("unexpected loaded default model: ok=%v model=%+v", ok, m)
	}
}

func TestWizardStateMachine(t *testing.T) {
	root := t.TempDir()
	cat := &modelsdev.Catalog{
		Providers: map[string]modelsdev.Provider{
			"deepseek": {
				ID:   "deepseek",
				Name: "DeepSeek",
				NPM:  "@ai-sdk/openai-compatible",
				API:  "https://api.deepseek.com",
				Env:  []string{"DEEPSEEK_API_KEY"},
				Models: map[string]modelsdev.Model{
					"deepseek-r1": {
						ID:         "deepseek-r1",
						Name:       "DeepSeek R1",
						Reasoning:  true,
						ToolCall:   true,
						Modalities: modelsdev.Modalities{Input: []string{"text", "image"}},
						Limit:      modelsdev.Limits{Context: 128000, Output: 16384},
					},
				},
			},
		},
	}

	wiz := newModelWizard(context.Background(), root, nil, "")
	wiz.Update(catalogLoadedMsg{catalog: cat})
	if wiz.step != stepProvider {
		t.Fatalf("expected stepProvider, got %v", wiz.step)
	}

	// Select first provider (DeepSeek)
	wiz.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if wiz.step != stepModel {
		t.Fatalf("expected stepModel, got %v", wiz.step)
	}

	// Select first model (deepseek-r1)
	wiz.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if wiz.step != stepConfig {
		t.Fatalf("expected stepConfig, got %v", wiz.step)
	}

	// Advance through all 7 fields to stepCredentials
	for range 7 {
		wiz.Update(tea.KeyMsg{Type: tea.KeyEnter})
	}
	if wiz.step != stepCredentials {
		t.Fatalf("expected stepCredentials, got %v", wiz.step)
	}

	// Type API key & save
	wiz.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("sk-ds-123")})
	wiz.Update(tea.KeyMsg{Type: tea.KeyEnter}) // move to Save button
	wiz.Update(tea.KeyMsg{Type: tea.KeyEnter}) // confirm
	if !wiz.completed {
		t.Fatalf("expected wizard completed")
	}

	d := wiz.draft()
	if d.LocalName != "deepseek-r1" || d.Provider != config.ProviderOpenAI || d.URL != "https://api.deepseek.com" ||
		!d.Default || !d.Vision || d.EnvVar != "DEEPSEEK_API_KEY" || d.APIKeyValue != "sk-ds-123" {
		t.Fatalf("unexpected wizard draft: %+v", d)
	}
}

func TestSetupRunBranchesAndEmbeddedSkillIsolation(t *testing.T) {
	var capturedSystem string
	var capturedTools []string

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m.Role == "system" {
				capturedSystem = m.Content
			}
		}
		capturedTools = nil
		for _, td := range body.Tools {
			capturedTools = append(capturedTools, td.Function.Name)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Setup ready!\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	// Branch 2: explicit default: true model -> directly enters Setup TUI without picker
	t.Run("explicit default model and isolated setup skill", func(t *testing.T) {
		root := t.TempDir()
		_, _ = BootstrapRoot(root)

		// Add a user skill that MUST NOT be loaded in setup mode
		_ = os.MkdirAll(filepath.Join(root, "skills", "user-only-skill"), 0o755)
		_ = os.WriteFile(filepath.Join(root, "skills", "user-only-skill", "SKILL.md"), []byte("---\nname: user-only-skill\ndescription: SECRET_USER_SKILL_MARKER\n---\nSecret\n"), 0o644)

		// Add explicit default model
		modelMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-m\ndefault: true\n---\n", llmSrv.URL)
		_ = os.WriteFile(filepath.Join(root, "models", "m1.md"), []byte(modelMD), 0o644)

		var out, errBuf bytes.Buffer
		err := Run(context.Background(), Options{
			RootDir:      root,
			Stdin:        strings.NewReader("Inspect my setup\n/check\n/exit\n"),
			Stdout:       &out,
			Stderr:       &errBuf,
			IsTTY:        false,
			HTTPClient:   llmSrv.Client(),
			ApprovalMode: tools.ApprovalReadOnly,
		})
		if err != nil {
			t.Fatalf("setup.Run failed: %v\nstderr=%s", err, errBuf.String())
		}
		if !strings.Contains(out.String(), "Setup ready!") {
			t.Fatalf("expected LLM output in stdout:\n%s", out.String())
		}
		if !strings.Contains(capturedSystem, "weft-setup-guide") || !strings.Contains(capturedSystem, "weft Directory & Configuration Specification") {
			t.Fatalf("expected embedded weft-setup-guide in system prompt")
		}
		if strings.Contains(capturedSystem, "SECRET_USER_SKILL_MARKER") || strings.Contains(capturedSystem, "user-only-skill") {
			t.Fatalf("user workspace skills must NOT be loaded in setup mode")
		}
		hasSearch := false
		for _, tn := range capturedTools {
			if tn == "search_models_dev" {
				hasSearch = true
			}
			if tn == "delegate_agent" {
				t.Fatalf("delegate_agent should not be exposed in setup mode")
			}
		}
		if !hasSearch {
			t.Fatalf("expected search_models_dev tool in setup mode; got %v", capturedTools)
		}
		// Setup mode must not pollute ./data/users/
		if _, err := os.Stat(filepath.Join(root, "data", "users")); !os.IsNotExist(err) {
			t.Fatalf("setup mode should not create persistent user sessions in data/users")
		}
	})

	// Branch 3: non-empty models/ WITHOUT default: true -> prompts user to select one
	t.Run("no default model prompts user to select", func(t *testing.T) {
		root := t.TempDir()
		_, _ = BootstrapRoot(root)
		modelMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-a\n---\n", llmSrv.URL)
		_ = os.WriteFile(filepath.Join(root, "models", "alpha.md"), []byte(modelMD), 0o644)
		_ = os.WriteFile(filepath.Join(root, "models", "beta.md"), []byte(modelMD), 0o644)

		var out, errBuf bytes.Buffer
		err := Run(context.Background(), Options{
			RootDir:      root,
			Stdin:        strings.NewReader("2\n/exit\n"),
			Stdout:       &out,
			Stderr:       &errBuf,
			IsTTY:        false,
			HTTPClient:   llmSrv.Client(),
			ApprovalMode: tools.ApprovalReadOnly,
		})
		if err != nil {
			t.Fatalf("setup.Run branch 3 failed: %v\nstderr=%s", err, errBuf.String())
		}
		if !strings.Contains(out.String(), "Select a model") || !strings.Contains(out.String(), "model: beta") {
			t.Fatalf("expected picker prompt and selected model beta:\n%s", out.String())
		}
	})
}

func TestSearchModelsDevTool(t *testing.T) {
	cat := &modelsdev.Catalog{
		Providers: map[string]modelsdev.Provider{
			"openai": {
				ID:   "openai",
				Name: "OpenAI",
				NPM:  "@ai-sdk/openai",
				Env:  []string{"OPENAI_API_KEY"},
				Models: map[string]modelsdev.Model{
					"gpt-5": {
						ID:         "gpt-5",
						Name:       "GPT-5",
						Reasoning:  true,
						ToolCall:   true,
						Modalities: modelsdev.Modalities{Input: []string{"text", "image"}},
						Limit:      modelsdev.Limits{Context: 200000, Output: 16384},
					},
				},
			},
		},
	}
	tool := NewSearchModelsDevTool(nil, "", cat)
	res, err := tool.Execute(context.Background(), &tools.ExecContext{}, json.RawMessage(`{"provider":"openai","query":"gpt-5"}`))
	if err != nil || res.IsError {
		t.Fatalf("search_models_dev failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Parts[0].Text, "model_id=gpt-5") || !strings.Contains(res.Parts[0].Text, "OPENAI_API_KEY") {
		t.Fatalf("unexpected tool output:\n%s", res.Parts[0].Text)
	}
}
