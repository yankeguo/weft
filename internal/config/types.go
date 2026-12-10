package config

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ProviderOpenAI          = "openai"
	ProviderOpenAIResponses = "openai-responses"
	ProviderAnthropic       = "anthropic"
	ProviderGemini          = "gemini"
)

const (
	EffortNone    = "none"
	EffortMinimal = "minimal"
	EffortLow     = "low"
	EffortMedium  = "medium"
	EffortHigh    = "high"
	EffortXHigh   = "xhigh"
	EffortMax     = "max"
)

var validProviders = map[string]bool{
	ProviderOpenAI:          true,
	ProviderOpenAIResponses: true,
	ProviderAnthropic:       true,
	ProviderGemini:          true,
}

var validEfforts = map[string]bool{
	"":            true,
	EffortNone:    true,
	EffortMinimal: true,
	EffortLow:     true,
	EffortMedium:  true,
	EffortHigh:    true,
	EffortXHigh:   true,
	EffortMax:     true,
}

// IsValidProvider reports whether p is a supported model protocol.
func IsValidProvider(p string) bool {
	return validProviders[strings.ToLower(strings.TrimSpace(p))]
}

// IsValidEffort reports whether effort is a valid thinking effort value.
func IsValidEffort(effort string) bool {
	return validEfforts[strings.ToLower(strings.TrimSpace(effort))]
}

// ThinkingConfig controls model reasoning/thinking behavior.
// In YAML front matter, it supports both scalar shorthand (`thinking: high`, `thinking: false`)
// and full structured mapping (`enabled`, `effort`, `budget_tokens`, `include_thoughts`).
type ThinkingConfig struct {
	Enabled         bool   `yaml:"enabled" json:"enabled"`
	Effort          string `yaml:"effort,omitempty" json:"effort,omitempty"`
	BudgetTokens    int    `yaml:"budget_tokens,omitempty" json:"budget_tokens,omitempty"`
	IncludeThoughts *bool  `yaml:"include_thoughts,omitempty" json:"include_thoughts,omitempty"`
	Explicit        bool   `yaml:"-" json:"-"`
}

// ShouldIncludeThoughts returns true unless IncludeThoughts was explicitly set to false.
func (t ThinkingConfig) ShouldIncludeThoughts() bool {
	if t.IncludeThoughts == nil {
		return true
	}
	return *t.IncludeThoughts
}

// UnmarshalYAML implements yaml.Unmarshaler to support scalar shorthand and object forms.
func (t *ThinkingConfig) UnmarshalYAML(value *yaml.Node) error {
	t.Explicit = true
	switch value.Kind {
	case yaml.ScalarNode:
		var b bool
		if value.Tag == "!!bool" {
			if err := value.Decode(&b); err != nil {
				return err
			}
			t.Enabled = b
			if !b {
				t.Effort = EffortNone
			}
			return nil
		}
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "", "none", "false", "off", "disabled":
			t.Enabled = false
			t.Effort = EffortNone
			return nil
		case "true", "on", "enabled":
			t.Enabled = true
			return nil
		default:
			if !IsValidEffort(s) {
				return fmt.Errorf("invalid thinking effort %q", s)
			}
			t.Enabled = true
			t.Effort = s
			return nil
		}
	case yaml.MappingNode:
		type rawThinking struct {
			Enabled         *bool  `yaml:"enabled"`
			Effort          string `yaml:"effort"`
			BudgetTokens    int    `yaml:"budget_tokens"`
			IncludeThoughts *bool  `yaml:"include_thoughts"`
		}
		var raw rawThinking
		if err := value.Decode(&raw); err != nil {
			return err
		}
		raw.Effort = strings.ToLower(strings.TrimSpace(raw.Effort))
		if !IsValidEffort(raw.Effort) {
			return fmt.Errorf("invalid thinking effort %q", raw.Effort)
		}
		t.Effort = raw.Effort
		t.BudgetTokens = raw.BudgetTokens
		t.IncludeThoughts = raw.IncludeThoughts
		if raw.Enabled != nil {
			t.Enabled = *raw.Enabled
		} else {
			t.Enabled = (raw.Effort != "" && raw.Effort != EffortNone) || raw.BudgetTokens > 0
		}
		return nil
	default:
		return fmt.Errorf("thinking must be a boolean, effort string, or mapping")
	}
}

