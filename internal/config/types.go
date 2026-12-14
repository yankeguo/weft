package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/dotenv"
	"go.yaml.in/yaml/v4"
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

const (
	MCPTransportStdio          = "stdio"
	MCPTransportSSE            = "sse"
	MCPTransportStreamableHTTP = "streamable-http"
)

const (
	MCPApprovalAsk    = "ask"
	MCPApprovalAlways = "always"
	MCPApprovalNever  = "never"
)

const (
	MCPScopeUser    = "user"
	MCPScopeSession = "session"
)

const (
	ChannelTypeFeishu   = "feishu"
	ChannelTypeWeCom    = "wecom"
	ChannelTypeDingTalk = "dingtalk"
	ChannelTypeHTTP     = "http"
)

const (
	ChannelModeWebSocket = "websocket"
	ChannelModeWebhook   = "webhook"
)

const (
	ChannelApprovalAsk      = "ask"
	ChannelApprovalAuto     = "auto"
	ChannelApprovalReadOnly = "readonly"
)

const (
	GroupPolicyMention  = "mention"
	GroupPolicyAll      = "all"
	GroupPolicyDisabled = "disabled"
)

const (
	ChannelSessionScopeThread = "thread"
	ChannelSessionScopeChat   = "chat"
)

// NormalizeChannelType normalizes common channel type aliases into canonical form.
func NormalizeChannelType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "feishu", "lark":
		return ChannelTypeFeishu
	case "wecom", "wxwork", "qiwei":
		return ChannelTypeWeCom
	case "dingtalk", "ding", "dingding":
		return ChannelTypeDingTalk
	case "http", "sse", "api":
		return ChannelTypeHTTP
	default:
		return s
	}
}

// IsValidChannelType reports whether t is a supported built-in channel type.
func IsValidChannelType(t string) bool {
	switch NormalizeChannelType(t) {
	case ChannelTypeFeishu, ChannelTypeWeCom, ChannelTypeDingTalk, ChannelTypeHTTP:
		return true
	default:
		return false
	}
}

// NormalizeChannelMode normalizes channel transport mode aliases.
func NormalizeChannelMode(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "ws", "websocket", "long_connection", "long-connection":
		if s == "" {
			return ""
		}
		return ChannelModeWebSocket
	case "webhook", "http":
		return ChannelModeWebhook
	default:
		return s
	}
}

// IsValidChannelApproval reports whether policy is a valid channel tool approval mode.
func IsValidChannelApproval(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", ChannelApprovalAsk, ChannelApprovalAuto, ChannelApprovalReadOnly:
		return true
	default:
		return false
	}
}

// IsValidGroupPolicy reports whether policy is a valid group chat activation policy.
func IsValidGroupPolicy(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", GroupPolicyMention, GroupPolicyAll, GroupPolicyDisabled:
		return true
	default:
		return false
	}
}

// IsValidChannelSessionScope reports whether scope is a valid channel session scoping mode.
func IsValidChannelSessionScope(scope string) bool {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", ChannelSessionScopeThread, ChannelSessionScopeChat:
		return true
	default:
		return false
	}
}

// NormalizeMCPTransport normalizes common MCP transport aliases into canonical form.
func NormalizeMCPTransport(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "streamable_http", "streamablehttp", "streamable-http", "http":
		return MCPTransportStreamableHTTP
	case "stdio":
		return MCPTransportStdio
	case "sse":
		return MCPTransportSSE
	default:
		return s
	}
}

// IsValidMCPTransport reports whether t is a supported MCP server transport.
func IsValidMCPTransport(t string) bool {
	switch NormalizeMCPTransport(t) {
	case MCPTransportStdio, MCPTransportSSE, MCPTransportStreamableHTTP:
		return true
	default:
		return false
	}
}

// IsValidMCPApproval reports whether policy is a supported MCP tool approval setting.
func IsValidMCPApproval(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", MCPApprovalAsk, MCPApprovalAlways, MCPApprovalNever:
		return true
	default:
		return false
	}
}

// IsValidMCPScope reports whether scope is a supported MCP connection lifecycle scope.
func IsValidMCPScope(scope string) bool {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", MCPScopeUser, MCPScopeSession:
		return true
	default:
		return false
	}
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

// Label returns a concise human-readable display label (e.g. "off", "medium", "budget:4000", "on").
func (t ThinkingConfig) Label() string {
	if !t.Enabled {
		return "off"
	}
	if t.BudgetTokens > 0 {
		return fmt.Sprintf("budget:%d", t.BudgetTokens)
	}
	if t.Effort != "" {
		return t.Effort
	}
	return "on"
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
	Name           string
	SourcePath     string
	Provider       string
	URL            string
	Model          string
	APIKey         string
	RawAPIKey      string
	MissingEnvVars []string
	Headers        map[string]string
	RawHeaders     map[string]string
	Timeout        time.Duration
	Default        bool
	Vision         bool
	Tools          bool
	Streaming      bool
	ContextWindow  int
	MaxTokens      int
	Thinking       ThinkingConfig
	Temperature    *float64
	TopP           *float64
	Stop           []string
	ExtraBody      map[string]any
	SystemPrompt   string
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
	runes := []rune(k)
	if len(runes) <= 8 {
		return "****"
	}
	if len(runes) < 16 {
		return string(runes[:2]) + "…" + string(runes[len(runes)-2:])
	}
	return string(runes[:4]) + "…" + string(runes[len(runes)-4:])
}

