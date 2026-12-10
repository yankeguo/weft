package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadRootAndValidate(t *testing.T) {
	root := t.TempDir()

	if IsWeftRoot(root) {
		t.Fatalf("empty dir should not be a weft root")
	}

	writeFile(t, filepath.Join(root, ".env"), "SHARED_KEY=from-dotenv\n")
	writeFile(t, filepath.Join(root, "AGENTS.md"), "Root AGENTS instructions")
	writeFile(t, filepath.Join(root, "models", "claude.md"), `---
provider: anthropic
model: claude-sonnet-4-6
api_key: ${SHARED_KEY}
default: true
vision: true
thinking:
  effort: high
  budget_tokens: 4000
max_tokens: 16384
extra_body:
  foo: bar
---
Model specific prompt
`)
	writeFile(t, filepath.Join(root, "models", "openai", "gpt-5.md"), `---
provider: openai-responses
model: gpt-5
api_key: ${MISSING_KEY}
vision: true
thinking: xhigh
---
Nested model body
`)
	writeFile(t, filepath.Join(root, "agents", "coder.md"), `---
default: true
description: Coding specialist
model: claude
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
	writeFile(t, filepath.Join(root, "agents", "reviewer.md"), `---
description: Reviewer
---
Review carefully.
`)
	writeFile(t, filepath.Join(root, "skills", "demo-skill", "SKILL.md"), `---
name: demo-skill
description: Demo skill instructions
---
Follow these steps.
`)
	writeFile(t, filepath.Join(root, "skills", "demo-skill", "scripts", "run.sh"), "#!/bin/sh\necho hi\n")

	if !IsWeftRoot(root) {
		t.Fatalf("expected IsWeftRoot(root) == true")
	}

	reg, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// Verify model front matter & body
	claude, ok := reg.Models["claude"]
	if !ok {
		t.Fatalf("missing model claude")
	}
	if claude.Provider != ProviderAnthropic || claude.APIKey != "from-dotenv" || !claude.Vision || !claude.Default {
		t.Fatalf("unexpected claude model: %+v", claude)
	}
	if !claude.Thinking.Enabled || claude.Thinking.Effort != EffortHigh || claude.Thinking.BudgetTokens != 4000 {
		t.Fatalf("unexpected thinking config: %+v", claude.Thinking)
	}
	if claude.SystemPrompt != "Model specific prompt" {
		t.Fatalf("unexpected model body: %q", claude.SystemPrompt)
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

	// Verify AGENTS.md
	if reg.AgentsMD != "Root AGENTS instructions" {
		t.Fatalf("unexpected AGENTS.md: %q", reg.AgentsMD)
	}

	// Verify default agent resolved from front matter `default: true` (even though named "coder")
	defAg, err := reg.ResolveAgent("")
	if err != nil || defAg.Name != "coder" {
		t.Fatalf("ResolveAgent('') = %+v, %v; want coder", defAg, err)
	}
	if !defAg.AllowsTool("read_file") || defAg.AllowsTool("write_file") || defAg.AllowsTool("bash") {
		t.Fatalf("unexpected coder tool permissions")
	}
	if !defAg.AllowsSkill("demo-skill") || defAg.AllowsSkill("other") {
		t.Fatalf("unexpected coder skill permissions")
	}
	if !defAg.AllowsSubagent("reviewer") || defAg.AllowsSubagent("coder") {
		t.Fatalf("unexpected coder subagent permissions")
	}

	// Verify model binding: explicit agent model vs fallback to default: true model
	boundModel, err := reg.ResolveModel(defAg)
	if err != nil || boundModel.Name != "claude" {
		t.Fatalf("ResolveModel(coder) = %+v, %v; want claude", boundModel, err)
	}
	fallbackModel, err := reg.ResolveModel(reg.Agents["reviewer"])
	if err != nil || fallbackModel.Name != "claude" {
		t.Fatalf("ResolveModel(reviewer) = %+v, %v; want default claude", fallbackModel, err)
	}

	// Verify skill discovery and companion files
	sk, ok := reg.Skills["demo-skill"]
	if !ok {
		t.Fatalf("missing demo-skill")
	}
	if !slices.Equal(sk.Files, []string{"scripts/run.sh"}) {
		t.Fatalf("skill files = %v, want [scripts/run.sh]", sk.Files)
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
	if !slices.Contains(created, "AGENTS.md") {
		t.Fatalf("expected AGENTS.md in starter templates, got %v", created)
	}

	// Running a second time should be idempotent (create 0 files)
	created2, err := InitWorkspace(dir)
	if err != nil {
		t.Fatalf("second InitWorkspace failed: %v", err)
	}
	if len(created2) != 0 {
		t.Fatalf("expected idempotent init, got %v", created2)
	}

	reg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load scaffolded workspace failed: %v", err)
	}
	if HasErrors(reg.Validate()) {
		t.Fatalf("scaffolded workspace has validation errors: %v", reg.Validate())
	}
	if len(reg.Models) != 4 || len(reg.Agents) != 2 || len(reg.Skills) != 1 {
		t.Fatalf("unexpected counts: models=%d agents=%d skills=%d", len(reg.Models), len(reg.Agents), len(reg.Skills))
	}
	if reg.DefaultModelName() != "claude-sonnet" || reg.DefaultAgentName() != "default" {
		t.Fatalf("defaults: model=%q agent=%q", reg.DefaultModelName(), reg.DefaultAgentName())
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
