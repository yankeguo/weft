package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/frontmatter"
)

// IsWeftRoot reports whether dir looks like a weft root directory
// (containing at least one of ./models, ./agents, ./skills, or ./AGENTS.md).
func IsWeftRoot(dir string) bool {
	if dirExists(filepath.Join(dir, "models")) ||
		dirExists(filepath.Join(dir, "agents")) ||
		dirExists(filepath.Join(dir, "skills")) {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err == nil && !info.IsDir() {
		return true
	}
	return false
}

// Load discovers and parses all filesystem configurations from rootDir (defaulting to os.Getwd()).
func Load(rootDir string) (*Registry, error) {
	if strings.TrimSpace(rootDir) == "" {
		var err error
		rootDir, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("get working directory: %w", err)
		}
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root directory: %w", err)
	}

	reg := &Registry{
		RootDir: absRoot,
		Models:  make(map[string]*ModelConfig),
		Agents:  make(map[string]*AgentConfig),
		Skills:  make(map[string]*SkillConfig),
	}

	// Load optional .env in rootDir (isolated from os.Environ).
	envMap, err := dotenv.LoadFile(filepath.Join(absRoot, ".env"))
	if err != nil {
		reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
			Severity: "error",
			File:     filepath.Join(absRoot, ".env"),
			Message:  fmt.Sprintf("failed to load .env: %v", err),
		})
		envMap = map[string]string{}
	}
	lookup := dotenv.Lookup(envMap)

	// Load optional AGENTS.md from rootDir.
	agentsMDPath := filepath.Join(absRoot, "AGENTS.md")
	if content, ok := readOptionalText(agentsMDPath); ok && strings.TrimSpace(content) != "" {
		reg.AgentsMD = strings.TrimSpace(content)
		reg.AgentsMDPath = agentsMDPath
	}

	loadModelsDir(reg, filepath.Join(absRoot, "models"), lookup)
	loadAgentsDir(reg, filepath.Join(absRoot, "agents"))
	loadSkillsDir(reg, filepath.Join(absRoot, "skills"))

	return reg, nil
}

type rawModelFrontMatter struct {
	Provider      string              `yaml:"provider"`
	Protocol      string              `yaml:"protocol"`
	URL           string              `yaml:"url"`
	BaseURL       string              `yaml:"base_url"`
	Model         string              `yaml:"model"`
	APIKey        string              `yaml:"api_key"`
	Headers       map[string]string   `yaml:"headers"`
	Timeout       string              `yaml:"timeout"`
	Default       bool                `yaml:"default"`
	Vision        *bool               `yaml:"vision"`
	Images        *bool               `yaml:"images"`
	Tools         *bool               `yaml:"tools"`
	Streaming     *bool               `yaml:"streaming"`
	Capabilities  *CapabilitiesConfig `yaml:"capabilities"`
	ContextWindow int                 `yaml:"context_window"`
	MaxTokens     int                 `yaml:"max_tokens"`
	Thinking      ThinkingConfig      `yaml:"thinking"`
	ReasoningEff  string              `yaml:"reasoning_effort"`
	Temperature   *float64            `yaml:"temperature"`
	TopP          *float64            `yaml:"top_p"`
	Stop          []string            `yaml:"stop"`
	ExtraBody     map[string]any      `yaml:"extra_body"`
}