// EffectiveThinking applies an optional ThinkingConfig override on top of the model default.
func (m *ModelConfig) EffectiveThinking(override *ThinkingConfig) ThinkingConfig {
	if override == nil || !override.Explicit {
		return m.Thinking
	}
	res := m.Thinking
	res.Explicit = true
	res.Enabled = override.Enabled
	if override.Effort != "" && override.BudgetTokens == 0 {
		res.Effort = override.Effort
		res.BudgetTokens = 0
	} else if override.BudgetTokens > 0 && override.Effort == "" {
		res.BudgetTokens = override.BudgetTokens
		res.Effort = ""
	} else {
		if override.Effort != "" {
			res.Effort = override.Effort
		}
		if override.BudgetTokens > 0 {
			res.BudgetTokens = override.BudgetTokens
		}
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
	Name             string
	SourcePath       string
	Description      string
	Default          bool
	Model            string
	Thinking         *ThinkingConfig
	Tools            []string
	DisallowedTools  []string
	Skills           []string
	MCPServers       []string
	Subagents        []string
	ApprovalUsers    []string // optional approver user IDs; exposes request_approval when configured
	RawApprovalUsers []string
	MissingEnvVars   []string
	MaxTurns         int
	Temperature      *float64
	SystemPrompt     string
}

// HasApprovalUsers reports whether this agent configured approval_users in front matter
// (including fail-closed entries that resolved to empty).
func (a *AgentConfig) HasApprovalUsers() bool {
	return a != nil && (len(a.ApprovalUsers) > 0 || len(a.RawApprovalUsers) > 0)
}

// EffectiveMaxTurns returns MaxTurns or the default of 50.
func (a *AgentConfig) EffectiveMaxTurns() int {
	if a != nil && a.MaxTurns > 0 {
		return a.MaxTurns
	}
	return 50
}

// AllowsTool reports whether this agent permits invoking the named tool.
// Entries in Tools and DisallowedTools support exact names as well as glob patterns (e.g. "mcp__github__*").
func (a *AgentConfig) AllowsTool(name string) bool {
	if a == nil {
		return true
	}
	if matchAnyToolPattern(a.DisallowedTools, name) {
		return false
	}
	if len(a.Tools) == 0 {
		return true
	}
	return matchAnyToolPattern(a.Tools, name)
}

func matchAnyToolPattern(patterns []string, name string) bool {
	for _, pat := range patterns {
		if pat == "*" || pat == name {
			return true
		}
		if matched, err := path.Match(pat, name); err == nil && matched {
			return true
		}
	}
	return false
}

// AllowsSkill reports whether this agent exposes the named skill.
func (a *AgentConfig) AllowsSkill(name string) bool {
	if a == nil || len(a.Skills) == 0 || slices.Contains(a.Skills, "*") {
		return true
	}
	return slices.Contains(a.Skills, name)
}

// AllowsMCPServer reports whether this agent connects to the named MCP server.
// Omitting mcp_servers (nil) allows all enabled MCP servers; an explicit empty
// list (`mcp_servers: []`) disables all MCP servers for this agent.
func (a *AgentConfig) AllowsMCPServer(name string) bool {
	if a == nil || a.MCPServers == nil {
		return true
	}
	if len(a.MCPServers) == 0 {
		return false
	}
	if slices.Contains(a.MCPServers, "*") {
		return true
	}
	return slices.Contains(a.MCPServers, name)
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

// UserEnvSpec declares a per-user environment variable used by a Skill or MCP server.
// Users provide their own values via `/set <KEY> <VALUE>` (persisted per user in
// ./data/users/<user>/env.json) without sharing credentials across users.
type UserEnvSpec struct {
	Name     string // POSIX env var name, e.g. UPLOAD_TOKEN
	Hint     string // Human-readable instructions on how the user obtains this credential
	Required bool   // Default true
	Secret   bool   // Default true (masked in /env output)
}

// UserEnvSpecs supports flexible YAML front matter declarations for `user_env`:
//
//  1. Shorthand mapping:
//     user_env:
//       UPLOAD_TOKEN: Get your key from https://upload-manager.example.com/access_keys
//  2. Structured mapping:
//     user_env:
//       UPLOAD_TOKEN:
//         hint: Get your key from https://upload-manager.example.com/access_keys
//         required: true
//         secret: true
//  3. Sequence (string names or structured objects):
//     user_env:
//       - name: UPLOAD_TOKEN
//         hint: Get your key from https://upload-manager.example.com/access_keys
type UserEnvSpecs []UserEnvSpec

func (u *UserEnvSpecs) UnmarshalYAML(node *yaml.Node) error {
	node = derefYAMLNode(node)
	if node == nil || node.Kind == 0 || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		*u = nil
		return nil
	}
	switch node.Kind {
	case yaml.MappingNode:
		var specs []UserEnvSpec
		for i := 0; i+1 < len(node.Content); i += 2 {
			kNode := derefYAMLNode(node.Content[i])
			vNode := derefYAMLNode(node.Content[i+1])
			if kNode == nil || kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
				return fmt.Errorf("user_env: mapping keys must be strings")
			}
			var name string
			if err := kNode.Decode(&name); err != nil {
				return fmt.Errorf("user_env: decode key: %w", err)
			}
			name = strings.TrimSpace(name)
			spec := UserEnvSpec{
				Name:     name,
				Required: true,
				Secret:   true,
			}
			switch vNode.Kind {
			case yaml.ScalarNode:
				if vNode.Tag == "!!null" {
					// Allowed shorthand: KEY: ~ or KEY:
				} else if vNode.Tag != "!!str" {
					return fmt.Errorf("user_env.%s: expected hint string or object, got %s", name, vNode.Tag)
				} else {
					var hint string
					if err := vNode.Decode(&hint); err != nil {
						return fmt.Errorf("user_env.%s: %w", name, err)
					}
					spec.Hint = strings.TrimSpace(hint)
				}
			case yaml.MappingNode:
				if err := checkAllowedYAMLMappingKeys(vNode, map[string]bool{
					"hint":        true,
					"description": true,
					"required":    true,
					"secret":      true,
				}); err != nil {
					return fmt.Errorf("user_env.%s: %w", name, err)
				}
				var raw struct {
					Hint        string `yaml:"hint"`
					Description string `yaml:"description"`
					Required    *bool  `yaml:"required"`
					Secret      *bool  `yaml:"secret"`
				}
				if err := vNode.Decode(&raw); err != nil {
					return fmt.Errorf("user_env.%s: %w", name, err)
				}
				spec.Hint = strings.TrimSpace(raw.Hint)
				if spec.Hint == "" {
					spec.Hint = strings.TrimSpace(raw.Description)
				}
				if raw.Required != nil {
					spec.Required = *raw.Required
				}
				if raw.Secret != nil {
					spec.Secret = *raw.Secret
				}
			default:
				return fmt.Errorf("user_env.%s: expected hint string or object", name)
			}
			specs = append(specs, spec)
		}
		*u = specs
		return nil

	case yaml.SequenceNode:
		var specs []UserEnvSpec
		for idx, rawEl := range node.Content {
			el := derefYAMLNode(rawEl)
			spec := UserEnvSpec{
				Required: true,
				Secret:   true,
			}
			switch el.Kind {
			case yaml.ScalarNode:
				if el.Tag == "!!null" || el.Tag != "!!str" {
					return fmt.Errorf("user_env[%d]: expected variable name string, got %s", idx, el.Tag)
				}
				var name string
				if err := el.Decode(&name); err != nil {
					return fmt.Errorf("user_env[%d]: %w", idx, err)
				}
				spec.Name = strings.TrimSpace(name)
			case yaml.MappingNode:
				if err := checkAllowedYAMLMappingKeys(el, map[string]bool{
					"name":        true,
					"key":         true,
					"hint":        true,
					"description": true,
					"required":    true,
					"secret":      true,
				}); err != nil {
					return fmt.Errorf("user_env[%d]: %w", idx, err)
				}
				var raw struct {
					Name        string `yaml:"name"`
					Key         string `yaml:"key"`
					Hint        string `yaml:"hint"`
					Description string `yaml:"description"`
					Required    *bool  `yaml:"required"`
					Secret      *bool  `yaml:"secret"`
				}
				if err := el.Decode(&raw); err != nil {
					return fmt.Errorf("user_env[%d]: %w", idx, err)
				}
				spec.Name = strings.TrimSpace(raw.Name)
				if spec.Name == "" {
					spec.Name = strings.TrimSpace(raw.Key)
				}
				spec.Hint = strings.TrimSpace(raw.Hint)
				if spec.Hint == "" {
					spec.Hint = strings.TrimSpace(raw.Description)
				}
				if raw.Required != nil {
					spec.Required = *raw.Required
				}
				if raw.Secret != nil {
					spec.Secret = *raw.Secret
				}
			default:
				return fmt.Errorf("user_env[%d]: expected variable name or object", idx)
			}
			specs = append(specs, spec)
		}
		*u = specs
		return nil

	default:
		return fmt.Errorf("user_env: expected mapping or list")
	}
}

func derefYAMLNode(n *yaml.Node) *yaml.Node {
	for i := 0; i < 8 && n != nil && n.Kind == yaml.AliasNode && n.Alias != nil; i++ {
		n = n.Alias
	}
	return n
}

func checkAllowedYAMLMappingKeys(m *yaml.Node, allowed map[string]bool) error {
	for i := 0; i+1 < len(m.Content); i += 2 {
		kNode := derefYAMLNode(m.Content[i])
		var key string
		if kNode == nil || kNode.Kind != yaml.ScalarNode || kNode.Decode(&key) != nil {
			return fmt.Errorf("non-string field key")
		}
		if !allowed[key] {
			return fmt.Errorf("unknown field %q", key)
		}
	}
	return nil
}

// SkillConfig represents a discovered ./skills/<name>/SKILL.md definition.
type SkillConfig struct {
	Name        string
	Description string
	Metadata    map[string]any
	UserEnv     []UserEnvSpec // Optional per-user environment variables declared in front matter
	BaseDir     string
	FilePath    string
	Body        string
	Files       []string // Relative paths of companion files under BaseDir (excluding SKILL.md)
}

// MCPServerConfig represents a resolved ./mcp_servers/<name>.md file.
type MCPServerConfig struct {
	Name            string
	SourcePath      string
	Description     string
	Transport       string            // stdio | sse | streamable-http
	Enabled         bool              // default true
	Timeout         time.Duration     // default 60s
	Command         string            // stdio executable (expanded)
	RawCommand      string            // stdio executable (raw template)
	Args            []string          // stdio arguments (expanded)
	RawArgs         []string          // stdio arguments (raw, for safe display/per-user expansion)
	Env             map[string]string // stdio environment variables (expanded)
	RawEnv          map[string]string // stdio environment variables (raw, for validation/masking/per-user expansion)
	WorkDir         string            // optional stdio working directory (expanded)
	RawWorkDir      string            // optional stdio working directory (raw template)
	URL             string            // sse | streamable-http endpoint URL (expanded)
	RawURL          string            // sse | streamable-http endpoint URL (raw, for safe display/per-user expansion)
	Headers         map[string]string // sse | streamable-http HTTP headers (expanded)
	RawHeaders      map[string]string // sse | streamable-http HTTP headers (raw, for validation/masking/per-user expansion)
	UserEnv         []UserEnvSpec     // optional per-user environment variables declared in front matter
	Tools           []string          // optional remote tool allowlist (empty or ["*"] = all)
	DisallowedTools []string          // optional remote tool denylist
	Approval        string            // "" / "ask" | "always" | "never"
	Scope           string            // "" / "user" (default) | "session"
	MissingEnvVars  []string
	Instructions    string // optional Markdown body appended to system prompt when active
}

