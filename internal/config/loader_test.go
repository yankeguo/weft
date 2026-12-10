package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadLayeredAndValidate(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "work")

	// Global ~/.weft layer
	writeFile(t, filepath.Join(home, ".weft", "SYSTEM.md"), "Global system prompt")
	writeFile(t, filepath.Join(home, ".weft", ".env"), "GLOBAL_KEY=from-global\nSHARED_KEY=from-global\n")
	writeFile(t, filepath.Join(home, ".weft", "models", "shared.md"), `---
provider: openai
model: gpt-4o
api_key: ${SHARED_KEY}
vision: false
thinking: low
---
Global shared model prompt
`)
	writeFile(t, filepath.Join(home, ".weft", "models", "global-only.md"), `---
provider: gemini
api_key: ${GLOBAL_KEY}
vision: true
---
`)

	// Project ./.weft layer overrides shared model
	writeFile(t, filepath.Join(work, ".weft", "models", "shared.md"), `---
provider: anthropic
model: claude-sonnet-4-6
api_key: ${SHARED_KEY}
vision: true
thinking:
  effort: high
  budget_tokens: 4000
max_tokens: 16384
extra_body:
  foo: bar
---
Project hidden override prompt
`)

	// Workspace root layer (highest precedence)
	writeFile(t, filepath.Join(work, ".env"), "SHARED_KEY=from-work\n")
	writeFile(t, filepath.Join(work, "SYSTEM.md"), "Workspace system prompt")
	writeFile(t, filepath.Join(work, "AGENTS.md"), "Repo AGENTS instructions")
	writeFile(t, filepath.Join(work, "models", "openai", "gpt-5.md"), `---
provider: openai-responses
model: gpt-5
api_key: ${MISSING_KEY}
vision: true
thinking: xhigh
---
Nested model body
`)
	writeFile(t, filepath.Join(work, "agents", "coder.md"), `---
description: Coding specialist
model: shared
tools:
  - read_file
  - write_file
disallowed_tools:
  - write_file
skills:
  - demo-skill
subagents:
  - reviewer
max_turns: 20
---
You are a coder.
`)
	writeFile(t, filepath.Join(work, "agents", "reviewer.md"), `---
description: Reviewer
---
Review carefully.
`)
	writeFile(t, filepath.Join(work, "skills", "demo-skill", "SKILL.md"), `---
name: demo-skill
description: Demo skill instructions
allowed-tools:
  - read_file
---
Follow these steps.
`)
	writeFile(t, filepath.Join(work, "skills", "demo-skill", "scripts", "run.sh"), "#!/bin/sh\necho hi\n")

	reg, err := Load(LoadOptions{
		WorkDir: work,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// Verify layered override on "shared" model
	shared, ok := reg.Models["shared"]
	if !ok {
		t.Fatalf("missing model shared")
	}
	if shared.Provider != ProviderAnthropic || shared.APIKey != "from-work" || !shared.Vision {
		t.Fatalf("unexpected shared model: %+v", shared)
	}
	if !shared.Thinking.Enabled || shared.Thinking.Effort != EffortHigh || shared.Thinking.BudgetTokens != 4000 {
		t.Fatalf("unexpected thinking config: %+v", shared.Thinking)
	}
	if shared.SystemPrompt != "Project hidden override prompt" {
		t.Fatalf("unexpected model body: %q", shared.SystemPrompt)
	}

	// Verify nested model name
	nested, ok := reg.Models["openai/gpt-5"]
	if !ok {
		t.Fatalf("missing nested model openai/gpt-5; got %v", reg.ModelNames())
	}
	if !slices.Equal(nested.MissingEnvVars, []string{"MISSING_KEY"}) {
		t.Fatalf("MissingEnvVars = %v, want [MISSING_KEY]", nested.MissingEnvVars)
	}
	if !nested.Thinking.Enabled || nested.Thinking.Effort != EffortXHigh {
		t.Fatalf("nested thinking = %+v", nested.Thinking)
	}

	// Verify global-only model inherited
	if _, ok := reg.Models["global-only"]; !ok {
		t.Fatalf("missing global-only model")
	}

	// Verify SYSTEM.md layering + AGENTS.md
	if len(reg.SystemPrompts) != 2 {
		t.Fatalf("expected 2 SYSTEM.md layers, got %d", len(reg.SystemPrompts))
	}
	if reg.AgentsMD == nil || reg.AgentsMD.Content != "Repo AGENTS instructions" {
		t.Fatalf("unexpected AGENTS.md: %+v", reg.AgentsMD)
	}

	// Verify agent permissions
	coder := reg.Agents["coder"]
	if !coder.AllowsTool("read_file") || coder.AllowsTool("write_file") || coder.AllowsTool("bash") {
		t.Fatalf("unexpected coder tool permissions")
	}
	if !coder.AllowsSkill("demo-skill") || coder.AllowsSkill("other") {
		t.Fatalf("unexpected coder skill permissions")
	}
	if !coder.AllowsSubagent("reviewer") || coder.AllowsSubagent("coder") {
		t.Fatalf("unexpected coder subagent permissions")
	}

	// Verify skill discovery and companion files
	sk, ok := reg.Skills["demo-skill"]
	if !ok {
		t.Fatalf("missing demo-skill")
	}
	if !slices.Equal(sk.Files, []string{"scripts/run.sh"}) {
		t.Fatalf("skill files = %v, want [scripts/run.sh]", sk.Files)
	}

	// Verify DataDir resolved to work (because work/models exists)
	if reg.DataDir != work {
		t.Fatalf("DataDir = %q, want %q", reg.DataDir, work)
	}

	// Verify validation detects missing env var as warning, no errors
	diags := reg.Validate()
	if HasErrors(diags) {
		t.Fatalf("unexpected validation errors: %v", diags)
	}
	if len(diags) != 1 || diags[0].Severity != "warning" {
		t.Fatalf("expected 1 warning diagnostic, got %v", diags)
	}
}

func TestInitWorkspace(t *testing.T) {
	dir := t.TempDir()
	created, err := InitWorkspace(dir)
	if err != nil {
		t.Fatalf("InitWorkspace failed: %v", err)
	}
	if len(created) == 0 {
		t.Fatalf("expected created files")
	}
	// Running a second time should be idempotent (create 0 files)
	created2, err := InitWorkspace(dir)
	if err != nil {
		t.Fatalf("second InitWorkspace failed: %v", err)
	}
	if len(created2) != 0 {
		t.Fatalf("expected idempotent init, got %v", created2)
	}

	reg, err := Load(LoadOptions{ConfigDir: dir, WorkDir: dir})
	if err != nil {
		t.Fatalf("Load scaffolded workspace failed: %v", err)
	}
	if HasErrors(reg.Validate()) {
		t.Fatalf("scaffolded workspace has validation errors: %v", reg.Validate())
	}
	if len(reg.Models) != 4 || len(reg.Agents) != 2 || len(reg.Skills) != 1 {
		t.Fatalf("unexpected counts: models=%d agents=%d skills=%d", len(reg.Models), len(reg.Agents), len(reg.Skills))
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
