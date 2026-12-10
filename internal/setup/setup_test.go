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
		for _, want := range []string{"ghcr.io/yankeguo/weft:latest AS weft", "COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft", "COPY mcp_servers/ ./mcp_servers/", `ENTRYPOINT ["/usr/local/bin/weft"]`} {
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
