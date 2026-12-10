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

	tea "charm.land/bubbletea/v2"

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
		entries, err := os.ReadDir(filepath.Join(root, "models"))
		if err != nil {
			t.Fatalf("read models dir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected models/ to stay empty, got %d entries", len(entries))
		}
		skillEntries, err := os.ReadDir(filepath.Join(root, "skills"))
		if err != nil {
			t.Fatalf("read skills dir: %v", err)
		}
		if len(skillEntries) != 0 {
			t.Fatalf("expected skills/ to stay empty, got %d entries", len(skillEntries))
		}
		mcpEntries, err := os.ReadDir(filepath.Join(root, "mcp_servers"))
		if err != nil {
			t.Fatalf("read mcp_servers dir: %v", err)
		}
		if len(mcpEntries) != 0 {
			t.Fatalf("expected mcp_servers/ to stay empty, got %d entries", len(mcpEntries))
		}
		chEntries, err := os.ReadDir(filepath.Join(root, "channels"))
		if err != nil {
			t.Fatalf("read channels dir: %v", err)
		}
		if len(chEntries) != 0 {
			t.Fatalf("expected channels/ to stay empty, got %d entries", len(chEntries))
		}
		for _, rel := range []string{".gitignore", ".dockerignore", "Dockerfile", "agents/default.md"} {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				t.Fatalf("expected %s to exist: %v", rel, err)
			}
		}
		if len(res.CreatedFiles) != 4 {
			t.Fatalf("expected 4 starter files (.gitignore, .dockerignore, Dockerfile, agents/default.md), got %v", res.CreatedFiles)
		}
		dockerignoreBytes, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
		if err != nil {
			t.Fatalf("read .dockerignore: %v", err)
		}
		for _, entry := range []string{".env", ".env.*", ".git", ".gitignore", ".dockerignore", "data/", "Dockerfile"} {
			if !strings.Contains(string(dockerignoreBytes), entry) {
				t.Fatalf("expected .dockerignore to contain %q:\n%s", entry, string(dockerignoreBytes))
			}
		}
		dockerfileBytes, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
		if err != nil {
			t.Fatalf("read Dockerfile: %v", err)
		}
		for _, want := range []string{
			"ghcr.io/yankeguo/weft:latest AS weft",
			"ubuntu:26.04, debian:trixie-slim, python:3.15-slim, node:26-slim",
			"FROM ubuntu:26.04",
			"COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft",
			"COPY mcp_servers/ ./mcp_servers/",
			"COPY channels/ ./channels/",
			"WEFT_LISTEN=:8080",
			"EXPOSE 8080",
			`ENTRYPOINT ["/usr/local/bin/weft"]`,
		} {
			if !strings.Contains(string(dockerfileBytes), want) {
				t.Fatalf("expected Dockerfile to contain %q:\n%s", want, string(dockerfileBytes))
			}
		}
	})

	t.Run("existing root starter files are preserved", func(t *testing.T) {
		root := t.TempDir()
		customDockerfile := "FROM scratch\n"
		if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte(customDockerfile), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := BootstrapRoot(root)
		if err != nil {
			t.Fatalf("BootstrapRoot failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != customDockerfile {
			t.Fatalf("expected existing Dockerfile to be preserved, got %q", string(got))
		}
		if len(res.CreatedFiles) != 3 {
			t.Fatalf("expected remaining 3 starter files created, got %v", res.CreatedFiles)
		}
	})

	t.Run("non-empty dir does not populate placeholders", func(t *testing.T) {
		root := t.TempDir()
		_ = os.MkdirAll(filepath.Join(root, "agents"), 0o755)
		if err := os.WriteFile(filepath.Join(root, "agents", "custom.md"), []byte("---\ndescription: Custom\n---\nHi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := BootstrapRoot(root)
		if err != nil {
			t.Fatalf("BootstrapRoot failed: %v", err)
		}
		if res.PopulatedPlaceholders || len(res.CreatedFiles) != 0 {
			t.Fatalf("expected no placeholders written, got %+v", res)
		}
		for _, d := range []string{"models", "agents", "skills", "mcp_servers"} {
			if info, err := os.Stat(filepath.Join(root, d)); err != nil || !info.IsDir() {
				t.Fatalf("expected dir %s created", d)
			}
		}
	})
}

func TestWriteModelDraftAndDotEnvUpsert(t *testing.T) {
	root := t.TempDir()
	_, _ = BootstrapRoot(root)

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

	reg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := reg.ExplicitDefaultModel()
	if !ok || m.Name != "claude-sonnet" || m.APIKey != "sk-ant-new-secret" || !m.Vision || m.Thinking.Effort != config.EffortMedium {
		t.Fatalf("unexpected loaded default model: ok=%v model=%+v", ok, m)
	}
}

func TestOrderedModelsAndUnifiedWizardFlow(t *testing.T) {
	reg := &config.Registry{
		Models: map[string]*config.ModelConfig{
			"alpha": {Name: "alpha", Default: false},
			"zeta":  {Name: "zeta", Default: true},
			"beta":  {Name: "beta", Default: false},
		},
	}
	ordered := OrderedModelsForSetup(reg)
	if len(ordered) != 3 || ordered[0].Name != "zeta" || ordered[1].Name != "alpha" || ordered[2].Name != "beta" {
		t.Fatalf("expected default model pinned first, got %+v", ordered)
	}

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

	// Start with existing models (including a default model) -> navigate to "+ Configure a new model"
	wiz := newModelWizard(context.Background(), root, ordered, nil, "")
	wiz.osLookupEnv = func(string) (string, bool) { return "", false }
	if wiz.step != stepSelectModel {
		t.Fatalf("expected initial stepSelectModel, got %v", wiz.step)
	}
	// Move cursor past the 3 existing models to index 3 ("+ Configure a new model")
	for range 3 {
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.step != stepLoading {
		t.Fatalf("expected stepLoading after choosing new model wizard, got %v", wiz.step)
	}
	wiz.Update(catalogLoadedMsg{catalog: cat})
	if wiz.step != stepProvider {
		t.Fatalf("expected stepProvider, got %v", wiz.step)
	}

	// Select DeepSeek -> deepseek-r1
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.step != stepModel {
		t.Fatalf("expected stepModel, got %v", wiz.step)
	}
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.step != stepConfig {
		t.Fatalf("expected stepConfig, got %v", wiz.step)
	}

	// Because an existing default model is already present, markDefault should default to false
	if wiz.markDefault {
		t.Fatalf("expected markDefault=false when an existing default model already exists")
	}

	// Advance through all 8 config slots to stepCredentials
	for range 8 {
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	if wiz.step != stepCredentials {
		t.Fatalf("expected stepCredentials, got %v", wiz.step)
	}

	for _, r := range "sk-ds-123" {
		wiz.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // move to Save
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // confirm
	if !wiz.completed {
		t.Fatalf("expected wizard completed")
	}

	d := wiz.draft()
	if d.LocalName != "deepseek-r1" || d.Default || !d.Vision || d.EnvVar != "DEEPSEEK_API_KEY" || d.APIKeyValue != "sk-ds-123" {
		t.Fatalf("unexpected wizard draft: %+v", d)
	}

	// Verify selector view shows missing-key warning badge and scrolls cleanly with many models.
	many := make([]*config.ModelConfig, 0, 16)
	for i := range 16 {
		many = append(many, &config.ModelConfig{
			Name:           fmt.Sprintf("model-%02d", i+1),
			Provider:       config.ProviderOpenAI,
			Model:          fmt.Sprintf("gpt-%02d", i+1),
			Default:        i == 0,
			MissingEnvVars: []string{"OPENAI_API_KEY"},
		})
	}
	wizMany := newModelWizard(context.Background(), root, many, nil, "")
	wizMany.Update(tea.WindowSizeMsg{Width: 96, Height: 26})
	v0 := wizMany.View().Content
	if !strings.Contains(v0, "unset key") || !strings.Contains(v0, "↓ more") {
		t.Fatalf("expected unset key badge and scroll indicator in viewSelectModel:\n%s", v0)
	}
	wizMany.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if wizMany.selectOffset == 0 {
		t.Fatalf("expected PgDown to scroll selectOffset")
	}
}

func TestSetupRunSelectorDiagnosticsAndFixCommand(t *testing.T) {
	var capturedSystem string
	var capturedUserMsgs []string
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
		capturedUserMsgs = nil
		for _, m := range body.Messages {
			if m.Role == "system" {
				capturedSystem = m.Content
			}
			if m.Role == "user" {
				capturedUserMsgs = append(capturedUserMsgs, m.Content)
			}
		}
		capturedTools = nil
		for _, td := range body.Tools {
			capturedTools = append(capturedTools, td.Function.Name)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"I see the diagnostics and can fix them.\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":8}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	// Test 1: default model pinned first (never skipped), isolated embedded skill, no user skills
	t.Run("selector pins default first and isolates setup skill", func(t *testing.T) {
		root := t.TempDir()
		_, _ = BootstrapRoot(root)

		_ = os.MkdirAll(filepath.Join(root, "skills", "user-only-skill"), 0o755)
		_ = os.WriteFile(filepath.Join(root, "skills", "user-only-skill", "SKILL.md"), []byte("---\nname: user-only-skill\ndescription: SECRET_USER_SKILL_MARKER\n---\nSecret\n"), 0o644)

		alphaMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-a\n---\n", llmSrv.URL)
		zetaMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-z\ndefault: true\n---\n", llmSrv.URL)
		_ = os.WriteFile(filepath.Join(root, "models", "alpha.md"), []byte(alphaMD), 0o644)
		_ = os.WriteFile(filepath.Join(root, "models", "zeta.md"), []byte(zetaMD), 0o644)

		var out, errBuf bytes.Buffer
		// Choice "1" selects zeta (pinned first because default: true)
		err := Run(context.Background(), Options{
			RootDir:      root,
			Stdin:        strings.NewReader("1\nHello setup\n/exit\n"),
			Stdout:       &out,
			Stderr:       &errBuf,
			IsTTY:        false,
			HTTPClient:   llmSrv.Client(),
			ApprovalMode: tools.ApprovalReadOnly,
		})
		if err != nil {
			t.Fatalf("setup.Run failed: %v\nstderr=%s", err, errBuf.String())
		}
		if !strings.Contains(out.String(), "[1] zeta [default]") || !strings.Contains(out.String(), "model: zeta") {
			t.Fatalf("expected zeta pinned first with [default] and selected:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "Config check: OK") {
			t.Fatalf("expected clean pre-REPL config check:\n%s", out.String())
		}
		if !strings.Contains(capturedSystem, "weft-setup-guide") {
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
		if _, err := os.Stat(filepath.Join(root, "data", "users")); !os.IsNotExist(err) {
			t.Fatalf("setup mode should not create persistent user sessions in data/users")
		}
	})

	// Test 2: pre-REPL diagnostics printed + `/fix` injects all issues into conversation context
	t.Run("pre-REPL diagnostics printed and /fix injects issues into LLM context", func(t *testing.T) {
		root := t.TempDir()
		_, _ = BootstrapRoot(root)

		// Model without default: true -> causes agent default & reviewer (which omit model:) to fail check
		modelMD := fmt.Sprintf("---\nprovider: openai\nurl: %s\nmodel: mock-m\n---\n", llmSrv.URL)
		_ = os.WriteFile(filepath.Join(root, "models", "m1.md"), []byte(modelMD), 0o644)

		// Add agent referencing a nonexistent skill
		_ = os.WriteFile(filepath.Join(root, "agents", "broken.md"), []byte("---\ndescription: Broken\nmodel: m1\nskills:\n  - ghost-skill\n---\nHi\n"), 0o644)

		var out, errBuf bytes.Buffer
		err := Run(context.Background(), Options{
			RootDir:      root,
			Stdin:        strings.NewReader("1\n/fix please mark m1 as default\n/exit\n"),
			Stdout:       &out,
			Stderr:       &errBuf,
			IsTTY:        false,
			HTTPClient:   llmSrv.Client(),
			ApprovalMode: tools.ApprovalReadOnly,
		})
		if err != nil {
			t.Fatalf("setup.Run with diagnostics failed: %v\nstderr=%s", err, errBuf.String())
		}

		// Pre-REPL output must display both errors/warnings and /fix hint
		for _, want := range []string{
			"Config check found",
			"does not specify a model and no model in ./models/ is marked default: true",
			`unknown skill "ghost-skill"`,
			"run `/fix`",
			"I see the diagnostics and can fix them.",
		} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("expected %q in output:\n%s", want, out.String())
			}
		}

		// Verify /fix injected the diagnostics AND the user's extra instruction into the LLM prompt
		if len(capturedUserMsgs) != 1 {
			t.Fatalf("expected 1 user message sent via /fix, got %d", len(capturedUserMsgs))
		}
		fixPrompt := capturedUserMsgs[0]
		for _, want := range []string{
			"does not specify a model and no model in ./models/ is marked default: true",
			`unknown skill "ghost-skill"`,
			"please mark m1 as default",
		} {
			if !strings.Contains(fixPrompt, want) {
				t.Fatalf("/fix prompt missing %q:\n%s", want, fixPrompt)
			}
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

	cat.FromFallback = true
	cat.FetchError = "dial tcp: network unreachable"
	resFallback, err := tool.Execute(context.Background(), &tools.ExecContext{}, json.RawMessage(`{"provider":"openai","query":"gpt-5"}`))
	if err != nil || resFallback.IsError {
		t.Fatalf("search_models_dev fallback failed: err=%v res=%+v", err, resFallback)
	}
	if !strings.Contains(resFallback.Parts[0].Text, "built-in models.dev snapshot") {
		t.Fatalf("expected fallback source label in tool output:\n%s", resFallback.Parts[0].Text)
	}

	wiz := newModelWizard(context.Background(), t.TempDir(), nil, nil, "")
	wiz.width = 100
	wiz.height = 30
	wiz.Update(catalogLoadedMsg{catalog: cat})
	view := wiz.View().Content
	if !strings.Contains(view, "built-in snapshot") || !strings.Contains(view, "OpenAI") {
		t.Fatalf("expected wizard to show fallback notice and embedded provider, got:\n%s", view)
	}
}

func TestWizardPasteAndEscDuringLoading(t *testing.T) {
	cat := &modelsdev.Catalog{
		Providers: map[string]modelsdev.Provider{
			"openai": {
				ID:     "openai",
				Name:   "OpenAI",
				NPM:    "@ai-sdk/openai",
				Models: map[string]modelsdev.Model{"gpt-5": {ID: "gpt-5", Name: "GPT-5"}},
			},
			"anthropic": {
				ID:     "anthropic",
				Name:   "Anthropic",
				NPM:    "@ai-sdk/anthropic",
				Models: map[string]modelsdev.Model{"claude-sonnet-4-6": {ID: "claude-sonnet-4-6", Name: "Claude Sonnet 4.6"}},
			},
		},
	}
	wiz := newModelWizard(context.Background(), t.TempDir(), nil, nil, "")
	wiz.Update(tea.WindowSizeMsg{Width: 90, Height: 24})

	// Press Enter on "+ Configure a new model" -> stepLoading, then Esc -> stepSelectModel.
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.step != stepLoading {
		t.Fatalf("expected stepLoading, got %v", wiz.step)
	}
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if wiz.step != stepSelectModel {
		t.Fatalf("expected Esc during loading to return to stepSelectModel, got %v", wiz.step)
	}
	// Late catalogLoadedMsg caches catalog without hijacking stepSelectModel.
	wiz.Update(catalogLoadedMsg{catalog: cat})
	if wiz.step != stepSelectModel || wiz.catalog == nil {
		t.Fatalf("expected catalog cached while staying on stepSelectModel, step=%v cat=%v", wiz.step, wiz.catalog)
	}

	// Re-entering uses cached catalog immediately, and PasteMsg filters providers.
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.step != stepProvider {
		t.Fatalf("expected immediate stepProvider from cached catalog, got %v", wiz.step)
	}
	wiz.Update(tea.PasteMsg{Content: "anthro"})
	if len(wiz.provFiltered) != 1 || wiz.provFiltered[0].ID != "anthropic" {
		t.Fatalf("expected PasteMsg to filter to anthropic, got %+v", wiz.provFiltered)
	}
}

func TestWizardExistingEnvCredentials(t *testing.T) {
	advanceToCreds := func(t *testing.T, wiz *modelWizard, cat *modelsdev.Catalog) {
		t.Helper()
		wiz.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // + Configure a new model -> loading
		wiz.Update(catalogLoadedMsg{catalog: cat})      // -> stepProvider
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> stepModel
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> stepConfig
		for range 8 {
			wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> stepCredentials
		}
		if wiz.step != stepCredentials {
			t.Fatalf("expected stepCredentials, got %v", wiz.step)
		}
	}

	deepseekCat := &modelsdev.Catalog{
		Providers: map[string]modelsdev.Provider{
			"deepseek": {
				ID:   "deepseek",
				Name: "DeepSeek",
				NPM:  "@ai-sdk/openai-compatible",
				API:  "https://api.deepseek.com",
				Env:  []string{"DEEPSEEK_API_KEY"},
				Models: map[string]modelsdev.Model{
					"deepseek-r1": {ID: "deepseek-r1", Name: "DeepSeek R1", ToolCall: true},
				},
			},
		},
	}

	t.Run("dotenv already configured hides empty input and focuses save", func(t *testing.T) {
		root := t.TempDir()
		origEnv := "DEEPSEEK_API_KEY=sk-dotenv-secret-9999\n"
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(origEnv), 0o600); err != nil {
			t.Fatal(err)
		}

		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(string) (string, bool) { return "", false }
		advanceToCreds(t, wiz, deepseekCat)

		if wiz.showAPIKeyInput() {
			t.Fatalf("expected API key input box to be hidden when .env already has key")
		}
		if wiz.credFocus != 2 {
			t.Fatalf("expected initial credFocus=2 (Save), got %d", wiz.credFocus)
		}
		view := wiz.View().Content
		if !strings.Contains(view, "Ready — set in ./.env (sk-d…9999)") {
			t.Fatalf("expected ready notice with masked .env value, got:\n%s", view)
		}
		if strings.Contains(view, "API key (to .env)") {
			t.Fatalf("did not expect empty API key input field when key is already ready:\n%s", view)
		}
		if !strings.Contains(view, "r replace key in ./.env") {
			t.Fatalf("expected replace shortcut hint for .env key:\n%s", view)
		}

		// Single Enter confirms and saves without mutating .env.
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if !wiz.completed {
			t.Fatalf("expected single Enter on Save to complete wizard")
		}
		d := wiz.draft()
		if d.EnvVar != "DEEPSEEK_API_KEY" || d.APIKeyValue != "" || !d.Default {
			t.Fatalf("unexpected draft: %+v", d)
		}
		if _, err := WriteModelDraft(root, d); err != nil {
			t.Fatalf("WriteModelDraft: %v", err)
		}
		gotEnv, _ := os.ReadFile(filepath.Join(root, ".env"))
		if string(gotEnv) != origEnv {
			t.Fatalf("expected .env untouched when reusing existing key, got %q", string(gotEnv))
		}
	})

	t.Run("OS env already configured hides input and ignores replace shortcut", func(t *testing.T) {
		root := t.TempDir()
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "sk-os-secret-1234", true
			}
			return "", false
		}
		advanceToCreds(t, wiz, deepseekCat)

		if wiz.showAPIKeyInput() || wiz.credFocus != 2 {
			t.Fatalf("expected hidden input and focus=2, show=%v focus=%d", wiz.showAPIKeyInput(), wiz.credFocus)
		}
		view := wiz.View().Content
		if !strings.Contains(view, "Ready — set in OS env (sk-o…1234)") {
			t.Fatalf("expected OS env ready notice, got:\n%s", view)
		}
		if strings.Contains(view, "API key (to .env)") || strings.Contains(view, "r replace key") {
			t.Fatalf("did not expect .env key input or replace hint when OS env provides key:\n%s", view)
		}

		// Pressing 'r' must not open .env replacement box when OS env takes precedence.
		wiz.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
		if wiz.showAPIKeyInput() || wiz.credFocus != 2 {
			t.Fatalf("expected 'r' to be ignored for OS env key, show=%v focus=%d", wiz.showAPIKeyInput(), wiz.credFocus)
		}

		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if !wiz.completed || wiz.draft().APIKeyValue != "" {
			t.Fatalf("expected clean completion reusing OS env key, completed=%v draft=%+v", wiz.completed, wiz.draft())
		}
	})

	t.Run("OS env overrides different dotenv value clearly", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEEPSEEK_API_KEY=sk-dot-old-2222\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "sk-os-live-1111", true
			}
			return "", false
		}
		advanceToCreds(t, wiz, deepseekCat)

		view := wiz.View().Content
		if !strings.Contains(view, "Ready — OS env (sk…11) overrides ./.env (sk…22)") {
			t.Fatalf("expected OS-overrides-dotenv status, got:\n%s", view)
		}
	})

	t.Run("multi-env provider selects already-configured alternate env var", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("GOOGLE_API_KEY=AIza-google-8888\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		googleCat := &modelsdev.Catalog{
			Providers: map[string]modelsdev.Provider{
				"google": {
					ID:   "google",
					Name: "Google",
					NPM:  "@ai-sdk/google",
					Env:  []string{"GOOGLE_API_KEY", "GEMINI_API_KEY"},
					Models: map[string]modelsdev.Model{
						"gemini-2.5-pro": {ID: "gemini-2.5-pro", Name: "Gemini 2.5 Pro", ToolCall: true},
					},
				},
			},
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(string) (string, bool) { return "", false }
		advanceToCreds(t, wiz, googleCat)

		if got := wiz.envVarInput.Value(); got != "GOOGLE_API_KEY" {
			t.Fatalf("expected wizard to pick already-set GOOGLE_API_KEY, got %q", got)
		}
		if wiz.showAPIKeyInput() || wiz.credFocus != 2 {
			t.Fatalf("expected hidden input and focus=2, show=%v focus=%d", wiz.showAPIKeyInput(), wiz.credFocus)
		}
	})

	t.Run("replace dotenv key via r and cancel via Esc", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEEPSEEK_API_KEY=sk-old-11112222\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(string) (string, bool) { return "", false }
		advanceToCreds(t, wiz, deepseekCat)

		// Press 'r' to reveal replacement input.
		wiz.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
		if !wiz.showAPIKeyInput() || wiz.credFocus != 1 {
			t.Fatalf("expected replace mode active on field 1, show=%v focus=%d", wiz.showAPIKeyInput(), wiz.credFocus)
		}
		for _, r := range "sk-temp" {
			wiz.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		if !strings.Contains(wiz.View().Content, "will overwrite existing DEEPSEEK_API_KEY in ./.env") {
			t.Fatalf("expected overwrite warning, got:\n%s", wiz.View().Content)
		}

		// Esc cancels replace mode, clears input, and returns focus to Save.
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
		if wiz.step != stepCredentials || wiz.showAPIKeyInput() || wiz.credFocus != 2 || wiz.apiKeyInput.Value() != "" {
			t.Fatalf("expected Esc to exit replace mode cleanly, step=%v show=%v focus=%d val=%q",
				wiz.step, wiz.showAPIKeyInput(), wiz.credFocus, wiz.apiKeyInput.Value())
		}

		// Re-open replace mode and save new value.
		wiz.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
		for _, r := range "sk-new-77778888" {
			wiz.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> Save
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> complete
		if !wiz.completed || wiz.draft().APIKeyValue != "sk-new-77778888" {
			t.Fatalf("expected updated key in draft, completed=%v draft=%+v", wiz.completed, wiz.draft())
		}
	})

	t.Run("editing env var dynamically toggles API key input visibility", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEEPSEEK_API_KEY=sk-dotenv-123456\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(string) (string, bool) { return "", false }
		advanceToCreds(t, wiz, deepseekCat)

		// Up from Save (2) skips hidden field 1 and lands directly on EnvVar (0).
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		if wiz.credFocus != 0 {
			t.Fatalf("expected Up from Save to land on EnvVar (0), got %d", wiz.credFocus)
		}

		// Change env var to an unset name -> API key box appears.
		wiz.envVarInput.SetValue("DEEPSEEK_API_KEY_ALT")
		wiz.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
		if !wiz.showAPIKeyInput() {
			t.Fatalf("expected API key input to appear for unset env var")
		}
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if wiz.credFocus != 1 {
			t.Fatalf("expected Enter on unset env var to focus API key (1), got %d", wiz.credFocus)
		}

		// Switch back to already-set env var -> API key box hides again and Enter jumps to Save.
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		wiz.envVarInput.SetValue("DEEPSEEK_API_KE")
		wiz.Update(tea.KeyPressMsg{Code: 'Y', Text: "Y"})
		if wiz.showAPIKeyInput() {
			t.Fatalf("expected API key input to hide again for ready env var")
		}
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if wiz.credFocus != 2 {
			t.Fatalf("expected Enter on ready env var to jump to Save (2), got %d", wiz.credFocus)
		}
	})

	t.Run("empty OS env var warns that it shadows dotenv", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DEEPSEEK_API_KEY=sk-dotenv-123456\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(k string) (string, bool) {
			if k == "DEEPSEEK_API_KEY" {
				return "", true
			}
			return "", false
		}
		advanceToCreds(t, wiz, deepseekCat)

		if wiz.credFocus != 0 || wiz.showAPIKeyInput() {
			t.Fatalf("expected focus=0 and hidden input when OS env sets empty string, focus=%d show=%v", wiz.credFocus, wiz.showAPIKeyInput())
		}
		view := wiz.View().Content
		if !strings.Contains(view, "OS env sets DEEPSEEK_API_KEY to empty string (shadows ./.env)") {
			t.Fatalf("expected empty-OS-env shadow warning, got:\n%s", view)
		}
	})

	t.Run("custom endpoint hints existing dotenv keys and reuses once entered", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("MY_PROXY_API_KEY=sk-proxy-99990000\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wiz := newModelWizard(context.Background(), root, nil, nil, "")
		wiz.osLookupEnv = func(string) (string, bool) { return "", false }
		wiz.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})        // -> loading
		wiz.Update(catalogLoadedMsg{catalog: deepseekCat})     // -> stepProvider (DeepSeek + Custom)
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyDown})         // -> Custom
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})        // -> stepConfig
		wiz.modelIDInput.SetValue("my-model")
		for range 8 {
			wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> stepCredentials
		}
		if wiz.step != stepCredentials || wiz.credFocus != 0 || wiz.showAPIKeyInput() {
			t.Fatalf("expected stepCredentials focus=0 hidden input for empty custom env var, step=%v focus=%d show=%v",
				wiz.step, wiz.credFocus, wiz.showAPIKeyInput())
		}
		view := wiz.View().Content
		if !strings.Contains(view, "In ./.env: MY_PROXY_API_KEY") {
			t.Fatalf("expected existing .env var hint, got:\n%s", view)
		}

		for _, r := range "MY_PROXY_API_KEY" {
			wiz.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		if wiz.showAPIKeyInput() {
			t.Fatalf("expected API key box to stay hidden once matching .env key name is entered")
		}
		if !strings.Contains(wiz.View().Content, "Ready — set in ./.env (sk-p…0000)") {
			t.Fatalf("expected ready notice after typing .env key name, got:\n%s", wiz.View().Content)
		}
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> Save
		wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter}) // -> complete
		if !wiz.completed || wiz.draft().EnvVar != "MY_PROXY_API_KEY" || wiz.draft().APIKeyValue != "" {
			t.Fatalf("unexpected custom draft: completed=%v draft=%+v", wiz.completed, wiz.draft())
		}
	})

	t.Run("describeDraftEnvOutcome reports reuse, update, and OS shadow accurately", func(t *testing.T) {
		root := t.TempDir()
		const envName = "WEFT_TEST_WIZARD_KEY_9182"
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(envName+"=sk-dot-11112222\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Reuse existing ./.env
		tuiNote, plainNote, warn := describeDraftEnvOutcome(root, ModelDraft{EnvVar: envName})
		if !strings.Contains(tuiNote, "using existing") || !strings.Contains(plainNote, "./.env") || warn != "" {
			t.Fatalf("unexpected reuse .env outcome: tui=%q plain=%q warn=%q", tuiNote, plainNote, warn)
		}

		// Update existing ./.env
		tuiNote, plainNote, warn = describeDraftEnvOutcome(root, ModelDraft{EnvVar: envName, APIKeyValue: "sk-new"})
		if !strings.Contains(tuiNote, "updated") || !strings.Contains(plainNote, "Updated") || warn != "" {
			t.Fatalf("unexpected update .env outcome: tui=%q plain=%q warn=%q", tuiNote, plainNote, warn)
		}

		// OS env set: reuse OS env & warn when writing .env while OS env shadows it
		t.Setenv(envName, "sk-os-33334444")
		tuiNote, plainNote, warn = describeDraftEnvOutcome(root, ModelDraft{EnvVar: envName})
		if !strings.Contains(tuiNote, "OS env") || !strings.Contains(plainNote, "OS environment") || warn != "" {
			t.Fatalf("unexpected reuse OS env outcome: tui=%q plain=%q warn=%q", tuiNote, plainNote, warn)
		}
		_, _, warn = describeDraftEnvOutcome(root, ModelDraft{EnvVar: envName, APIKeyValue: "sk-new"})
		if !strings.Contains(warn, "takes precedence over ./.env") {
			t.Fatalf("expected OS shadow warning, got %q", warn)
		}
	})
}