// EffectiveTimeout returns the configured MCP request timeout (default 60s).
func (m *MCPServerConfig) EffectiveTimeout() time.Duration {
	if m != nil && m.Timeout > 0 {
		return m.Timeout
	}
	return 60 * time.Second
}

// EffectiveApproval returns the effective approval policy (default "ask").
func (m *MCPServerConfig) EffectiveApproval() string {
	if m == nil {
		return MCPApprovalAsk
	}
	switch strings.ToLower(strings.TrimSpace(m.Approval)) {
	case MCPApprovalAlways:
		return MCPApprovalAlways
	case MCPApprovalNever:
		return MCPApprovalNever
	default:
		return MCPApprovalAsk
	}
}

// EffectiveScope returns the effective MCP connection lifecycle scope (default "user").
func (m *MCPServerConfig) EffectiveScope() string {
	if m != nil && strings.ToLower(strings.TrimSpace(m.Scope)) == MCPScopeSession {
		return MCPScopeSession
	}
	return MCPScopeUser
}

// AllowsTool reports whether a remote tool name exposed by this server should be registered.
func (m *MCPServerConfig) AllowsTool(remoteName string) bool {
	if m == nil {
		return true
	}
	if matchAnyToolPattern(m.DisallowedTools, remoteName) {
		return false
	}
	if len(m.Tools) == 0 {
		return true
	}
	return matchAnyToolPattern(m.Tools, remoteName)
}

// DisplayCommand returns a secret-safe stdio command string (preferring RawCommand
// when it contains ${VAR} or declared $VAR interpolation).
func (m *MCPServerConfig) DisplayCommand() string {
	if m == nil {
		return ""
	}
	if strings.Contains(m.RawCommand, "${") || m.HasUserEnvPlaceholder(m.RawCommand) {
		return m.RawCommand
	}
	if m.Command != "" {
		return m.Command
	}
	return m.RawCommand
}

// TargetSummary returns a concise secret-safe command or URL summary for CLI tables.
func (m *MCPServerConfig) TargetSummary() string {
	if m == nil {
		return ""
	}
	if m.Transport == MCPTransportStdio {
		cmd := m.DisplayCommand()
		args := m.DisplayArgs()
		if len(args) == 0 {
			return cmd
		}
		return cmd + " " + strings.Join(args, " ")
	}
	return m.DisplayURL()
}

// DeclaredUserEnvSet returns the set of variable names declared in UserEnv.
func (m *MCPServerConfig) DeclaredUserEnvSet() map[string]bool {
	if m == nil || len(m.UserEnv) == 0 {
		return nil
	}
	set := make(map[string]bool, len(m.UserEnv))
	for _, spec := range m.UserEnv {
		if spec.Name != "" {
			set[spec.Name] = true
		}
	}
	return set
}

// HasUserEnvPlaceholder reports whether raw references any variable declared in m.UserEnv
// (via either ${VAR} or bare $VAR).
func (m *MCPServerConfig) HasUserEnvPlaceholder(raw string) bool {
	if m == nil || len(m.UserEnv) == 0 || !strings.ContainsRune(raw, '$') {
		return false
	}
	for _, spec := range m.UserEnv {
		if dotenv.ReferencesVar(raw, spec.Name) {
			return true
		}
	}
	return false
}

// ResolveForUser returns a per-user clone of m with Command, WorkDir, Args, URL, Env, and
// Headers expanded against declared per-user variables from userEnv (highest precedence)
// with fallback to sysLookup (OS env > ./.env).
// Undeclared userEnv keys are never consulted, preventing unprivileged users from
// overriding system-level MCP URLs, commands, or credentials.
//
// For stdio transport, any declared user_env key that has a value is also injected directly
// into the subprocess environment if not already mapped explicitly in Env.
//
// The returned missingRequired slice lists any required UserEnvSpec whose value is unset/empty
// across both userEnv and sysLookup.
func (m *MCPServerConfig) ResolveForUser(
	userEnv map[string]string,
	sysLookup func(string) (string, bool),
) (*MCPServerConfig, []UserEnvSpec) {
	if m == nil {
		return nil, nil
	}
	// Fast path: servers without user_env declarations must never be influenced by userEnv.
	if len(m.UserEnv) == 0 {
		return m, nil
	}

	declared := m.DeclaredUserEnvSet()
	scopedUserEnv := make(map[string]string, len(declared))
	for k := range declared {
		if v, ok := userEnv[k]; ok && v != "" {
			scopedUserEnv[k] = v
		}
	}

	var missingRequired []UserEnvSpec
	for _, spec := range m.UserEnv {
		if !spec.Required {
			continue
		}
		val, ok := scopedUserEnv[spec.Name]
		if (!ok || val == "") && sysLookup != nil {
			val, ok = sysLookup(spec.Name)
		}
		if !ok || val == "" {
			missingRequired = append(missingRequired, spec)
		}
	}

	cp := *m
	rawCmd := m.RawCommand
	if rawCmd == "" {
		rawCmd = m.Command
	}
	cp.Command, _ = dotenv.ExpandUserTemplate(rawCmd, scopedUserEnv, declared, sysLookup)

	rawWD := m.RawWorkDir
	if rawWD == "" {
		rawWD = m.WorkDir
	}
	cp.WorkDir, _ = dotenv.ExpandUserTemplate(rawWD, scopedUserEnv, declared, sysLookup)

	rawURL := m.RawURL
	if rawURL == "" {
		rawURL = m.URL
	}
	cp.URL, _ = dotenv.ExpandUserTemplate(rawURL, scopedUserEnv, declared, sysLookup)

	srcArgs := m.RawArgs
	if len(srcArgs) == 0 {
		srcArgs = m.Args
	}
	if len(srcArgs) > 0 {
		cp.Args = make([]string, len(srcArgs))
		for i, a := range srcArgs {
			cp.Args[i], _ = dotenv.ExpandUserTemplate(a, scopedUserEnv, declared, sysLookup)
		}
	}

	srcEnv := m.RawEnv
	if len(srcEnv) == 0 {
		srcEnv = m.Env
	}
	if len(srcEnv) > 0 || (m.Transport == MCPTransportStdio && len(m.UserEnv) > 0) {
		cp.Env = make(map[string]string, len(srcEnv)+len(m.UserEnv))
		for k, v := range srcEnv {
			cp.Env[k], _ = dotenv.ExpandUserTemplate(v, scopedUserEnv, declared, sysLookup)
		}
		if m.Transport == MCPTransportStdio {
			for _, spec := range m.UserEnv {
				if _, exists := cp.Env[spec.Name]; exists {
					continue
				}
				if v, ok := scopedUserEnv[spec.Name]; ok && v != "" {
					cp.Env[spec.Name] = v
				} else if sysLookup != nil {
					if sv, ok := sysLookup(spec.Name); ok && sv != "" {
						cp.Env[spec.Name] = sv
					}
				}
			}
		}
	}

	srcHeaders := m.RawHeaders
	if len(srcHeaders) == 0 {
		srcHeaders = m.Headers
	}
	if len(srcHeaders) > 0 {
		cp.Headers = make(map[string]string, len(srcHeaders))
		for k, v := range srcHeaders {
			cp.Headers[k], _ = dotenv.ExpandUserTemplate(v, scopedUserEnv, declared, sysLookup)
		}
	}

	return &cp, missingRequired
}