func loadModelsDir(reg *Registry, dir string, lookup func(string) (string, bool)) {
	if !dirExists(dir) {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != dir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		name := strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))

		raw, err := os.ReadFile(path)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}

		fm, body, hasFM, err := frontmatter.Decode[rawModelFrontMatter](raw)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if !hasFM {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: "model file is missing YAML front matter"})
			return nil
		}

		provider := strings.ToLower(strings.TrimSpace(fm.Provider))
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(fm.Protocol))
		}
		rawURL := strings.TrimSpace(fm.URL)
		if rawURL == "" {
			rawURL = strings.TrimSpace(fm.BaseURL)
		}

		var missing []string
		urlExpanded, m1 := dotenv.Expand(rawURL, lookup)
		missing = append(missing, m1...)
		apiKeyExpanded, m2 := dotenv.Expand(strings.TrimSpace(fm.APIKey), lookup)
		missing = append(missing, m2...)

		headers := make(map[string]string, len(fm.Headers))
		for k, v := range fm.Headers {
			ev, mh := dotenv.Expand(v, lookup)
			missing = append(missing, mh...)
			headers[k] = ev
		}

		var timeout time.Duration
		if strings.TrimSpace(fm.Timeout) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(fm.Timeout))
			if err != nil {
				reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
					Severity: "error",
					File:     path,
					Message:  fmt.Sprintf("invalid timeout %q: %v", fm.Timeout, err),
				})
			} else {
				timeout = d
			}
		}

		vision := false
		if fm.Capabilities != nil {
			if fm.Capabilities.Vision != nil {
				vision = *fm.Capabilities.Vision
			} else if fm.Capabilities.Images != nil {
				vision = *fm.Capabilities.Images
			}
		}
		if fm.Vision != nil {
			vision = *fm.Vision
		} else if fm.Images != nil {
			vision = *fm.Images
		}

		toolsEnabled := true
		if fm.Capabilities != nil && fm.Capabilities.Tools != nil {
			toolsEnabled = *fm.Capabilities.Tools
		}
		if fm.Tools != nil {
			toolsEnabled = *fm.Tools
		}

		streamingEnabled := true
		if fm.Capabilities != nil && fm.Capabilities.Streaming != nil {
			streamingEnabled = *fm.Capabilities.Streaming
		}
		if fm.Streaming != nil {
			streamingEnabled = *fm.Streaming
		}

		thinking := fm.Thinking
		if !thinking.Explicit && strings.TrimSpace(fm.ReasoningEff) != "" {
			eff := strings.ToLower(strings.TrimSpace(fm.ReasoningEff))
			if !IsValidEffort(eff) {
				reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
					Severity: "error",
					File:     path,
					Message:  fmt.Sprintf("invalid reasoning_effort %q", fm.ReasoningEff),
				})
			} else {
				thinking = ThinkingConfig{
					Enabled:  eff != EffortNone,
					Effort:   eff,
					Explicit: true,
				}
			}
		}

		reg.Models[name] = &ModelConfig{
			Name:           name,
			SourcePath:     path,
			Provider:       provider,
			URL:            urlExpanded,
			Model:          strings.TrimSpace(fm.Model),
			APIKey:         apiKeyExpanded,
			RawAPIKey:      strings.TrimSpace(fm.APIKey),
			MissingEnvVars: dedupeStrings(missing),
			Headers:        headers,
			Timeout:        timeout,
			Default:        fm.Default,
			Vision:         vision,
			Tools:          toolsEnabled,
			Streaming:      streamingEnabled,
			ContextWindow:  fm.ContextWindow,
			MaxTokens:      fm.MaxTokens,
			Thinking:       thinking,
			Temperature:    fm.Temperature,
			TopP:           fm.TopP,
			Stop:           fm.Stop,
			ExtraBody:      fm.ExtraBody,
			SystemPrompt:   strings.TrimSpace(body),
		}
		return nil
	})
}

type rawAgentFrontMatter struct {
	Description     string          `yaml:"description"`
	Default         bool            `yaml:"default"`
	Model           string          `yaml:"model"`
	Thinking        *ThinkingConfig `yaml:"thinking"`
	Tools           []string        `yaml:"tools"`
	DisallowedTools []string        `yaml:"disallowed_tools"`
	Skills          []string        `yaml:"skills"`
	Subagents       []string        `yaml:"subagents"`
	MaxTurns        int             `yaml:"max_turns"`
	Temperature     *float64        `yaml:"temperature"`
}

func loadAgentsDir(reg *Registry, dir string) {
	if !dirExists(dir) {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != dir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		name := strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))

		raw, err := os.ReadFile(path)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		fm, body, _, err := frontmatter.Decode[rawAgentFrontMatter](raw)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}

		reg.Agents[name] = &AgentConfig{
			Name:            name,
			SourcePath:      path,
			Description:     strings.TrimSpace(fm.Description),
			Default:         fm.Default,
			Model:           strings.TrimSpace(fm.Model),
			Thinking:        fm.Thinking,
			Tools:           fm.Tools,
			DisallowedTools: fm.DisallowedTools,
			Skills:          fm.Skills,
			Subagents:       fm.Subagents,
			MaxTurns:        fm.MaxTurns,
			Temperature:     fm.Temperature,
			SystemPrompt:    strings.TrimSpace(body),
		}
		return nil
	})
}

type rawSkillFrontMatter struct {
	Name          string         `yaml:"name"`
	Description   string         `yaml:"description"`
	AllowedTools  []string       `yaml:"allowed-tools"`
	AllowedTools2 []string       `yaml:"allowed_tools"`
	Metadata      map[string]any `yaml:"metadata"`
}

func loadSkillsDir(reg *Registry, dir string) {
	if !dirExists(dir) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: dir, Message: err.Error()})
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		skillDir := filepath.Join(dir, entry.Name())
		skillFile := filepath.Join(skillDir, "SKILL.md")
		raw, err := os.ReadFile(skillFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: skillFile, Message: err.Error()})
			continue
		}

		fm, body, _, err := frontmatter.Decode[rawSkillFrontMatter](raw)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: skillFile, Message: err.Error()})
			continue
		}

		name := strings.TrimSpace(fm.Name)
		if name == "" {
			name = entry.Name()
		}
		allowedTools := fm.AllowedTools
		if len(allowedTools) == 0 {
			allowedTools = fm.AllowedTools2
		}

		files := listCompanionFiles(skillDir)
		reg.Skills[name] = &SkillConfig{
			Name:         name,
			Description:  strings.TrimSpace(fm.Description),
			AllowedTools: allowedTools,
			Metadata:     fm.Metadata,
			BaseDir:      skillDir,
			FilePath:     skillFile,
			Body:         strings.TrimSpace(body),
			Files:        files,
		}
	}
}

func listCompanionFiles(skillDir string) []string {
	var files []string
	_ = filepath.WalkDir(skillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != skillDir {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "SKILL.md" {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	slices.Sort(files)
	return files
}

func readOptionalText(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