// ParseThinkingEffort parses a CLI/command thinking string into a ThinkingConfig.
func ParseThinkingEffort(s string) (ThinkingConfig, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "none", "off", "false":
		return ThinkingConfig{Enabled: false, Effort: EffortNone, Explicit: true}, nil
	case "on", "true":
		return ThinkingConfig{Enabled: true, Explicit: true}, nil
	default:
		if !IsValidEffort(s) {
			return ThinkingConfig{}, fmt.Errorf("invalid thinking effort %q (expected none|minimal|low|medium|high|xhigh|max)", s)
		}
		return ThinkingConfig{Enabled: true, Effort: s, Explicit: true}, nil
	}
}

// CapabilitiesConfig optionally groups model capabilities in front matter.
type CapabilitiesConfig struct {
	Vision    *bool `yaml:"vision"`
	Images    *bool `yaml:"images"`
	Tools     *bool `yaml:"tools"`
	Streaming *bool `yaml:"streaming"`
	Thinking  *bool `yaml:"thinking"`
}

// ModelConfig represents a resolved ./models/<name>.md file.
type ModelConfig struct {
	Name            string
	SourcePath      string
	Provider        string
	URL             string
	Model           string
	APIKey          string
	RawAPIKey       string
	MissingEnvVars  []string
	Headers         map[string]string
	Timeout         time.Duration
	Default         bool
	Vision          bool
	Tools           bool
	Streaming       bool
	ContextWindow   int
	MaxTokens       int
	Thinking        ThinkingConfig
	Temperature     *float64
	TopP            *float64
	Stop            []string
	ExtraBody       map[string]any
	SystemPrompt    string
}

// DefaultBaseURL returns the standard API base URL for this model's provider.
func DefaultBaseURL(provider string) string {
	switch provider {
	case ProviderOpenAI, ProviderOpenAIResponses:
		return "https://api.openai.com/v1"
	case ProviderAnthropic:
		return "https://api.anthropic.com"
	case ProviderGemini:
		return "https://generativelanguage.googleapis.com/v1beta"
	default:
		return ""
	}
}

// EffectiveURL returns the configured URL or the provider default, without trailing slash.
func (m *ModelConfig) EffectiveURL() string {
	u := strings.TrimSpace(m.URL)
	if u == "" {
		u = DefaultBaseURL(m.Provider)
	}
	return strings.TrimRight(u, "/")
}

// EffectiveModelID returns the upstream model identifier (falling back to Name).
func (m *ModelConfig) EffectiveModelID() string {
	if strings.TrimSpace(m.Model) != "" {
		return strings.TrimSpace(m.Model)
	}
	return m.Name
}

// EffectiveTimeout returns the HTTP timeout (default 5 minutes).
func (m *ModelConfig) EffectiveTimeout() time.Duration {
	if m.Timeout > 0 {
		return m.Timeout
	}
	return 5 * time.Minute
}

// MaskedAPIKey returns a safe display representation of APIKey.
func (m *ModelConfig) MaskedAPIKey() string {
	k := m.APIKey
	if k == "" {
		if m.RawAPIKey != "" {
			return "(unresolved: " + m.RawAPIKey + ")"
		}
		return "(none)"
	}
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "..." + k[len(k)-4:]
}

// EffectiveThinking applies an optional ThinkingConfig override on top of the model default.
func (m *ModelConfig) EffectiveThinking(override *ThinkingConfig) ThinkingConfig {
	if override == nil || !override.Explicit {
		return m.Thinking
	}
	res := m.Thinking
	res.Explicit = true
	res.Enabled = override.Enabled
	if override.Effort != "" {
		res.Effort = override.Effort
	}
	if override.BudgetTokens > 0 {
		res.BudgetTokens = override.BudgetTokens
	}
	if override.IncludeThoughts != nil {
		res.IncludeThoughts = override.IncludeThoughts
	}
	if !res.Enabled {
		res.BudgetTokens = 0
	}
	return res
}

