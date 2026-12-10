package setup

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"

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

// placeholderTemplates populates an empty weft root with minimal starter files —
// intentionally keeping ./models/ and ./skills/ empty for guided setup and on-demand authoring.
var placeholderTemplates = []placeholderFile{
	{
		relPath: ".gitignore",
		content: `.env
data/
bin/
`,
	},
	{
		relPath: ".dockerignore",
		content: `.git
.gitignore
.dockerignore
.env
.env.*
.DS_Store
data/
bin/
Dockerfile
`,
	},
	{
		relPath: "Dockerfile",
		content: `# syntax=docker/dockerfile:1

# Pull the zero-dependency static weft binary from the lightweight official image.
# Pin a release tag (e.g. ghcr.io/yankeguo/weft:1.0.0) for reproducible builds.
FROM ghcr.io/yankeguo/weft:latest AS weft

# Choose any base image containing the runtime tools your agents need
# (e.g. ubuntu:26.04, debian:trixie-slim, python:3.15-slim, node:26-slim).
FROM ubuntu:26.04

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    git \
    jq \
    python3 \
 && rm -rf /var/lib/apt/lists/*

# Copy the static weft binary (works on both glibc and musl images).
COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft

WORKDIR /weft

# Bake filesystem configuration into the image.
# Local secrets (.env) and runtime state (data/) are excluded via .dockerignore;
# pass API keys at runtime with -e and mount a persistent volume at /weft/data.
COPY models/ ./models/
COPY agents/ ./agents/
COPY skills/ ./skills/
COPY mcp_servers/ ./mcp_servers/
COPY channels/ ./channels/

VOLUME ["/weft/data"]

# Linux multi-UID user isolation activates automatically when running as UID 0;
# uncomment to enforce fail-fast strict isolation in production:
# ENV WEFT_ISOLATION=strict

# Explicitly allow specific service env vars (exact names or globs) into user bash commands
# for skills that need external API credentials (LLM keys & WEFT_* remain blocked):
# ENV WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*

# For 'weft serve' daemon deployments (IM/HTTP channels & /healthz health check):
# ENV WEFT_LISTEN=:8080
# EXPOSE 8080
# CMD ["serve"]

ENTRYPOINT ["/usr/local/bin/weft"]
`,
	},
	{
		relPath: "agents/default.md",
		content: `---
default: true
description: General-purpose assistant with workspace tools.
tools:
  - "*"
skills:
  - "*"
max_turns: 50
---
You are the default assistant.

Guidelines:
- Prefer reading existing files and verifying facts before making claims.
- Keep edits minimal, clean, and well-tested.
- When a relevant skill is listed in <available_skills>, call load_skill before applying it.
`,
	},
}

// BootstrapResult reports what BootstrapRoot created.
type BootstrapResult struct {
	CreatedDirs           []string
	CreatedFiles          []string
	PopulatedPlaceholders bool
}

// BootstrapRoot ensures models/, agents/, skills/, mcp_servers/, and channels/ directories exist in rootDir.
// If all config directories are empty, it populates starter placeholders
// everywhere EXCEPT ./models/, ./skills/, ./mcp_servers/, and ./channels/.
func BootstrapRoot(rootDir string) (*BootstrapResult, error) {
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("create root dir: %w", err)
	}

	res := &BootstrapResult{}
	requiredDirs := []string{"models", "agents", "skills", "mcp_servers", "channels"}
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
	for _, d := range []string{"models", "agents", "skills", "mcp_servers", "channels"} {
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
		if !isValidEnvVarName(envVar) {
			return "", fmt.Errorf("invalid env variable name %q (must match [A-Za-z_][A-Za-z0-9_]*)", envVar)
		}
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

// WriteModelDraft writes ./models/<LocalName>.md and optionally upserts APIKeyValue
// into ./.env (0600) without putting secrets into .md.
func WriteModelDraft(rootDir string, d ModelDraft) (string, error) {
	name := strings.TrimSpace(d.LocalName)
	name = strings.TrimSuffix(name, ".md")
	name = strings.Trim(filepath.ToSlash(name), "/")
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "\\\x00") {
		return "", fmt.Errorf("invalid model file name %q", d.LocalName)
	}

	content, err := RenderModelMarkdown(d)
	if err != nil {
		return "", err
	}

	modelsDir := filepath.Join(rootDir, "models")
	target := filepath.Join(modelsDir, filepath.FromSlash(name)+".md")
	rel, err := filepath.Rel(modelsDir, target)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid model file name %q", d.LocalName)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := atomicWriteFile(target, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", target, err)
	}

	if envVar := strings.TrimSpace(d.EnvVar); envVar != "" {
		if val := strings.TrimSpace(d.APIKeyValue); val != "" {
			if err := UpsertDotEnv(filepath.Join(rootDir, ".env"), envVar, val); err != nil {
				return target, fmt.Errorf("update .env: %w", err)
			}
		}
	}

	return target, nil
}

// isValidEnvVarName checks whether key is a valid POSIX environment variable name ([A-Za-z_][A-Za-z0-9_]*).
func isValidEnvVarName(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isLetterOrUnderscore := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetterOrUnderscore {
				return false
			}
		} else if !isLetterOrUnderscore && !isDigit {
			return false
		}
	}
	return true
}

// UpsertDotEnv inserts or updates KEY=VALUE in a .env file while preserving comments and other keys.
func UpsertDotEnv(path, key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("env key must not be empty")
	}
	if !isValidEnvVarName(key) {
		return fmt.Errorf("invalid env key %q (must match [A-Za-z_][A-Za-z0-9_]*)", key)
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
		rawText := strings.TrimPrefix(string(existing), "\xef\xbb\xbf")
		rawLines := strings.Split(strings.ReplaceAll(rawText, "\r\n", "\n"), "\n")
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
	return atomicWriteFile(path, []byte(out), 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".weft-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func formatEnvValue(v string) string {
	if strings.ContainsAny(v, " \t#\"'\r\n\\") {
		escaped := strings.ReplaceAll(v, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		escaped = strings.ReplaceAll(escaped, "\r", `\r`)
		escaped = strings.ReplaceAll(escaped, "\n", `\n`)
		return `"` + escaped + `"`
	}
	return v
}
