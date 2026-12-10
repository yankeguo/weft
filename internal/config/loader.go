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

	"gopkg.in/yaml.v3"

	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/frontmatter"
)

// LoadOptions controls how configuration directories and data directories are discovered.
type LoadOptions struct {
	ConfigDir string // Explicit --dir / WEFT_DIR; if set, used as the sole config layer.
	DataDir   string // Explicit --data-dir / WEFT_DATA_DIR for ./users/.
	WorkDir   string // Current working directory (defaults to os.Getwd()).
	HomeDir   string // User home directory (defaults to os.UserHomeDir()).
}

// Load discovers and parses all filesystem configurations across layers.
func Load(opts LoadOptions) (*Registry, error) {
	workDir := opts.WorkDir
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("get working directory: %w", err)
		}
	}
	workDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve working directory: %w", err)
	}

	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	layers, err := resolveConfigLayers(opts.ConfigDir, workDir, homeDir)
	if err != nil {
		return nil, err
	}

	reg := &Registry{
		ConfigDirs: layers,
		WorkDir:    workDir,
		Models:     make(map[string]*ModelConfig),
		Agents:     make(map[string]*AgentConfig),
		Skills:     make(map[string]*SkillConfig),
	}

	// Load .env files in ascending precedence order (isolated from os.Environ).
	envPaths := make([]string, 0, len(layers)+1)
	for _, dir := range layers {
		envPaths = append(envPaths, filepath.Join(dir, ".env"))
	}
	if opts.ConfigDir != "" {
		// Also load .env in workDir if distinct from explicit config dir.
		workEnv := filepath.Join(workDir, ".env")
		if !slices.Contains(envPaths, workEnv) {
			envPaths = append(envPaths, workEnv)
		}
	}
	envMap, err := dotenv.LoadFiles(envPaths...)
	if err != nil {
		reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("failed to load .env: %v", err),
		})
		envMap = map[string]string{}
	}
	lookup := dotenv.Lookup(envMap)

	// Load each layer from lowest to highest precedence.
	for _, dir := range layers {
		loadWorkspaceYAML(reg, filepath.Join(dir, "weft.yaml"), lookup)
		loadSystemMD(reg, filepath.Join(dir, "SYSTEM.md"))
		loadModelsDir(reg, filepath.Join(dir, "models"), lookup)
		loadAgentsDir(reg, filepath.Join(dir, "agents"))
		loadSkillsDir(reg, filepath.Join(dir, "skills"))
	}

	// Load AGENTS.md from working directory (and config dir if distinct and not yet loaded).
	agentsMDPath := filepath.Join(workDir, "AGENTS.md")
	if content, ok := readOptionalText(agentsMDPath); ok && strings.TrimSpace(content) != "" {
		reg.AgentsMD = &PromptFragment{
			SourcePath: agentsMDPath,
			Content:    strings.TrimSpace(content),
		}
	}

	reg.DataDir = resolveDataDir(opts, reg.Workspace.DataDir, workDir, homeDir)
	return reg, nil
}

func resolveConfigLayers(explicitConfigDir, workDir, homeDir string) ([]string, error) {
	if strings.TrimSpace(explicitConfigDir) != "" {
		abs, err := filepath.Abs(explicitConfigDir)
		if err != nil {
			return nil, fmt.Errorf("resolve config dir: %w", err)
		}
		return []string{abs}, nil
	}

	var layers []string
	addIfExists := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			if !slices.Contains(layers, abs) {
				layers = append(layers, abs)
			}
		}
	}

	if homeDir != "" {
		addIfExists(filepath.Join(homeDir, ".weft"))
	}
	addIfExists(filepath.Join(workDir, ".weft"))
	addIfExists(workDir)
	return layers, nil
}

func resolveDataDir(opts LoadOptions, wsDataDir, workDir, homeDir string) string {
	if strings.TrimSpace(opts.DataDir) != "" {
		if abs, err := filepath.Abs(opts.DataDir); err == nil {
			return abs
		}
		return opts.DataDir
	}
	if strings.TrimSpace(wsDataDir) != "" {
		base := workDir
		if opts.ConfigDir != "" {
			if abs, err := filepath.Abs(opts.ConfigDir); err == nil {
				base = abs
			}
		}
		if filepath.IsAbs(wsDataDir) {
			return wsDataDir
		}
		return filepath.Join(base, wsDataDir)
	}
	if strings.TrimSpace(opts.ConfigDir) != "" {
		if abs, err := filepath.Abs(opts.ConfigDir); err == nil {
			return abs
		}
		return opts.ConfigDir
	}
	if dirExists(filepath.Join(workDir, "users")) || dirExists(filepath.Join(workDir, "models")) {
		return workDir
	}
	if dirExists(filepath.Join(workDir, ".weft")) {
		return filepath.Join(workDir, ".weft")
	}
	if homeDir != "" {
		return filepath.Join(homeDir, ".weft")
	}
	return filepath.Join(workDir, ".weft")
}

func loadWorkspaceYAML(reg *Registry, path string, lookup func(string) (string, bool)) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
		}
		return
	}
	var ws WorkspaceConfig
	if err := yaml.Unmarshal(raw, &ws); err != nil {
		reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: fmt.Sprintf("invalid weft.yaml: %v", err)})
		return
	}
	if ws.DefaultModel != "" {
		reg.Workspace.DefaultModel = ws.DefaultModel
	}
	if ws.DefaultAgent != "" {
		reg.Workspace.DefaultAgent = ws.DefaultAgent
	}
	if ws.Approval != "" {
		reg.Workspace.Approval = strings.ToLower(strings.TrimSpace(ws.Approval))
	}
	if ws.DataDir != "" {
		expanded, _ := dotenv.Expand(ws.DataDir, lookup)
		reg.Workspace.DataDir = expanded
	}
}

func loadSystemMD(reg *Registry, path string) {
	if content, ok := readOptionalText(path); ok && strings.TrimSpace(content) != "" {
		reg.SystemPrompts = append(reg.SystemPrompts, PromptFragment{
			SourcePath: path,
			Content:    strings.TrimSpace(content),
		})
	}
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