// AgentConfig represents a resolved ./agents/<name>.md file.
type AgentConfig struct {
	Name            string
	SourcePath      string
	Description     string
	Model           string
	Thinking        *ThinkingConfig
	Tools           []string
	DisallowedTools []string
	Skills          []string
	Subagents       []string
	MaxTurns        int
	Temperature     *float64
	SystemPrompt    string
}

// EffectiveMaxTurns returns MaxTurns or the default of 50.
func (a *AgentConfig) EffectiveMaxTurns() int {
	if a != nil && a.MaxTurns > 0 {
		return a.MaxTurns
	}
	return 50
}

// AllowsTool reports whether this agent permits invoking the named tool.
func (a *AgentConfig) AllowsTool(name string) bool {
	if a == nil {
		return true
	}
	if slices.Contains(a.DisallowedTools, name) || slices.Contains(a.DisallowedTools, "*") {
		return false
	}
	if len(a.Tools) == 0 || slices.Contains(a.Tools, "*") {
		return true
	}
	return slices.Contains(a.Tools, name)
}

// AllowsSkill reports whether this agent exposes the named skill.
func (a *AgentConfig) AllowsSkill(name string) bool {
	if a == nil || len(a.Skills) == 0 || slices.Contains(a.Skills, "*") {
		return true
	}
	return slices.Contains(a.Skills, name)
}

// AllowsSubagent reports whether this agent can delegate to the named target agent.
func (a *AgentConfig) AllowsSubagent(name string) bool {
	if a == nil || len(a.Subagents) == 0 || name == a.Name {
		return false
	}
	if slices.Contains(a.Subagents, "*") {
		return true
	}
	return slices.Contains(a.Subagents, name)
}

// SkillConfig represents a discovered ./skills/<name>/SKILL.md definition.
type SkillConfig struct {
	Name         string
	Description  string
	AllowedTools []string
	Metadata     map[string]any
	BaseDir      string
	FilePath     string
	Body         string
	Files        []string // Relative paths of companion files under BaseDir (excluding SKILL.md)
}

// WorkspaceConfig represents optional weft.yaml settings.
type WorkspaceConfig struct {
	DefaultModel string `yaml:"default_model"`
	DefaultAgent string `yaml:"default_agent"`
	Approval     string `yaml:"approval"` // ask | auto | readonly
	DataDir      string `yaml:"data_dir"`
}

// PromptFragment holds a loaded prompt file along with its source path.
type PromptFragment struct {
	SourcePath string
	Content    string
}

// Diagnostic represents a configuration validation error or warning.
type Diagnostic struct {
	Severity string // "error" | "warning"
	File     string
	Message  string
}

func (d Diagnostic) String() string {
	if d.File != "" {
		return fmt.Sprintf("[%s] %s: %s", d.Severity, d.File, d.Message)
	}
	return fmt.Sprintf("[%s] %s", d.Severity, d.Message)
}

// Registry contains all configurations loaded from the filesystem layers.
type Registry struct {
	ConfigDirs    []string
	DataDir       string
	WorkDir       string
	Workspace     WorkspaceConfig
	SystemPrompts []PromptFragment
	AgentsMD      *PromptFragment
	Models        map[string]*ModelConfig
	Agents        map[string]*AgentConfig
	Skills        map[string]*SkillConfig
	Diagnostics   []Diagnostic
}

