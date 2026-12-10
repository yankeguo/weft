package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type templateFile struct {
	relPath string
	content string
}

var starterTemplates = []templateFile{
	{
		relPath: "weft.yaml",
		content: `# Optional workspace defaults for weft.
default_model: claude-sonnet
default_agent: default
approval: ask # ask | auto | readonly
`,
	},
	{
		relPath: "SYSTEM.md",
		content: `You are weft, a helpful AI assistant configured via the local filesystem.

Guidelines:
- Prefer reading existing files and verifying facts before making claims.
- Keep edits minimal, clean, and well-tested.
- When a relevant skill is listed in <available_skills>, call load_skill before applying it.
`,
	},
	{
		relPath: ".env.example",
		content: `# Copy to .env and fill in the keys for the models you plan to use.
OPENAI_API_KEY=
ANTHROPIC_API_KEY=
GEMINI_API_KEY=
`,
	},
	{
		relPath: ".gitignore",
		content: `.env
users/
bin/
`,
	},
	{
		relPath: "models/claude-sonnet.md",
		content: `---
provider: anthropic
url: https://api.anthropic.com
model: claude-sonnet-4-6
api_key: ${ANTHROPIC_API_KEY}
default: true
vision: true
tools: true
streaming: true
context_window: 200000
max_tokens: 16384
thinking:
  enabled: true
  effort: medium
  include_thoughts: true
---
Be concise, direct, and pragmatic in your engineering explanations.
`,
	},
	{
		relPath: "models/gpt-5.md",
		content: `---
provider: openai
url: https://api.openai.com/v1
model: gpt-5
api_key: ${OPENAI_API_KEY}
vision: true
tools: true
streaming: true
context_window: 200000
max_tokens: 16384
thinking:
  enabled: true
  effort: medium
---
`,
	},
	{
		relPath: "models/gpt-5-responses.md",
		content: `---
provider: openai-responses
url: https://api.openai.com/v1
model: gpt-5
api_key: ${OPENAI_API_KEY}
vision: true
tools: true
streaming: true
context_window: 200000
max_tokens: 16384
thinking:
  enabled: true
  effort: high
  include_thoughts: true
---
`,
	},
	{
		relPath: "models/gemini-pro.md",
		content: `---
provider: gemini
url: https://generativelanguage.googleapis.com/v1beta
model: gemini-2.5-pro
api_key: ${GEMINI_API_KEY}
vision: true
tools: true
streaming: true
context_window: 1000000
max_tokens: 8192
thinking:
  enabled: true
  effort: medium
  include_thoughts: true
---
`,
	},
	{
		relPath: "agents/default.md",
		content: `---
description: General-purpose engineering assistant with full workspace tools.
tools:
  - "*"
skills:
  - "*"
subagents:
  - reviewer
max_turns: 50
---
You are the default general-purpose assistant. Use local tools thoughtfully and delegate focused code reviews to the reviewer subagent when helpful.
`,
	},
	{
		relPath: "agents/reviewer.md",
		content: `---
description: Read-only code reviewer focusing on correctness, edge cases, and maintainability.
thinking: high
tools:
  - read_file
  - glob
  - grep
  - load_skill
disallowed_tools:
  - write_file
  - edit_file
  - bash
skills:
  - "*"
max_turns: 25
---
You are a meticulous, read-only code reviewer. Inspect the relevant code thoroughly and report concrete bugs, security risks, and maintainability concerns with exact file paths and line numbers.
`,
	},
	{
		relPath: "skills/code-review/SKILL.md",
		content: `---
name: code-review
description: Structured checklist for reviewing code changes for correctness, edge cases, concurrency safety, and tests.
allowed-tools:
  - read_file
  - glob
  - grep
  - bash
---
# Code Review Checklist

When reviewing code changes:
1. Check correctness and boundary conditions (nil/empty inputs, error paths, resource cleanup).
2. Check concurrency and data-race safety (shared maps, goroutine leaks, context cancellation).
3. Check security boundaries (path traversal, command injection, secret leakage).
4. Verify tests cover happy paths and failure modes.
5. Group findings by severity: Critical, Major, Minor.
`,
	},
}

// InitWorkspace scaffolds starter configuration files into dir without overwriting existing files.
// It returns the list of newly created relative file paths.
func InitWorkspace(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create directory %s: %w", dir, err)
	}
	var created []string
	for _, tpl := range starterTemplates {
		fullPath := filepath.Join(dir, filepath.FromSlash(tpl.relPath))
		if _, err := os.Stat(fullPath); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return created, err
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return created, err
		}
		if err := os.WriteFile(fullPath, []byte(tpl.content), 0o644); err != nil {
			return created, err
		}
		created = append(created, tpl.relPath)
	}
	return created, nil
}
