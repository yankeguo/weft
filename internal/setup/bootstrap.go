package setup

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/frontmatter"
)

//go:embed weft_setup_skill.md
var embeddedSetupSkillRaw []byte

// EmbeddedSetupSkill parses and returns the built-in weft configuration guide skill.
func EmbeddedSetupSkill() *config.SkillConfig {
	type fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	meta, body, _, _ := frontmatter.Decode[fm](embeddedSetupSkillRaw)
	name := strings.TrimSpace(meta.Name)
	if name == "" {
		name = "weft-setup-guide"
	}
	return &config.SkillConfig{
		Name:        name,
		Description: strings.TrimSpace(meta.Description),
		BaseDir:     "(embedded)",
		FilePath:    "embedded://weft_setup_skill.md",
		Body:        strings.TrimSpace(body),
	}
}

type placeholderFile struct {
	relPath string
	content string
}

// placeholderTemplates populates an empty weft root with starter files —
// intentionally omitting ./models/ so the interactive models.dev wizard configures the first default model.
var placeholderTemplates = []placeholderFile{
	{
		relPath: "AGENTS.md",
		content: `You are weft, an AI assistant configured via the local filesystem.

Guidelines:
- Prefer reading existing files and verifying facts before making claims.
- Keep edits minimal, clean, and well-tested.
- When a relevant skill is listed in <available_skills>, call load_skill before applying it.
`,
	},
	{
		relPath: ".env.example",
		content: `# Copy to .env for local testing (or pass as container environment variables).
`,
	},
	{
		relPath: ".gitignore",
		content: `.env
data/
bin/
`,
	},
	{
		relPath: "agents/default.md",
		content: `---
default: true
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

// BootstrapResult reports what BootstrapRoot created.
type BootstrapResult struct {
	CreatedDirs           []string
	CreatedFiles          []string
	PopulatedPlaceholders bool
}

// BootstrapRoot ensures models/, agents/, and skills/ directories exist in rootDir.
// If all config directories and AGENTS.md are empty, it populates starter placeholders
// everywhere EXCEPT ./models/ (which stays empty for the models.dev setup wizard).
func BootstrapRoot(rootDir string) (*BootstrapResult, error) {
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("create root dir: %w", err)
	}

	res := &BootstrapResult{}
	requiredDirs := []string{"models", "agents", "skills"}
	for _, d := range requiredDirs {
		full := filepath.Join(rootDir, d)
		if _, err := os.Stat(full); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(full, 0o755); err != nil {
				return nil, fmt.Errorf("create %s: %w", d, err)
			}
			res.CreatedDirs = append(res.CreatedDirs, d)
		}
	}

	if !isAllEmpty(rootDir) {
		return res, nil
	}

	res.PopulatedPlaceholders = true
	for _, tpl := range placeholderTemplates {
		full := filepath.Join(rootDir, filepath.FromSlash(tpl.relPath))
		if _, err := os.Stat(full); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(full, []byte(tpl.content), 0o644); err != nil {
			return nil, err
		}
		res.CreatedFiles = append(res.CreatedFiles, tpl.relPath)
	}
	return res, nil
}

func isAllEmpty(rootDir string) bool {
	if info, err := os.Stat(filepath.Join(rootDir, "AGENTS.md")); err == nil && !info.IsDir() {
		return false
	}
	for _, d := range []string{"models", "agents", "skills"} {
		if !isDirEmpty(filepath.Join(rootDir, d)) {
			return false
		}
	}
	return true
}

func isDirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			return false
		}
	}
	return true
}

// ModelDraft represents a model configuration being created by the setup wizard.
type ModelDraft struct {
	LocalName      string
	Provider       string // openai | openai-responses | anthropic | gemini
	URL            string
	ModelID        string
	EnvVar         string // e.g. ANTHROPIC_API_KEY
	APIKeyValue    string // optional secret value written to .env (never to .md)
	Default        bool
	Vision         bool
	Tools          bool
	Streaming      bool
	ContextWindow  int
	MaxTokens      int
	ThinkingEffort string // "" / "none" or valid effort
	Body           string
}

// RenderModelMarkdown renders a clean ./models/<name>.md file from ModelDraft.
func RenderModelMarkdown(d ModelDraft) (string, error) {
	type thinkingYAML struct {
		Enabled         bool   `yaml:"enabled"`
		Effort          string `yaml:"effort,omitempty"`
		IncludeThoughts bool   `yaml:"include_thoughts,omitempty"`
	}
	type modelYAML struct {
		Provider      string        `yaml:"provider"`
		URL           string        `yaml:"url,omitempty"`
		Model         string        `yaml:"model"`
		APIKey        string        `yaml:"api_key,omitempty"`
		Default       bool          `yaml:"default,omitempty"`
		Vision        bool          `yaml:"vision"`
		Tools         bool          `yaml:"tools"`
		Streaming     bool          `yaml:"streaming"`
		ContextWindow int           `yaml:"context_window,omitempty"`
		MaxTokens     int           `yaml:"max_tokens,omitempty"`
		Thinking      *thinkingYAML `yaml:"thinking,omitempty"`
	}

	fm := modelYAML{
		Provider:      strings.TrimSpace(d.Provider),
		URL:           strings.TrimRight(strings.TrimSpace(d.URL), "/"),
		Model:         strings.TrimSpace(d.ModelID),
		Default:       d.Default,
		Vision:        d.Vision,
		Tools:         d.Tools,
		Streaming:     d.Streaming,
		ContextWindow: d.ContextWindow,
		MaxTokens:     d.MaxTokens,
	}
	if envVar := strings.TrimSpace(d.EnvVar); envVar != "" {
		fm.APIKey = "${" + envVar + "}"
	}
	eff := strings.ToLower(strings.TrimSpace(d.ThinkingEffort))
	if eff != "" && eff != config.EffortNone {
		fm.Thinking = &thinkingYAML{
			Enabled:         true,
			Effort:          eff,
			IncludeThoughts: true,
		}
	}

	yamlBytes, err := yaml.Marshal(&fm)
	if err != nil {
		return "", fmt.Errorf("marshal model front matter: %w", err)
	}

	var sb strings.Builder
	sb.WriteString("---\n")
	sb.Write(yamlBytes)
	sb.WriteString("---\n")
	if body := strings.TrimSpace(d.Body); body != "" {
		sb.WriteString(body)
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

// WriteModelDraft writes ./models/<LocalName>.md, updates .env.example if needed,
// and optionally upserts APIKeyValue into ./.env (0600) without putting secrets into .md.
func WriteModelDraft(rootDir string, d ModelDraft) (string, error) {
	name := strings.TrimSpace(d.LocalName)
	name = strings.TrimSuffix(name, ".md")
	name = strings.Trim(filepath.ToSlash(name), "/")
	if name == "" || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid model file name %q", d.LocalName)
	}

	content, err := RenderModelMarkdown(d)
	if err != nil {
		return "", err
	}

	target := filepath.Join(rootDir, "models", filepath.FromSlash(name)+".md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", target, err)
	}

	if envVar := strings.TrimSpace(d.EnvVar); envVar != "" {
		_ = ensureEnvExampleKey(filepath.Join(rootDir, ".env.example"), envVar)
		if val := strings.TrimSpace(d.APIKeyValue); val != "" {
			if err := UpsertDotEnv(filepath.Join(rootDir, ".env"), envVar, val); err != nil {
				return target, fmt.Errorf("update .env: %w", err)
			}
		}
	}

	return target, nil
}

// UpsertDotEnv inserts or updates KEY=VALUE in a .env file while preserving comments and other keys.
func UpsertDotEnv(path, key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("env key must not be empty")
	}
	formatted := formatEnvValue(value)
	newLine := key + "=" + formatted

	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var lines []string
	replaced := false
	if len(existing) > 0 {
		rawLines := strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n")
		for _, line := range rawLines {
			trimmed := strings.TrimSpace(line)
			check := trimmed
			if strings.HasPrefix(check, "export ") {
				check = strings.TrimSpace(check[len("export "):])
			}
			if k, _, ok := strings.Cut(check, "="); ok && strings.TrimSpace(k) == key {
				if !replaced {
					lines = append(lines, newLine)
					replaced = true
				}
				continue
			}
			lines = append(lines, line)
		}
	}
	// Trim trailing empty lines before appending if not replaced.
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if !replaced {
		lines = append(lines, newLine)
	}
	out := strings.Join(lines, "\n") + "\n"
	return os.WriteFile(path, []byte(out), 0o600)
}

func ensureEnvExampleKey(path, key string) error {
	existing, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.WriteFile(path, []byte(key+"=\n"), 0o644)
		}
		return err
	}
	for _, line := range strings.Split(string(existing), "\n") {
		if k, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(k) == key {
			return nil
		}
	}
	content := strings.TrimRight(string(existing), "\n") + "\n" + key + "=\n"
	return os.WriteFile(path, []byte(content), 0o644)
}

func formatEnvValue(v string) string {
	if strings.ContainsAny(v, " \t#\"'\n") {
		escaped := strings.ReplaceAll(v, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return v
}