// ModelNames returns all discovered model names sorted lexicographically.
func (r *Registry) ModelNames() []string {
	names := make([]string, 0, len(r.Models))
	for k := range r.Models {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// AgentNames returns all discovered agent names sorted lexicographically.
func (r *Registry) AgentNames() []string {
	names := make([]string, 0, len(r.Agents))
	for k := range r.Agents {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// SkillNames returns all discovered skill names sorted lexicographically.
func (r *Registry) SkillNames() []string {
	names := make([]string, 0, len(r.Skills))
	for k := range r.Skills {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// ResolveAgent resolves an explicit agent name, workspace default, or "default" agent.
// If no agent files exist and name is empty, it returns a synthetic built-in default agent.
func (r *Registry) ResolveAgent(name string) (*AgentConfig, error) {
	if name != "" {
		ag, ok := r.Agents[name]
		if !ok {
			return nil, fmt.Errorf("agent %q not found (available: %s)", name, strings.Join(r.AgentNames(), ", "))
		}
		return ag, nil
	}
	if r.Workspace.DefaultAgent != "" {
		if ag, ok := r.Agents[r.Workspace.DefaultAgent]; ok {
			return ag, nil
		}
	}
	if ag, ok := r.Agents["default"]; ok {
		return ag, nil
	}
	return &AgentConfig{
		Name:        "default",
		Description: "Built-in default agent",
		MaxTurns:    50,
	}, nil
}

// ResolveModel resolves a model in priority order:
// explicit name > agent.Model > workspace.DefaultModel > model with default: true > sole/first model.
func (r *Registry) ResolveModel(name string, agent *AgentConfig) (*ModelConfig, error) {
	if len(r.Models) == 0 {
		return nil, fmt.Errorf("no models found in models/ directory; run `weft init` or create ./models/<name>.md")
	}
	lookup := func(n string) (*ModelConfig, error) {
		m, ok := r.Models[n]
		if !ok {
			return nil, fmt.Errorf("model %q not found (available: %s)", n, strings.Join(r.ModelNames(), ", "))
		}
		return m, nil
	}
	if name != "" {
		return lookup(name)
	}
	if agent != nil && agent.Model != "" {
		return lookup(agent.Model)
	}
	if r.Workspace.DefaultModel != "" {
		return lookup(r.Workspace.DefaultModel)
	}
	for _, n := range r.ModelNames() {
		if r.Models[n].Default {
			return r.Models[n], nil
		}
	}
	names := r.ModelNames()
	return r.Models[names[0]], nil
}

// Validate runs cross-reference and configuration integrity checks and returns all diagnostics.
func (r *Registry) Validate() []Diagnostic {
	diags := append([]Diagnostic(nil), r.Diagnostics...)

	for _, name := range r.ModelNames() {
		m := r.Models[name]
		if !IsValidProvider(m.Provider) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has unsupported provider %q (expected openai|openai-responses|anthropic|gemini)", name, m.Provider),
			})
		}
		for _, envVar := range m.MissingEnvVars {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q references unset environment variable ${%s}", name, envVar),
			})
		}
		if m.Thinking.BudgetTokens < 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has negative thinking.budget_tokens (%d)", name, m.Thinking.BudgetTokens),
			})
		}
		if m.Provider == ProviderAnthropic && m.Thinking.Enabled && m.Thinking.BudgetTokens > 0 && m.MaxTokens > 0 && m.MaxTokens <= m.Thinking.BudgetTokens {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q max_tokens (%d) should exceed thinking.budget_tokens (%d) for Anthropic", name, m.MaxTokens, m.Thinking.BudgetTokens),
			})
		}
	}

	for _, name := range r.AgentNames() {
		ag := r.Agents[name]
		if ag.Model != "" {
			if _, ok := r.Models[ag.Model]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown model %q", name, ag.Model),
				})
			}
		}
		for _, sub := range ag.Subagents {
			if sub == "*" {
				continue
			}
			if _, ok := r.Agents[sub]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown subagent %q", name, sub),
				})
			}
		}
		for _, sk := range ag.Skills {
			if sk == "*" {
				continue
			}
			if _, ok := r.Skills[sk]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown skill %q", name, sk),
				})
			}
		}
	}

	for _, name := range r.SkillNames() {
		sk := r.Skills[name]
		if strings.TrimSpace(sk.Description) == "" {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     sk.FilePath,
				Message:  fmt.Sprintf("skill %q is missing a description in front matter", name),
			})
		}
	}

	if r.Workspace.DefaultModel != "" {
		if _, ok := r.Models[r.Workspace.DefaultModel]; !ok {
			diags = append(diags, Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("weft.yaml default_model %q not found", r.Workspace.DefaultModel),
			})
		}
	}
	if r.Workspace.DefaultAgent != "" {
		if _, ok := r.Agents[r.Workspace.DefaultAgent]; !ok {
			diags = append(diags, Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("weft.yaml default_agent %q not found", r.Workspace.DefaultAgent),
			})
		}
	}

	return diags
}

// HasErrors reports whether any diagnostic has error severity.
func HasErrors(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == "error" {
			return true
		}
	}
	return false
}