// EnvFingerprint returns a deterministic SHA-256 fingerprint of this resolved MCP server's
// effective connection and policy parameters (command, args, workdir, url, env, headers,
// tools, disallowed_tools, approval, timeout) so cached connections are automatically
// refreshed whenever credentials or server settings change.
func (m *MCPServerConfig) EnvFingerprint() string {
	if m == nil {
		return ""
	}
	h := sha256.New()
	write := func(tag string, parts ...string) {
		fmt.Fprintf(h, "%s[%d]:", tag, len(parts))
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s\x00", len(p), p)
		}
	}
	write("base", m.Transport, m.Command, m.WorkDir, m.URL, m.EffectiveApproval(), m.EffectiveTimeout().String())
	write("args", m.Args...)
	write("tools", m.Tools...)
	write("disallowed", m.DisallowedTools...)
	if len(m.Env) > 0 {
		keys := make([]string, 0, len(m.Env))
		for k := range m.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			write("env", k, m.Env[k])
		}
	}
	if len(m.Headers) > 0 {
		keys := make([]string, 0, len(m.Headers))
		for k := range m.Headers {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			write("hdr", k, m.Headers[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// DisplayURL returns a secret-safe representation of the server URL (preferring RawURL
// when it contains ${VAR} or declared $VAR interpolation, otherwise redacting userinfo and sensitive query params).
func (m *MCPServerConfig) DisplayURL() string {
	if m == nil {
		return ""
	}
	if strings.Contains(m.RawURL, "${") || m.HasUserEnvPlaceholder(m.RawURL) {
		return m.RawURL
	}
	return RedactURL(m.URL)
}

// DisplayArgs returns stdio arguments suitable for terminal display without expanding ${VAR} or declared $VAR secrets.
func (m *MCPServerConfig) DisplayArgs() []string {
	if m == nil {
		return nil
	}
	if len(m.RawArgs) == len(m.Args) && len(m.RawArgs) > 0 {
		out := make([]string, len(m.RawArgs))
		for i, raw := range m.RawArgs {
			if strings.Contains(raw, "${") || m.HasUserEnvPlaceholder(raw) {
				out[i] = raw
			} else {
				out[i] = m.Args[i]
			}
		}
		return out
	}
	return m.Args
}

// RedactURL strips userinfo passwords and query string values from URLs for safe logging/display.
// Invalid URLs are never echoed verbatim to prevent leaking credentials from malformed inputs.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "<invalid-url>"
	}
	if u.RawQuery != "" {
		u.RawQuery = "REDACTED"
	}
	return u.Redacted()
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

// RelativeString formats the diagnostic with File expressed relative to rootDir when possible.
func (d Diagnostic) RelativeString(rootDir string) string {
	if d.File != "" {
		return fmt.Sprintf("[%s] %s: %s", d.Severity, RelDisplayPath(rootDir, d.File), d.Message)
	}
	return fmt.Sprintf("[%s] %s", d.Severity, d.Message)
}

// RelDisplayPath returns "./<rel>" when target lies within rootDir, otherwise target unchanged.
func RelDisplayPath(rootDir, target string) string {
	if rootDir == "" || target == "" {
		return target
	}
	if rel, err := filepath.Rel(rootDir, target); err == nil && !strings.HasPrefix(rel, "..") {
		return "./" + filepath.ToSlash(rel)
	}
	return target
}

// ChannelConfig represents a resolved ./channels/<name>.md file.
// Each channel is strictly bound to a single Agent (Agent field, falling back to
// the default agent when omitted), while multiple channels of the same or different
// types may coexist (e.g. feishu-1 -> agent1, dingtalk-1 -> agent2, wecom-1 -> agent3).
type ChannelConfig struct {
	Name            string
	SourcePath      string
	Type            string // feishu | wecom | dingtalk | http
	Enabled         bool   // default true
	Description     string
	Agent           string // strongly bound agent (optional; inherits default agent if empty)
	Approval        string // ask (default) | auto | readonly
	DMApproval      string // optional DM approval override
	GroupApproval   string // optional group approval override
	GroupPolicy     string // mention (default) | all | disabled
	SessionScope    string // thread (default) | chat
	AllowUsers       []string
	RawAllowUsers    []string
	AllowChats       []string
	RawAllowChats    []string
	ApprovalUsers    []string // optional approver allowlist in groups
	RawApprovalUsers []string
	Streaming       bool     // default true
	ApprovalTimeout time.Duration

	// Feishu settings
	Mode           string // websocket (default) | webhook
	Domain         string // feishu (default) | lark | custom http(s)://...
	AppID          string
	RawAppID       string
	AppSecret      string
	RawAppSecret   string
	EncryptKey     string
	RawEncryptKey  string
	VerifyToken    string
	RawVerifyToken string

	// WeCom AI Bot WebSocket long-connection settings
	WSURL          string // optional override (default wss://openws.work.weixin.qq.com)
	BotID          string
	RawBotID       string
	Secret         string
	RawSecret      string
	WelcomeMessage string // optional welcome text on enter_chat event

	// DingTalk Stream Mode long-connection settings
	ClientID               string
	RawClientID            string
	ClientSecret           string
	RawClientSecret        string
	RobotCode              string // optional override (defaults to ClientID)
	APIURL                 string // optional override (default https://api.dingtalk.com)
	OAPIURL                string // optional override (default https://oapi.dingtalk.com)
	CardTemplateID         string // optional AI Card template ID for native streaming
	CardTemplateKey        string // optional Markdown variable key in AI Card template (default "content")
	ApprovalCardTemplateID string // optional Interactive Card template ID for Stream button approvals

	// HTTP / Webhook settings
	WebhookPath  string // e.g. /channels/<name>/webhook
	PathPrefix   string // e.g. /channels/<name>
	AuthToken    string
	RawAuthToken string

	MissingEnvVars []string
	Instructions   string // optional Markdown body appended to <channel_context>
}

// EffectiveAgent returns the single agent bound to this channel (empty means default agent).
func (c *ChannelConfig) EffectiveAgent() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.Agent)
}

// EffectiveApproval returns the effective approval policy ("ask" | "auto" | "readonly").
func (c *ChannelConfig) EffectiveApproval(isGroup bool) string {
	if c == nil {
		return ChannelApprovalAsk
	}
	raw := c.Approval
	if isGroup && strings.TrimSpace(c.GroupApproval) != "" {
		raw = c.GroupApproval
	} else if !isGroup && strings.TrimSpace(c.DMApproval) != "" {
		raw = c.DMApproval
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChannelApprovalAuto:
		return ChannelApprovalAuto
	case ChannelApprovalReadOnly:
		return ChannelApprovalReadOnly
	default:
		return ChannelApprovalAsk
	}
}

// EffectiveGroupPolicy returns the effective group activation policy (default "mention").
func (c *ChannelConfig) EffectiveGroupPolicy() string {
	if c == nil {
		return GroupPolicyMention
	}
	switch strings.ToLower(strings.TrimSpace(c.GroupPolicy)) {
	case GroupPolicyAll:
		return GroupPolicyAll
	case GroupPolicyDisabled:
		return GroupPolicyDisabled
	default:
		return GroupPolicyMention
	}
}

// EffectiveSessionScope returns the effective session scope (default "thread").
func (c *ChannelConfig) EffectiveSessionScope() string {
	if c != nil && strings.ToLower(strings.TrimSpace(c.SessionScope)) == ChannelSessionScopeChat {
		return ChannelSessionScopeChat
	}
	return ChannelSessionScopeThread
}

// EffectiveMode returns the effective Feishu transport mode (default "websocket").
func (c *ChannelConfig) EffectiveMode() string {
	if c != nil && NormalizeChannelMode(c.Mode) == ChannelModeWebhook {
		return ChannelModeWebhook
	}
	return ChannelModeWebSocket
}

// EffectiveApprovalTimeout returns the approval timeout (default 5m).
func (c *ChannelConfig) EffectiveApprovalTimeout() time.Duration {
	if c != nil && c.ApprovalTimeout > 0 {
		return c.ApprovalTimeout
	}
	return 5 * time.Minute
}

// EffectiveFeishuBaseURL returns the Feishu/Lark Open API base URL without trailing slash.
func (c *ChannelConfig) EffectiveFeishuBaseURL() string {
	d := ""
	if c != nil {
		d = strings.TrimSpace(c.Domain)
	}
	switch strings.ToLower(d) {
	case "", "feishu":
		return "https://open.feishu.cn"
	case "lark":
		return "https://open.larksuite.com"
	default:
		return strings.TrimRight(d, "/")
	}
}

// EffectiveWeComWSURL returns the WeCom AI Bot WebSocket endpoint URL.
func (c *ChannelConfig) EffectiveWeComWSURL() string {
	if c != nil && strings.TrimSpace(c.WSURL) != "" {
		return strings.TrimSpace(c.WSURL)
	}
	return "wss://openws.work.weixin.qq.com"
}

// EffectiveDingTalkAPIURL returns the DingTalk New OpenAPI base URL without trailing slash.
func (c *ChannelConfig) EffectiveDingTalkAPIURL() string {
	if c != nil && strings.TrimSpace(c.APIURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.APIURL), "/")
	}
	return "https://api.dingtalk.com"
}