func TestMaskSecretValueUnifiedAndUTF8(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"short", "****"},
		{"12345678", "****"},
		{"123456789", "12…89"},
		{"123456789012345", "12…45"},
		{"1234567890123456", "1234…3456"},
		{"sk-live-secret-9999", "sk-l…9999"},
		{"密码钥匙测试令牌九", "密码…牌九"},
	}
	for _, tc := range cases {
		if got := maskSecretValue(tc.in); got != tc.want {
			t.Errorf("maskSecretValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEnvVarValidationInWizardAndBootstrap(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"FOO=BAR", "BAD KEY", "123BAD", "FOO\nBAR", "bad-dash"} {
		if _, err := RenderModelMarkdown(ModelDraft{
			LocalName: "m",
			Provider:  config.ProviderOpenAI,
			ModelID:   "gpt-5",
			EnvVar:    bad,
		}); err == nil {
			t.Fatalf("RenderModelMarkdown should reject invalid env var %q", bad)
		}
		if err := UpsertDotEnv(filepath.Join(root, ".env"), bad, "secret"); err == nil {
			t.Fatalf("UpsertDotEnv should reject invalid env key %q", bad)
		}
	}

	wiz := newModelWizard(context.Background(), root, nil, nil, "")
	wiz.osLookupEnv = func(string) (string, bool) { return "", false }
	wiz.step = stepCredentials
	wiz.credFocus = 0
	wiz.localNameInput.SetValue("m1")
	wiz.modelIDInput.SetValue("gpt-5")
	wiz.envVarInput.SetValue("BAD=KEY")

	view := wiz.View().Content
	if !strings.Contains(view, "invalid name") {
		t.Fatalf("expected live invalid env var warning in wizard view:\n%s", view)
	}
	wiz.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if wiz.completed || wiz.credFocus != 0 || !strings.Contains(wiz.errMsg, "[A-Za-z_][A-Za-z0-9_]*") {
		t.Fatalf("expected Enter on invalid env var to stay on field 0 with errMsg, completed=%v focus=%d err=%q",
			wiz.completed, wiz.credFocus, wiz.errMsg)
	}
}

func TestSetupREPLAndTUIControllerCommands(t *testing.T) {
	root := t.TempDir()
	if _, err := BootstrapRoot(root); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "API_TOK=http-secret-123456\n")
	write("models/m1.md", "---\nprovider: openai\nmodel: gpt-5\ndefault: true\n---\n")
	write("skills/helper/SKILL.md", "---\nname: helper\ndescription: Helper skill\n---\nRun helper.\n")
	write("mcp_servers/calc.md", "---\ntransport: streamable-http\nurl: https://mcp.example.com/mcp\n---\n")
	write("channels/api.md", "---\ntype: http\ndm_approval: auto\ngroup_approval: readonly\npath_prefix: /channels/api\nauth_token: ${API_TOK}\n---\nBe brief.\n")

	reg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	st := &setupState{
		opts: Options{
			RootDir:      root,
			Stdin:        strings.NewReader(""),
			Stdout:       &out,
			Stderr:       &errBuf,
			ApprovalMode: tools.ApprovalReadOnly,
			Version:      "test",
		},
		rootDir:          root,
		model:            reg.Models["m1"],
		setupSkill:       EmbeddedSetupSkill(),
		bootResult:       &BootstrapResult{PopulatedPlaceholders: true, CreatedFiles: []string{"agents/default.md"}},
		savedModel:       "./models/m1.md",
		savedEnvNote:     "using existing `OPENAI_API_KEY`",
		envShadowWarning: "OS env overrides ./.env",
	}

	// Plain-mode slash commands (including /channels, /check with channel count, tab separation)
	for _, cmd := range []string{"/help", "/check", "/models", "/agents", "/skills", "/mcp", "/channels", "/channels\t", "/usage", "/clear"} {
		out.Reset()
		quit, herr := st.handleSlashCommand(context.Background(), cmd)
		if herr != nil || quit {
			t.Fatalf("handleSlashCommand(%q) failed: quit=%v err=%v", cmd, quit, herr)
		}
		got := out.String()
		switch cmd {
		case "/help":
			if !strings.Contains(got, "/channels") || !strings.Contains(got, "./channels") {
				t.Fatalf("setup /help missing channels:\n%s", got)
			}
		case "/check":
			if !strings.Contains(got, "1 channel(s)") || !strings.Contains(got, "Status: OK") {
				t.Fatalf("setup /check missing channel count or OK:\n%s", got)
			}
		case "/channels", "/channels\t":
			if !strings.Contains(got, "api") || !strings.Contains(got, "auto/readonly") || !strings.Contains(got, "default (default)") {
				t.Fatalf("setup /channels unexpected output:\n%s", got)
			}
		}
	}
	if quit, herr := st.handleSlashCommand(context.Background(), "/exit"); herr != nil || !quit {
		t.Fatalf("expected /exit to quit cleanly, quit=%v err=%v", quit, herr)
	}
	if _, herr := st.handleSlashCommand(context.Background(), "/unknown"); herr == nil {
		t.Fatalf("expected error for unknown setup command")
	}

	// TUI controller coverage
	ctrl := &setupTUIController{st: st}
	if s := ctrl.Status(); s.Mode != "setup" || s.Model != "m1" {
		t.Fatalf("unexpected setupTUIController.Status: %+v", s)
	}
	if ctrl.HistoryFile() != "" || ctrl.CompleteArg("/check", "") != nil {
		t.Fatalf("unexpected HistoryFile/CompleteArg defaults")
	}
	hasChCmd := false
	for _, sc := range ctrl.Commands() {
		if sc.Name == "/channels" {
			hasChCmd = true
		}
	}
	if !hasChCmd {
		t.Fatalf("expected /channels in setupSlashCommands")
	}
	initBlocks := ctrl.InitialBlocks()
	if len(initBlocks) < 3 {
		t.Fatalf("expected workspace, shadow warning, and check blocks, got %d", len(initBlocks))
	}

	for _, cmd := range []string{"/help", "/check", "/models", "/agents", "/skills", "/mcp", "/channels", "/usage", "/clear"} {
		res := ctrl.HandleCommand(context.Background(), cmd)
		if res.IsError {
			t.Fatalf("TUI HandleCommand(%q) returned error: %s", cmd, res.Output)
		}
		if cmd == "/check" && (!res.IsSuccess || !strings.Contains(res.Output, "1 channel(s)")) {
			t.Fatalf("TUI /check unexpected: %+v", res)
		}
		if cmd == "/channels" && (!strings.Contains(res.Output, "api") || !strings.Contains(res.Output, "auto/readonly")) {
			t.Fatalf("TUI /channels unexpected:\n%s", res.Output)
		}
	}

	// Introduce a diagnostic and verify TUI /check preserves discovered summary alongside BlockDiagnostics, and /fix triggers turn.
	write("channels/broken.md", "---\ntype: bogus\n---\n")
	chkRes := ctrl.HandleCommand(context.Background(), "/check")
	if !strings.Contains(chkRes.Output, "2 channel(s)") || len(chkRes.Blocks) != 1 {
		t.Fatalf("expected TUI /check with errors to preserve discovered summary and return diag block, got %+v", chkRes)
	}
	fixRes := ctrl.HandleCommand(context.Background(), "/fix\tplease fix channel")
	if !strings.Contains(fixRes.TriggerTurn, "bogus") || !strings.Contains(fixRes.DisplayPrompt, "please fix channel") {
		t.Fatalf("expected TUI /fix to build turn prompt, got %+v", fixRes)
	}
	if exitRes := ctrl.HandleCommand(context.Background(), "/exit"); !exitRes.Quit {
		t.Fatalf("expected TUI /exit Quit=true")
	}
	if badRes := ctrl.HandleCommand(context.Background(), "/nope"); !badRes.IsError {
		t.Fatalf("expected TUI unknown command IsError=true")
	}
}

func TestEmbeddedSetupSkillContent(t *testing.T) {
	sk := EmbeddedSetupSkill()
	if sk.Name != "weft-setup-guide" || sk.Body == "" {
		t.Fatalf("unexpected embedded setup skill: %+v", sk)
	}
	for _, mustContain := range []string{
		"bot_id",
		"ws_url",
		"webhook_path",
		"verify_token",
		"encrypt_key",
		"WEFT_LISTEN",
		"channel__*",
		"weft env set",
		"/healthz",
		"./channels/*.md",
	} {
		if !strings.Contains(sk.Body, mustContain) {
			t.Fatalf("weft_setup_skill.md missing expected guidance %q", mustContain)
		}
	}
	for _, stale := range []string{"corp_id", "agent_id", "encoding_aes_key", "callback_token"} {
		if strings.Contains(sk.Body, stale) {
			t.Fatalf("weft_setup_skill.md contains stale legacy WeCom field %q", stale)
		}
	}
}