// EffectiveDingTalkOAPIURL returns the DingTalk OAPI base URL without trailing slash.
func (c *ChannelConfig) EffectiveDingTalkOAPIURL() string {
	if c != nil && strings.TrimSpace(c.OAPIURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.OAPIURL), "/")
	}
	return "https://oapi.dingtalk.com"
}

// EffectiveDingTalkRobotCode returns the DingTalk robotCode (defaulting to ClientID).
func (c *ChannelConfig) EffectiveDingTalkRobotCode() string {
	if c == nil {
		return ""
	}
	if rc := strings.TrimSpace(c.RobotCode); rc != "" {
		return rc
	}
	return strings.TrimSpace(c.ClientID)
}

// EffectiveDingTalkCardTemplateKey returns the Markdown variable key for DingTalk AI Card streaming.
func (c *ChannelConfig) EffectiveDingTalkCardTemplateKey() string {
	if c != nil && strings.TrimSpace(c.CardTemplateKey) != "" {
		return strings.TrimSpace(c.CardTemplateKey)
	}
	return "content"
}

// EffectiveWebhookPath returns the normalized HTTP webhook route path.
func (c *ChannelConfig) EffectiveWebhookPath() string {
	if c == nil {
		return ""
	}
	p := strings.TrimSpace(c.WebhookPath)
	if p == "" {
		p = "/channels/" + c.Name + "/webhook"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// EffectivePathPrefix returns the normalized HTTP channel path prefix (without trailing slash).
func (c *ChannelConfig) EffectivePathPrefix() string {
	if c == nil {
		return ""
	}
	p := strings.TrimSpace(c.PathPrefix)
	if p == "" {
		p = "/channels/" + c.Name
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	cleaned := path.Clean(p)
	if cleaned == "/" {
		return ""
	}
	return strings.TrimRight(cleaned, "/")
}

// AllowsUser reports whether senderID is permitted by AllowUsers.
// Empty AllowUsers permits everyone ONLY when no allow_users entries were configured;
// if allow_users was configured (RawAllowUsers non-empty) and resolved to empty, it fails closed.
func (c *ChannelConfig) AllowsUser(senderID string) bool {
	if c == nil {
		return true
	}
	if len(c.AllowUsers) == 0 {
		return len(c.RawAllowUsers) == 0
	}
	if slices.Contains(c.AllowUsers, "*") {
		return true
	}
	return slices.Contains(c.AllowUsers, senderID)
}

// AllowsChat reports whether chatID is permitted by AllowChats.
// Empty AllowChats permits all chats ONLY when no allow_chats entries were configured;
// if allow_chats was configured (RawAllowChats non-empty) and resolved to empty, it fails closed.
func (c *ChannelConfig) AllowsChat(chatID string) bool {
	if c == nil {
		return true
	}
	if len(c.AllowChats) == 0 {
		return len(c.RawAllowChats) == 0
	}
	if slices.Contains(c.AllowChats, "*") {
		return true
	}
	return slices.Contains(c.AllowChats, chatID)
}

// AllowsApprover reports whether operatorID is permitted to approve a tool call.
// If approval_users was configured in front matter (RawApprovalUsers non-empty) and
// resolved to empty, group approval fails closed rather than falling back to requester-only.
func (c *ChannelConfig) AllowsApprover(operatorID, requesterID string, isGroup bool) bool {
	op := strings.TrimSpace(operatorID)
	if op == "" {
		return false
	}
	req := strings.TrimSpace(requesterID)
	if !isGroup {
		return req != "" && op == req
	}
	if c != nil && (len(c.ApprovalUsers) > 0 || len(c.RawApprovalUsers) > 0) {
		if len(c.ApprovalUsers) == 0 {
			return false
		}
		return slices.Contains(c.ApprovalUsers, "*") || slices.Contains(c.ApprovalUsers, op)
	}
	return req != "" && op == req
}

// TargetSummary returns a concise secret-safe endpoint/mode summary for CLI tables.
func (c *ChannelConfig) TargetSummary() string {
	if c == nil {
		return ""
	}
	switch c.Type {
	case ChannelTypeFeishu:
		mode := c.EffectiveMode()
		if mode == ChannelModeWebhook {
			return fmt.Sprintf("webhook %s", c.EffectiveWebhookPath())
		}
		dom := strings.TrimSpace(c.Domain)
		if dom == "" {
			dom = "feishu"
		} else if !strings.EqualFold(dom, "feishu") && !strings.EqualFold(dom, "lark") {
			dom = RedactURL(dom)
		}
		return fmt.Sprintf("websocket (%s)", dom)
	case ChannelTypeWeCom:
		ws := strings.TrimSpace(c.WSURL)
		if ws == "" {
			return "websocket (wecom aibot)"
		}
		return fmt.Sprintf("websocket (%s)", RedactURL(ws))
	case ChannelTypeDingTalk:
		api := strings.TrimSpace(c.APIURL)
		if api == "" {
			return "stream (dingtalk)"
		}
		return fmt.Sprintf("stream (%s)", RedactURL(api))
	case ChannelTypeHTTP:
		p := c.EffectivePathPrefix()
		if p == "" {
			p = "/"
		}
		if strings.TrimSpace(c.AuthToken) != "" {
			return p + " (bearer auth)"
		}
		if strings.TrimSpace(c.RawAuthToken) != "" {
			return p + " (auth unresolved)"
		}
		return p
	default:
		return c.Type
	}
}

// Registry contains all configurations loaded from the weft root directory.
type Registry struct {
	RootDir     string
	Models      map[string]*ModelConfig
	Agents      map[string]*AgentConfig
	Skills      map[string]*SkillConfig
	MCPServers  map[string]*MCPServerConfig
	Channels    map[string]*ChannelConfig
	Diagnostics []Diagnostic
	dotEnv      map[string]string
}

// EnvLookup returns a system-level environment lookup function (OS env > ./.env)
// matching the lookup used when loading this Registry.
func (r *Registry) EnvLookup() func(string) (string, bool) {
	if r == nil {
		return dotenv.Lookup(nil)
	}
	return dotenv.Lookup(r.dotEnv)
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

// MCPServerNames returns all discovered MCP server names sorted lexicographically.
func (r *Registry) MCPServerNames() []string {
	names := make([]string, 0, len(r.MCPServers))
	for k := range r.MCPServers {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// ChannelNames returns all discovered channel names sorted lexicographically.
func (r *Registry) ChannelNames() []string {
	names := make([]string, 0, len(r.Channels))
	for k := range r.Channels {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// ExplicitDefaultModel returns the model explicitly marked default: true in front matter, if any.
func (r *Registry) ExplicitDefaultModel() (*ModelConfig, bool) {
	for _, n := range r.ModelNames() {
		if r.Models[n].Default {
			return r.Models[n], true
		}
	}
	return nil, false
}

// DefaultModelName returns the name of the model marked default: true, or the first model if none marked.
func (r *Registry) DefaultModelName() string {
	if m, ok := r.ExplicitDefaultModel(); ok {
		return m.Name
	}
	names := r.ModelNames()
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

// DefaultAgentName returns the name of the agent marked default: true, or "default" if present.
func (r *Registry) DefaultAgentName() string {
	for _, n := range r.AgentNames() {
		if r.Agents[n].Default {
			return n
		}
	}
	if _, ok := r.Agents["default"]; ok {
		return "default"
	}
	return ""
}

// ResolveAgent resolves an agent in priority order:
// explicit name > agent with default: true > ./agents/default.md > built-in fallback agent.
func (r *Registry) ResolveAgent(name string) (*AgentConfig, error) {
	if name != "" {
		ag, ok := r.Agents[name]
		if !ok {
			return nil, fmt.Errorf("agent %q not found (available: %s)", name, strings.Join(r.AgentNames(), ", "))
		}
		return ag, nil
	}
	if def := r.DefaultAgentName(); def != "" {
		return r.Agents[def], nil
	}
	return &AgentConfig{
		Name:        "default",
		Description: "Built-in default agent",
		MaxTurns:    50,
	}, nil
}

// ResolveModel resolves the model bound to agent.
// If agent specifies a model in front matter, that model is required;
// otherwise the default model (default: true, or first sorted model) is assigned automatically.
func (r *Registry) ResolveModel(agent *AgentConfig) (*ModelConfig, error) {
	if len(r.Models) == 0 {
		return nil, fmt.Errorf("no models found in ./models; run `weft setup` or create ./models/<name>.md")
	}
	if agent != nil && agent.Model != "" {
		m, ok := r.Models[agent.Model]
		if !ok {
			return nil, fmt.Errorf("agent %q references unknown model %q (available: %s)", agent.Name, agent.Model, strings.Join(r.ModelNames(), ", "))
		}
		return m, nil
	}
	if def := r.DefaultModelName(); def != "" {
		return r.Models[def], nil
	}
	names := r.ModelNames()
	return r.Models[names[0]], nil
}

var builtinToolNames = map[string]bool{
	"*":                true,
	"read_file":        true,
	"write_file":       true,
	"edit_file":        true,
	"glob":             true,
	"grep":             true,
	"bash":             true,
	"load_skill":       true,
	"delegate_agent":   true,
	"request_approval": true,
}

// Validate runs cross-reference and configuration integrity checks and returns all diagnostics.
func (r *Registry) Validate() []Diagnostic {
	diags := append([]Diagnostic(nil), r.Diagnostics...)

	if len(r.Models) == 0 {
		diags = append(diags, Diagnostic{
			Severity: "error",
			Message:  "no models configured in ./models/",
		})
	}

	var defaultModels []string
	for _, name := range r.ModelNames() {
		m := r.Models[name]
		if m.Default {
			defaultModels = append(defaultModels, name)
		}
		if !IsValidProvider(m.Provider) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has unsupported provider %q (expected openai|openai-responses|anthropic|gemini)", name, m.Provider),
			})
		}
		if rawU := strings.TrimSpace(m.URL); rawU != "" {
			if u, err := url.Parse(rawU); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     m.SourcePath,
					Message:  fmt.Sprintf("model %q has invalid url %q (expected http(s) URL)", name, RedactURL(rawU)),
				})
			}
		}
		if m.MaxTokens < 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has negative max_tokens (%d)", name, m.MaxTokens),
			})
		}
		if m.ContextWindow < 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has negative context_window (%d)", name, m.ContextWindow),
			})
		}
		if m.Temperature != nil && (*m.Temperature < 0 || *m.Temperature > 2) {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has unusual temperature (%g; expected 0..2)", name, *m.Temperature),
			})
		}
		if m.TopP != nil && (*m.TopP < 0 || *m.TopP > 1) {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q has invalid top_p (%g; expected 0..1)", name, *m.TopP),
			})
		}
		if looksLikeHardcodedSecret(m.RawAPIKey) {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     m.SourcePath,
				Message:  fmt.Sprintf("model %q appears to contain a hardcoded api_key; use ${ENV_VAR} and store secrets in ./.env", name),
			})
		}
		mHeaderKeys := make([]string, 0, len(m.RawHeaders))
		for k := range m.RawHeaders {
			mHeaderKeys = append(mHeaderKeys, k)
		}
		slices.Sort(mHeaderKeys)
		for _, k := range mHeaderKeys {
			if looksLikeHardcodedSecret(m.RawHeaders[k]) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     m.SourcePath,
					Message:  fmt.Sprintf("model %q header %q appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name, k),
				})
			}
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
	if len(defaultModels) > 1 {
		diags = append(diags, Diagnostic{
			Severity: "warning",
			Message:  fmt.Sprintf("multiple models marked default: true (%s); %q will be used", strings.Join(defaultModels, ", "), defaultModels[0]),
		})
	}
	hasDefaultModel := len(defaultModels) > 0
	if len(r.Models) > 0 && !hasDefaultModel && len(r.Agents) == 0 {
		diags = append(diags, Diagnostic{
			Severity: "warning",
			Message:  "no model in ./models/ is marked default: true",
		})
	}

	var defaultAgents []string
	for _, name := range r.AgentNames() {
		ag := r.Agents[name]
		if ag.Default {
			defaultAgents = append(defaultAgents, name)
		}
		if ag.Model != "" {
			if _, ok := r.Models[ag.Model]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown model %q", name, ag.Model),
				})
			}
		} else if !hasDefaultModel {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q does not specify a model and no model in ./models/ is marked default: true", name),
			})
		}
		if ag.MaxTurns < 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q has negative max_turns (%d)", name, ag.MaxTurns),
			})
		}
		if ag.Thinking != nil && ag.Thinking.BudgetTokens < 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q has negative thinking.budget_tokens (%d)", name, ag.Thinking.BudgetTokens),
			})
		}
		for _, tname := range ag.Tools {
			if _, err := path.Match(tname, ""); err != nil {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q has invalid glob pattern %q in tools: %v", name, tname, err),
				})
				continue
			}
			if !matchesKnownToolPattern(tname) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown tool %q in tools", name, tname),
				})
			}
		}
		for _, tname := range ag.DisallowedTools {
			if _, err := path.Match(tname, ""); err != nil {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q has invalid glob pattern %q in disallowed_tools: %v", name, tname, err),
				})
				continue
			}
			if !matchesKnownToolPattern(tname) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown tool %q in disallowed_tools", name, tname),
				})
			}
		}
		for _, sub := range ag.Subagents {
			if sub == "*" {
				continue
			}
			if sub == name {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q lists itself in subagents", name),
				})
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
		for _, srv := range ag.MCPServers {
			if srv == "*" {
				continue
			}
			if _, ok := r.MCPServers[srv]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ag.SourcePath,
					Message:  fmt.Sprintf("agent %q references unknown mcp_server %q", name, srv),
				})
			}
		}
		if len(ag.RawApprovalUsers) > 0 && len(ag.ApprovalUsers) == 0 {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q approval_users resolved to empty (check ./.env or OS env; request_approval will fail closed)", name),
			})
		} else if slices.Contains(ag.ApprovalUsers, "*") {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q approval_users must contain explicit user IDs, not \"*\"", name),
			})
		}
		if ag.HasApprovalUsers() && !ag.AllowsTool("request_approval") {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q configures approval_users, but tool \"request_approval\" is not allowed by tools/disallowed_tools", name),
			})
		}
		for _, envVar := range ag.MissingEnvVars {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     ag.SourcePath,
				Message:  fmt.Sprintf("agent %q references unset environment variable ${%s}", name, envVar),
			})
		}
	}
	if len(defaultAgents) > 1 {
		diags = append(diags, Diagnostic{
			Severity: "warning",
			Message:  fmt.Sprintf("multiple agents marked default: true (%s); %q will be used", strings.Join(defaultAgents, ", "), defaultAgents[0]),
		})
	}
	if len(r.Agents) > 0 && r.DefaultAgentName() == "" {
		diags = append(diags, Diagnostic{
			Severity: "warning",
			Message:  "no agent in ./agents/ is marked default: true (or named default)",
		})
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
		diags = append(diags, validateUserEnvSpecs("skill", name, sk.FilePath, sk.UserEnv)...)
	}

	for _, name := range r.MCPServerNames() {
		srv := r.MCPServers[name]
		diags = append(diags, validateUserEnvSpecs("mcp_server", name, srv.SourcePath, srv.UserEnv)...)
		if !IsValidMCPTransport(srv.Transport) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     srv.SourcePath,
				Message:  fmt.Sprintf("mcp_server %q has unsupported transport %q (expected stdio|sse|streamable-http)", name, srv.Transport),
			})
		} else {
			switch srv.Transport {
			case MCPTransportStdio:
				if strings.TrimSpace(srv.Command) == "" && !srv.HasUserEnvPlaceholder(srv.RawCommand) {
					diags = append(diags, Diagnostic{
						Severity: "error",
						File:     srv.SourcePath,
						Message:  fmt.Sprintf("mcp_server %q with transport stdio requires a non-empty command", name),
					})
				}
			case MCPTransportSSE, MCPTransportStreamableHTTP:
				if srv.HasUserEnvPlaceholder(srv.RawURL) {
					trimmedRaw := strings.TrimSpace(srv.RawURL)
					if !strings.HasPrefix(trimmedRaw, "http://") && !strings.HasPrefix(trimmedRaw, "https://") {
						diags = append(diags, Diagnostic{
							Severity: "error",
							File:     srv.SourcePath,
							Message:  fmt.Sprintf("mcp_server %q with transport %s requires a valid http(s) url", name, srv.Transport),
						})
					}
				} else {
					u, err := url.Parse(strings.TrimSpace(srv.URL))
					if err != nil || u.Scheme == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
						diags = append(diags, Diagnostic{
							Severity: "error",
							File:     srv.SourcePath,
							Message:  fmt.Sprintf("mcp_server %q with transport %s requires a valid http(s) url", name, srv.Transport),
						})
					}
				}
			}
		}
		if !IsValidMCPApproval(srv.Approval) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     srv.SourcePath,
				Message:  fmt.Sprintf("mcp_server %q has invalid approval %q (expected ask|always|never)", name, srv.Approval),
			})
		}
		if !IsValidMCPScope(srv.Scope) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     srv.SourcePath,
				Message:  fmt.Sprintf("mcp_server %q has invalid scope %q (expected user|session)", name, srv.Scope),
			})
		}
		for _, pat := range srv.Tools {
			if _, err := path.Match(pat, ""); err != nil {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     srv.SourcePath,
					Message:  fmt.Sprintf("mcp_server %q has invalid glob pattern %q in tools: %v", name, pat, err),
				})
			}
		}
		for _, pat := range srv.DisallowedTools {
			if _, err := path.Match(pat, ""); err != nil {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     srv.SourcePath,
					Message:  fmt.Sprintf("mcp_server %q has invalid glob pattern %q in disallowed_tools: %v", name, pat, err),
				})
			}
		}
		if srv.Transport == MCPTransportStdio && len(srv.UserEnv) > 0 && len(srv.RawArgs) > 0 {
			warnedArgSecrets := make(map[string]bool)
			for _, spec := range srv.UserEnv {
				if !spec.Secret || spec.Name == "" || warnedArgSecrets[spec.Name] {
					continue
				}
				for _, arg := range srv.RawArgs {
					if dotenv.ReferencesVar(arg, spec.Name) {
						warnedArgSecrets[spec.Name] = true
						diags = append(diags, Diagnostic{
							Severity: "warning",
							File:     srv.SourcePath,
							Message:  fmt.Sprintf("mcp_server %q references secret user_env %q in stdio args (visible in process cmdline); pass via env instead", name, spec.Name),
						})
						break
					}
				}
			}
		}
		for _, arg := range srv.RawArgs {
			if looksLikeHardcodedSecret(arg) && !srv.HasUserEnvPlaceholder(arg) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     srv.SourcePath,
					Message:  fmt.Sprintf("mcp_server %q args appear to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name),
				})
				break
			}
		}
		headerKeys := make([]string, 0, len(srv.RawHeaders))
		for k := range srv.RawHeaders {
			headerKeys = append(headerKeys, k)
		}
		slices.Sort(headerKeys)
		for _, k := range headerKeys {
			if looksLikeHardcodedSecret(srv.RawHeaders[k]) && !srv.HasUserEnvPlaceholder(srv.RawHeaders[k]) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     srv.SourcePath,
					Message:  fmt.Sprintf("mcp_server %q header %q appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name, k),
				})
			}
		}
		envKeys := make([]string, 0, len(srv.RawEnv))
		for k := range srv.RawEnv {
			envKeys = append(envKeys, k)
		}
		slices.Sort(envKeys)
		for _, k := range envKeys {
			if looksLikeHardcodedSecret(srv.RawEnv[k]) && !srv.HasUserEnvPlaceholder(srv.RawEnv[k]) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     srv.SourcePath,
					Message:  fmt.Sprintf("mcp_server %q env %q appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name, k),
				})
			}
		}
		declaredUserEnv := srv.DeclaredUserEnvSet()
		for _, envVar := range srv.MissingEnvVars {
			if declaredUserEnv[envVar] {
				continue
			}
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     srv.SourcePath,
				Message:  fmt.Sprintf("mcp_server %q references unset environment variable ${%s}", name, envVar),
			})
		}
	}

	// Validate channels and detect conflicting HTTP routes (including /healthz and sub-routes)
	// or duplicate bot credentials among enabled channels.
	type registeredRoute struct {
		pattern string
		owner   string
	}
	httpRoutes := []registeredRoute{{pattern: "/healthz", owner: "built-in /healthz"}}
	registerHTTPRoute := func(file, chName, field, pattern string) {
		for _, prev := range httpRoutes {
			conflict := prev.pattern == pattern ||
				(strings.HasSuffix(prev.pattern, "/") && strings.HasPrefix(pattern, prev.pattern)) ||
				(strings.HasSuffix(pattern, "/") && strings.HasPrefix(prev.pattern, pattern))
			if conflict {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     file,
					Message:  fmt.Sprintf("channel %q %s %q conflicts with %s (%q)", chName, field, pattern, prev.owner, prev.pattern),
				})
				return
			}
		}
		httpRoutes = append(httpRoutes, registeredRoute{pattern: pattern, owner: fmt.Sprintf("channel %q", chName)})
	}
	feishuApps := make(map[string]string)   // app_id -> channel name
	wecomBots := make(map[string]string)    // bot_id -> channel name
	dingtalkApps := make(map[string]string) // client_id -> channel name
	for _, name := range r.ChannelNames() {
		ch := r.Channels[name]
		credSeverity := "error"
		if !ch.Enabled {
			credSeverity = "warning"
		}
		if !IsValidChannelType(ch.Type) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ch.SourcePath,
				Message:  fmt.Sprintf("channel %q has unsupported type %q (expected feishu|wecom|dingtalk|http)", name, ch.Type),
			})
		}
		for _, pair := range []struct {
			field string
			val   string
		}{
			{"approval", ch.Approval},
			{"dm_approval", ch.DMApproval},
			{"group_approval", ch.GroupApproval},
		} {
			if !IsValidChannelApproval(pair.val) {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q has invalid %s %q (expected ask|auto|readonly)", name, pair.field, pair.val),
				})
			}
		}
		if !IsValidGroupPolicy(ch.GroupPolicy) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ch.SourcePath,
				Message:  fmt.Sprintf("channel %q has invalid group_policy %q (expected mention|all|disabled)", name, ch.GroupPolicy),
			})
		}
		if !IsValidChannelSessionScope(ch.SessionScope) {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     ch.SourcePath,
				Message:  fmt.Sprintf("channel %q has invalid session_scope %q (expected thread|chat)", name, ch.SessionScope),
			})
		}
		if ch.Agent != "" {
			if _, ok := r.Agents[ch.Agent]; !ok {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q agent references unknown agent %q", name, ch.Agent),
				})
			}
		} else if len(r.Agents) > 0 && r.DefaultAgentName() == "" {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     ch.SourcePath,
				Message:  fmt.Sprintf("channel %q omits agent and no default agent exists in ./agents/; will use built-in fallback agent", name),
			})
		}

		for _, listCheck := range []struct {
			field    string
			raw      []string
			resolved []string
		}{
			{"allow_users", ch.RawAllowUsers, ch.AllowUsers},
			{"allow_chats", ch.RawAllowChats, ch.AllowChats},
			{"approval_users", ch.RawApprovalUsers, ch.ApprovalUsers},
		} {
			if len(listCheck.raw) == 0 {
				continue
			}
			if len(listCheck.resolved) == 0 {
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q %s resolved to empty (check ./.env or OS env; access will fail closed)", name, listCheck.field),
				})
			} else if len(listCheck.resolved) < len(listCheck.raw) {
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q %s contains unresolved or empty entries (check ./.env or OS env)", name, listCheck.field),
				})
			}
		}

		switch ch.Type {
		case ChannelTypeFeishu:
			if m := NormalizeChannelMode(ch.Mode); m != "" && m != ChannelModeWebSocket && m != ChannelModeWebhook {
				diags = append(diags, Diagnostic{
					Severity: "error",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q has unsupported feishu mode %q (expected websocket|webhook)", name, ch.Mode),
				})
			}
			if dom := strings.TrimSpace(ch.Domain); dom != "" && !strings.EqualFold(dom, "feishu") && !strings.EqualFold(dom, "lark") {
				if u, err := url.Parse(dom); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					diags = append(diags, Diagnostic{
						Severity: "error",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("channel %q has invalid domain %q (expected feishu|lark|http(s) URL)", name, RedactURL(dom)),
					})
				}
			}
			if strings.TrimSpace(ch.AppID) == "" {
				msg := fmt.Sprintf("feishu channel %q requires app_id", name)
				if strings.TrimSpace(ch.RawAppID) != "" {
					msg = fmt.Sprintf("feishu channel %q app_id %q resolved to empty", name, ch.RawAppID)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			if strings.TrimSpace(ch.AppSecret) == "" {
				msg := fmt.Sprintf("feishu channel %q requires app_secret", name)
				if strings.TrimSpace(ch.RawAppSecret) != "" {
					msg = fmt.Sprintf("feishu channel %q app_secret %q resolved to empty", name, ch.RawAppSecret)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			for _, sec := range []struct{ field, raw string }{
				{"app_secret", ch.RawAppSecret},
				{"encrypt_key", ch.RawEncryptKey},
				{"verify_token", ch.RawVerifyToken},
			} {
				if looksLikeChannelSecret(sec.raw) {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("channel %q %s appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name, sec.field),
					})
				}
			}
			if ch.EffectiveMode() == ChannelModeWebhook {
				if strings.TrimSpace(ch.RawVerifyToken) != "" && strings.TrimSpace(ch.VerifyToken) == "" {
					diags = append(diags, Diagnostic{
						Severity: credSeverity,
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("feishu webhook channel %q verify_token %q resolved to empty", name, ch.RawVerifyToken),
					})
				}
				if strings.TrimSpace(ch.RawEncryptKey) != "" && strings.TrimSpace(ch.EncryptKey) == "" {
					diags = append(diags, Diagnostic{
						Severity: credSeverity,
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("feishu webhook channel %q encrypt_key %q resolved to empty", name, ch.RawEncryptKey),
					})
				}
				if ch.Enabled && strings.TrimSpace(ch.RawVerifyToken) == "" && strings.TrimSpace(ch.VerifyToken) == "" &&
					strings.TrimSpace(ch.RawEncryptKey) == "" && strings.TrimSpace(ch.EncryptKey) == "" {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("feishu webhook channel %q sets neither verify_token nor encrypt_key (unauthenticated webhook)", name),
					})
				}
			}
			if ch.Enabled && ch.AppID != "" {
				if prev, exists := feishuApps[ch.AppID]; exists {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("feishu channel %q shares the same app_id as channel %q", name, prev),
					})
				} else {
					feishuApps[ch.AppID] = name
				}
			}
			if ch.Enabled && ch.EffectiveMode() == ChannelModeWebhook {
				registerHTTPRoute(ch.SourcePath, name, "webhook_path", ch.EffectiveWebhookPath())
			}

		case ChannelTypeWeCom:
			if ws := strings.TrimSpace(ch.WSURL); ws != "" {
				if u, err := url.Parse(ws); err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
					diags = append(diags, Diagnostic{
						Severity: "error",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("wecom channel %q has invalid ws_url %q (expected ws(s) URL)", name, RedactURL(ws)),
					})
				}
			}
			if strings.TrimSpace(ch.BotID) == "" {
				msg := fmt.Sprintf("wecom channel %q requires bot_id", name)
				if strings.TrimSpace(ch.RawBotID) != "" {
					msg = fmt.Sprintf("wecom channel %q bot_id %q resolved to empty", name, ch.RawBotID)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			if strings.TrimSpace(ch.Secret) == "" {
				msg := fmt.Sprintf("wecom channel %q requires secret", name)
				if strings.TrimSpace(ch.RawSecret) != "" {
					msg = fmt.Sprintf("wecom channel %q secret %q resolved to empty", name, ch.RawSecret)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			if looksLikeChannelSecret(ch.RawSecret) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q secret appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name),
				})
			}
			if ch.Enabled && ch.BotID != "" {
				if prev, exists := wecomBots[ch.BotID]; exists {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("wecom channel %q shares the same bot_id as channel %q", name, prev),
					})
				} else {
					wecomBots[ch.BotID] = name
				}
			}

		case ChannelTypeDingTalk:
			for _, uCheck := range []struct{ field, raw string }{
				{"api_url", ch.APIURL},
				{"oapi_url", ch.OAPIURL},
			} {
				if v := strings.TrimSpace(uCheck.raw); v != "" {
					if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
						diags = append(diags, Diagnostic{
							Severity: "error",
							File:     ch.SourcePath,
							Message:  fmt.Sprintf("dingtalk channel %q has invalid %s %q (expected http(s) URL)", name, uCheck.field, RedactURL(v)),
						})
					}
				}
			}
			if strings.TrimSpace(ch.ClientID) == "" {
				msg := fmt.Sprintf("dingtalk channel %q requires client_id", name)
				if strings.TrimSpace(ch.RawClientID) != "" {
					msg = fmt.Sprintf("dingtalk channel %q client_id %q resolved to empty", name, ch.RawClientID)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			if strings.TrimSpace(ch.ClientSecret) == "" {
				msg := fmt.Sprintf("dingtalk channel %q requires client_secret", name)
				if strings.TrimSpace(ch.RawClientSecret) != "" {
					msg = fmt.Sprintf("dingtalk channel %q client_secret %q resolved to empty", name, ch.RawClientSecret)
				}
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  msg,
				})
			}
			if looksLikeChannelSecret(ch.RawClientSecret) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q client_secret appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name),
				})
			}
			if ch.Enabled && ch.ClientID != "" {
				if prev, exists := dingtalkApps[ch.ClientID]; exists {
					diags = append(diags, Diagnostic{
						Severity: "warning",
						File:     ch.SourcePath,
						Message:  fmt.Sprintf("dingtalk channel %q shares the same client_id as channel %q", name, prev),
					})
				} else {
					dingtalkApps[ch.ClientID] = name
				}
			}

		case ChannelTypeHTTP:
			if looksLikeChannelSecret(ch.RawAuthToken) {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("channel %q auth_token appears to contain a hardcoded secret; use ${ENV_VAR} and store secrets in ./.env", name),
				})
			}
			if strings.TrimSpace(ch.RawAuthToken) != "" && strings.TrimSpace(ch.AuthToken) == "" {
				diags = append(diags, Diagnostic{
					Severity: credSeverity,
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("http channel %q auth_token %q resolved to empty (check ./.env or OS env)", name, ch.RawAuthToken),
				})
			} else if ch.Enabled && strings.TrimSpace(ch.RawAuthToken) == "" && strings.TrimSpace(ch.AuthToken) == "" {
				diags = append(diags, Diagnostic{
					Severity: "warning",
					File:     ch.SourcePath,
					Message:  fmt.Sprintf("http channel %q has no auth_token configured (unauthenticated HTTP API)", name),
				})
			}
			if ch.Enabled {
				prefix := ch.EffectivePathPrefix()
				for _, sub := range []string{"/turns", "/runs/", "/files", "/threads/reset"} {
					registerHTTPRoute(ch.SourcePath, name, "path_prefix", prefix+sub)
				}
			}
		}

		for _, envVar := range ch.MissingEnvVars {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     ch.SourcePath,
				Message:  fmt.Sprintf("channel %q references unset environment variable ${%s}", name, envVar),
			})
		}
	}

	return diags
}

func matchesKnownToolPattern(pat string) bool {
	if builtinToolNames[pat] || strings.HasPrefix(pat, "mcp__") || strings.HasPrefix(pat, "channel__") {
		return true
	}
	if strings.ContainsAny(pat, "*?[") {
		for known := range builtinToolNames {
			if known == "*" {
				continue
			}
			if matched, err := path.Match(pat, known); err == nil && matched {
				return true
			}
		}
		if matched, err := path.Match(pat, "mcp__server__tool"); err == nil && matched {
			return true
		}
		if matched, err := path.Match(pat, "channel__send_file"); err == nil && matched {
			return true
		}
	}
	return false
}

func validateUserEnvSpecs(kind, owner, file string, specs []UserEnvSpec) []Diagnostic {
	if len(specs) == 0 {
		return nil
	}
	var diags []Diagnostic
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if err := dotenv.ValidateUserEnvKey(spec.Name); err != nil {
			diags = append(diags, Diagnostic{
				Severity: "error",
				File:     file,
				Message:  fmt.Sprintf("%s %q has invalid user_env entry: %v", kind, owner, err),
			})
			continue
		}
		if seen[spec.Name] {
			diags = append(diags, Diagnostic{
				Severity: "warning",
				File:     file,
				Message:  fmt.Sprintf("%s %q declares duplicate user_env %q", kind, owner, spec.Name),
			})
			continue
		}
		seen[spec.Name] = true
	}
	return diags
}

func looksLikeChannelSecret(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "${") {
		return false
	}
	return true
}

func looksLikeHardcodedSecret(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "${") {
		return false
	}
	for _, prefix := range []string{
		"sk-", "AIza", "xai-", "gsk_", "ghp_", "gho_", "github_pat_", "glpat-", "xoxb-", "xoxp-", "Bearer ", "Basic ",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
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
