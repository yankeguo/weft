package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/frontmatter"
	"go.yaml.in/yaml/v4"
)

// IsWeftRoot reports whether dir looks like a weft root directory
// (containing at least one of ./models, ./agents, ./skills, ./mcp_servers, or ./channels).
func IsWeftRoot(dir string) bool {
	return dirExists(filepath.Join(dir, "models")) ||
		dirExists(filepath.Join(dir, "agents")) ||
		dirExists(filepath.Join(dir, "skills")) ||
		dirExists(filepath.Join(dir, "mcp_servers")) ||
		dirExists(filepath.Join(dir, "channels"))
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
		RootDir:    absRoot,
		Models:     make(map[string]*ModelConfig),
		Agents:     make(map[string]*AgentConfig),
		Skills:     make(map[string]*SkillConfig),
		MCPServers: make(map[string]*MCPServerConfig),
		Channels:   make(map[string]*ChannelConfig),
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
	reg.dotEnv = envMap
	lookup := dotenv.Lookup(envMap)

	loadModelsDir(reg, filepath.Join(absRoot, "models"), lookup)
	loadAgentsDir(reg, filepath.Join(absRoot, "agents"), lookup)
	loadSkillsDir(reg, filepath.Join(absRoot, "skills"))
	loadMCPServersDir(reg, filepath.Join(absRoot, "mcp_servers"), lookup)
	loadChannelsDir(reg, filepath.Join(absRoot, "channels"), lookup)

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

		fm, body, hasFM, unknownKeys, err := decodeFrontMatterWithUnknowns[rawModelFrontMatter](raw, nil)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if !hasFM {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: "model file is missing YAML front matter"})
			return nil
		}
		appendUnknownKeyDiagnostics(reg, "model", name, path, unknownKeys, nil)
		if prev, exists := reg.Models[name]; exists {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
				Severity: "warning",
				File:     path,
				Message:  fmt.Sprintf("duplicate model name %q (overrides %s)", name, RelDisplayPath(reg.RootDir, prev.SourcePath)),
			})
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
		rawHeaders := make(map[string]string, len(fm.Headers))
		for k, v := range fm.Headers {
			rawHeaders[k] = v
			ev, mh := dotenv.Expand(v, lookup)
			missing = append(missing, mh...)
			headers[k] = ev
		}

		var timeout time.Duration
		if strings.TrimSpace(fm.Timeout) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(fm.Timeout))
			if err != nil || d <= 0 {
				msg := fmt.Sprintf("invalid timeout %q: must be a positive duration", fm.Timeout)
				if err != nil {
					msg = fmt.Sprintf("invalid timeout %q: %v", fm.Timeout, err)
				}
				reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
					Severity: "error",
					File:     path,
					Message:  msg,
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
		} else if !thinking.Explicit && fm.Capabilities != nil && fm.Capabilities.Thinking != nil {
			thinking = ThinkingConfig{
				Enabled:  *fm.Capabilities.Thinking,
				Explicit: true,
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
			RawHeaders:     rawHeaders,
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
	MCPServers      []string        `yaml:"mcp_servers"`
	Subagents       []string        `yaml:"subagents"`
	ApprovalUsers   []string        `yaml:"approval_users"`
	MaxTurns        int             `yaml:"max_turns"`
	Temperature     *float64        `yaml:"temperature"`
}

func loadAgentsDir(reg *Registry, dir string, lookup func(string) (string, bool)) {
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
		fm, body, _, unknownKeys, err := decodeFrontMatterWithUnknowns[rawAgentFrontMatter](raw, nil)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		appendUnknownKeyDiagnostics(reg, "agent", name, path, unknownKeys, nil)
		if prev, exists := reg.Agents[name]; exists {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
				Severity: "warning",
				File:     path,
				Message:  fmt.Sprintf("duplicate agent name %q (overrides %s)", name, RelDisplayPath(reg.RootDir, prev.SourcePath)),
			})
		}

		var (
			approvalUsers    []string
			rawApprovalUsers []string
			missingEnvVars   []string
		)
		for _, it := range fm.ApprovalUsers {
			rawVal := strings.TrimSpace(it)
			if rawVal == "" {
				continue
			}
			rawApprovalUsers = append(rawApprovalUsers, rawVal)
			exp, m := dotenv.Expand(rawVal, lookup)
			missingEnvVars = append(missingEnvVars, m...)
			if ev := strings.TrimSpace(exp); ev != "" {
				approvalUsers = append(approvalUsers, ev)
			}
		}

		reg.Agents[name] = &AgentConfig{
			Name:             name,
			SourcePath:       path,
			Description:      strings.TrimSpace(fm.Description),
			Default:          fm.Default,
			Model:            strings.TrimSpace(fm.Model),
			Thinking:         fm.Thinking,
			Tools:            fm.Tools,
			DisallowedTools:  fm.DisallowedTools,
			Skills:           fm.Skills,
			MCPServers:       fm.MCPServers,
			Subagents:        fm.Subagents,
			ApprovalUsers:    dedupeStrings(approvalUsers),
			RawApprovalUsers: rawApprovalUsers,
			MissingEnvVars:   dedupeStrings(missingEnvVars),
			MaxTurns:         fm.MaxTurns,
			Temperature:      fm.Temperature,
			SystemPrompt:     strings.TrimSpace(body),
		}
		return nil
	})
}

type rawSkillFrontMatter struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	Metadata    map[string]any `yaml:"metadata"`
	UserEnv     UserEnvSpecs   `yaml:"user_env"`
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

		fm, body, _, unknownKeys, err := decodeFrontMatterWithUnknowns[rawSkillFrontMatter](raw, standardSkillExtraKeys)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: skillFile, Message: err.Error()})
			continue
		}

		name := strings.TrimSpace(fm.Name)
		if name == "" {
			name = entry.Name()
		}
		appendUnknownKeyDiagnostics(reg, "skill", name, skillFile, unknownKeys, nil)
		if prev, exists := reg.Skills[name]; exists {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
				Severity: "warning",
				File:     skillFile,
				Message:  fmt.Sprintf("duplicate skill name %q (overrides %s)", name, RelDisplayPath(reg.RootDir, prev.FilePath)),
			})
		}
		files := listCompanionFiles(skillDir)
		reg.Skills[name] = &SkillConfig{
			Name:        name,
			Description: strings.TrimSpace(fm.Description),
			Metadata:    fm.Metadata,
			UserEnv:     []UserEnvSpec(fm.UserEnv),
			BaseDir:     skillDir,
			FilePath:    skillFile,
			Body:        strings.TrimSpace(body),
			Files:       files,
		}
	}
}

type rawMCPServerFrontMatter struct {
	Description     string            `yaml:"description"`
	Transport       string            `yaml:"transport"`
	Type            string            `yaml:"type"`
	Protocol        string            `yaml:"protocol"`
	Enabled         *bool             `yaml:"enabled"`
	Timeout         string            `yaml:"timeout"`
	Command         string            `yaml:"command"`
	Args            []string          `yaml:"args"`
	Env             map[string]string `yaml:"env"`
	WorkDir         string            `yaml:"workdir"`
	URL             string            `yaml:"url"`
	Headers         map[string]string `yaml:"headers"`
	UserEnv         UserEnvSpecs      `yaml:"user_env"`
	Tools           []string          `yaml:"tools"`
	DisallowedTools []string          `yaml:"disallowed_tools"`
	Approval        string            `yaml:"approval"`
	Scope           string            `yaml:"scope"`
}

func loadMCPServersDir(reg *Registry, dir string, lookup func(string) (string, bool)) {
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
		fm, body, hasFM, unknownKeys, err := decodeFrontMatterWithUnknowns[rawMCPServerFrontMatter](raw, nil)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if !hasFM {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: "mcp_server file is missing YAML front matter"})
			return nil
		}
		appendUnknownKeyDiagnostics(reg, "mcp_server", name, path, unknownKeys, nil)
		if prev, exists := reg.MCPServers[name]; exists {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
				Severity: "warning",
				File:     path,
				Message:  fmt.Sprintf("duplicate mcp_server name %q (overrides %s)", name, RelDisplayPath(reg.RootDir, prev.SourcePath)),
			})
		}

		rawTransport := strings.TrimSpace(fm.Transport)
		if rawTransport == "" {
			rawTransport = strings.TrimSpace(fm.Type)
		}
		if rawTransport == "" {
			rawTransport = strings.TrimSpace(fm.Protocol)
		}
		transport := NormalizeMCPTransport(rawTransport)

		enabled := true
		if fm.Enabled != nil {
			enabled = *fm.Enabled
		}

		var timeout time.Duration
		if strings.TrimSpace(fm.Timeout) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(fm.Timeout))
			if err != nil || d <= 0 {
				msg := fmt.Sprintf("invalid timeout %q: must be a positive duration", fm.Timeout)
				if err != nil {
					msg = fmt.Sprintf("invalid timeout %q: %v", fm.Timeout, err)
				}
				reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
					Severity: "error",
					File:     path,
					Message:  msg,
				})
			} else {
				timeout = d
			}
		}

		var missing []string
		rawCmd := strings.TrimSpace(fm.Command)
		cmdExpanded, m1 := dotenv.Expand(rawCmd, lookup)
		missing = append(missing, m1...)
		rawURL := strings.TrimSpace(fm.URL)
		urlExpanded, m2 := dotenv.Expand(rawURL, lookup)
		missing = append(missing, m2...)
		rawWorkDir := strings.TrimSpace(fm.WorkDir)
		workDirExpanded, m3 := dotenv.Expand(rawWorkDir, lookup)
		missing = append(missing, m3...)

		argsExpanded := make([]string, 0, len(fm.Args))
		rawArgs := make([]string, 0, len(fm.Args))
		for _, a := range fm.Args {
			rawArgs = append(rawArgs, a)
			ea, ma := dotenv.Expand(a, lookup)
			missing = append(missing, ma...)
			argsExpanded = append(argsExpanded, ea)
		}

		envExpanded := make(map[string]string, len(fm.Env))
		rawEnv := make(map[string]string, len(fm.Env))
		for k, v := range fm.Env {
			rawEnv[k] = v
			ev, me := dotenv.Expand(v, lookup)
			missing = append(missing, me...)
			envExpanded[k] = ev
		}

		headersExpanded := make(map[string]string, len(fm.Headers))
		rawHeaders := make(map[string]string, len(fm.Headers))
		for k, v := range fm.Headers {
			rawHeaders[k] = v
			ev, mh := dotenv.Expand(v, lookup)
			missing = append(missing, mh...)
			headersExpanded[k] = ev
		}

		declaredUserEnv := make(map[string]bool, len(fm.UserEnv))
		for _, spec := range fm.UserEnv {
			if spec.Name != "" {
				declaredUserEnv[spec.Name] = true
			}
		}
		var filteredMissing []string
		for _, mv := range dedupeStrings(missing) {
			if !declaredUserEnv[mv] {
				filteredMissing = append(filteredMissing, mv)
			}
		}

		reg.MCPServers[name] = &MCPServerConfig{
			Name:            name,
			SourcePath:      path,
			Description:     strings.TrimSpace(fm.Description),
			Transport:       transport,
			Enabled:         enabled,
			Timeout:         timeout,
			Command:         cmdExpanded,
			RawCommand:      rawCmd,
			Args:            argsExpanded,
			RawArgs:         rawArgs,
			Env:             envExpanded,
			RawEnv:          rawEnv,
			WorkDir:         workDirExpanded,
			RawWorkDir:      rawWorkDir,
			URL:             urlExpanded,
			RawURL:          rawURL,
			Headers:         headersExpanded,
			RawHeaders:      rawHeaders,
			UserEnv:         []UserEnvSpec(fm.UserEnv),
			Tools:           fm.Tools,
			DisallowedTools: fm.DisallowedTools,
			Approval:        strings.ToLower(strings.TrimSpace(fm.Approval)),
			Scope:           strings.ToLower(strings.TrimSpace(fm.Scope)),
			MissingEnvVars:  filteredMissing,
			Instructions:    strings.TrimSpace(body),
		}
		return nil
	})
}

type rawChannelFrontMatter struct {
	Type            string   `yaml:"type"`
	Provider        string   `yaml:"provider"`
	Enabled         *bool    `yaml:"enabled"`
	Description     string   `yaml:"description"`
	Agent           string   `yaml:"agent"`
	Approval        string   `yaml:"approval"`
	DMApproval      string   `yaml:"dm_approval"`
	GroupApproval   string   `yaml:"group_approval"`
	GroupPolicy     string   `yaml:"group_policy"`
	SessionScope    string   `yaml:"session_scope"`
	AllowUsers      []string `yaml:"allow_users"`
	AllowChats      []string `yaml:"allow_chats"`
	ApprovalUsers   []string `yaml:"approval_users"`
	Streaming       *bool    `yaml:"streaming"`
	ApprovalTimeout string   `yaml:"approval_timeout"`

	// Feishu
	Mode        string `yaml:"mode"`
	Domain      string `yaml:"domain"`
	AppID       string `yaml:"app_id"`
	AppSecret   string `yaml:"app_secret"`
	EncryptKey  string `yaml:"encrypt_key"`
	VerifyToken string `yaml:"verify_token"`

	// WeCom AI Bot (WebSocket long connection)
	WSURL          string `yaml:"ws_url"`
	BotID          string `yaml:"bot_id"`
	Secret         string `yaml:"secret"`
	WelcomeMessage string `yaml:"welcome_message"`

	// DingTalk (Stream mode long connection)
	ClientID               string `yaml:"client_id"`
	ClientSecret           string `yaml:"client_secret"`
	RobotCode              string `yaml:"robot_code"`
	APIURL                 string `yaml:"api_url"`
	OAPIURL                string `yaml:"oapi_url"`
	CardTemplateID         string `yaml:"card_template_id"`
	CardTemplateKey        string `yaml:"card_template_key"`
	ApprovalCardTemplateID string `yaml:"approval_card_template_id"`

	// HTTP / Webhook
	WebhookPath string `yaml:"webhook_path"`
	PathPrefix  string `yaml:"path_prefix"`
	AuthToken   string `yaml:"auth_token"`
}

func loadChannelsDir(reg *Registry, dir string, lookup func(string) (string, bool)) {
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
		fm, body, hasFM, unknownKeys, err := decodeFrontMatterWithUnknowns[rawChannelFrontMatter](raw, nil)
		if err != nil {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: err.Error()})
			return nil
		}
		if !hasFM {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{Severity: "error", File: path, Message: "channel file is missing YAML front matter"})
			return nil
		}
		appendUnknownKeyDiagnostics(reg, "channel", name, path, unknownKeys, channelFieldHints)
		if prev, exists := reg.Channels[name]; exists {
			reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
				Severity: "warning",
				File:     path,
				Message:  fmt.Sprintf("duplicate channel name %q (overrides %s)", name, RelDisplayPath(reg.RootDir, prev.SourcePath)),
			})
		}

		rawType := strings.TrimSpace(fm.Type)
		if rawType == "" {
			rawType = strings.TrimSpace(fm.Provider)
		}
		chType := NormalizeChannelType(rawType)

		enabled := true
		if fm.Enabled != nil {
			enabled = *fm.Enabled
		}
		streaming := true
		if fm.Streaming != nil {
			streaming = *fm.Streaming
		}

		var approvalTimeout time.Duration
		if strings.TrimSpace(fm.ApprovalTimeout) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(fm.ApprovalTimeout))
			if err != nil || d <= 0 {
				msg := fmt.Sprintf("invalid approval_timeout %q: must be a positive duration", fm.ApprovalTimeout)
				if err != nil {
					msg = fmt.Sprintf("invalid approval_timeout %q: %v", fm.ApprovalTimeout, err)
				}
				reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
					Severity: "error",
					File:     path,
					Message:  msg,
				})
			} else {
				approvalTimeout = d
			}
		}

		var missing []string
		expand := func(v string) (string, string) {
			rawVal := strings.TrimSpace(v)
			exp, m := dotenv.Expand(rawVal, lookup)
			missing = append(missing, m...)
			return strings.TrimSpace(exp), rawVal
		}

		expandList := func(items []string) (resolved, rawOut []string) {
			if len(items) == 0 {
				return nil, nil
			}
			for _, it := range items {
				ev, rawVal := expand(it)
				if rawVal != "" {
					rawOut = append(rawOut, rawVal)
				}
				if ev != "" {
					resolved = append(resolved, ev)
				}
			}
			return resolved, rawOut
		}

		domainExp, _ := expand(fm.Domain)
		appIDExp, rawAppID := expand(fm.AppID)
		appSecretExp, rawAppSecret := expand(fm.AppSecret)
		encryptKeyExp, rawEncryptKey := expand(fm.EncryptKey)
		verifyTokenExp, rawVerifyToken := expand(fm.VerifyToken)

		wsURLExp, _ := expand(fm.WSURL)
		botIDExp, rawBotID := expand(fm.BotID)
		secretExp, rawSecret := expand(fm.Secret)

		clientIDExp, rawClientID := expand(fm.ClientID)
		clientSecretExp, rawClientSecret := expand(fm.ClientSecret)
		robotCodeExp, _ := expand(fm.RobotCode)
		apiURLExp, _ := expand(fm.APIURL)
		oapiURLExp, _ := expand(fm.OAPIURL)
		cardTemplateIDExp, _ := expand(fm.CardTemplateID)
		cardTemplateKeyExp, _ := expand(fm.CardTemplateKey)
		approvalCardTemplateIDExp, _ := expand(fm.ApprovalCardTemplateID)

		webhookPathExp, _ := expand(fm.WebhookPath)
		pathPrefixExp, _ := expand(fm.PathPrefix)
		authTokenExp, rawAuthToken := expand(fm.AuthToken)

		allowUsersExp, rawAllowUsers := expandList(fm.AllowUsers)
		allowChatsExp, rawAllowChats := expandList(fm.AllowChats)
		approvalUsersExp, rawApprovalUsers := expandList(fm.ApprovalUsers)

		reg.Channels[name] = &ChannelConfig{
			Name:             name,
			SourcePath:       path,
			Type:             chType,
			Enabled:          enabled,
			Description:      strings.TrimSpace(fm.Description),
			Agent:            strings.TrimSpace(fm.Agent),
			Approval:         strings.ToLower(strings.TrimSpace(fm.Approval)),
			DMApproval:       strings.ToLower(strings.TrimSpace(fm.DMApproval)),
			GroupApproval:    strings.ToLower(strings.TrimSpace(fm.GroupApproval)),
			GroupPolicy:      strings.ToLower(strings.TrimSpace(fm.GroupPolicy)),
			SessionScope:     strings.ToLower(strings.TrimSpace(fm.SessionScope)),
			AllowUsers:       allowUsersExp,
			RawAllowUsers:    rawAllowUsers,
			AllowChats:       allowChatsExp,
			RawAllowChats:    rawAllowChats,
			ApprovalUsers:    approvalUsersExp,
			RawApprovalUsers: rawApprovalUsers,
			Streaming:       streaming,
			ApprovalTimeout: approvalTimeout,
			Mode:            strings.TrimSpace(fm.Mode),
			Domain:          domainExp,
			AppID:           appIDExp,
			RawAppID:        rawAppID,
			AppSecret:       appSecretExp,
			RawAppSecret:    rawAppSecret,
			EncryptKey:      encryptKeyExp,
			RawEncryptKey:   rawEncryptKey,
			VerifyToken:     verifyTokenExp,
			RawVerifyToken:  rawVerifyToken,
			WSURL:                  wsURLExp,
			BotID:                  botIDExp,
			RawBotID:               rawBotID,
			Secret:                 secretExp,
			RawSecret:              rawSecret,
			WelcomeMessage:         strings.TrimSpace(fm.WelcomeMessage),
			ClientID:               clientIDExp,
			RawClientID:            rawClientID,
			ClientSecret:           clientSecretExp,
			RawClientSecret:        rawClientSecret,
			RobotCode:              robotCodeExp,
			APIURL:                 apiURLExp,
			OAPIURL:                oapiURLExp,
			CardTemplateID:         cardTemplateIDExp,
			CardTemplateKey:        cardTemplateKeyExp,
			ApprovalCardTemplateID: approvalCardTemplateIDExp,
			WebhookPath:     webhookPathExp,
			PathPrefix:      pathPrefixExp,
			AuthToken:       authTokenExp,
			RawAuthToken:    rawAuthToken,
			MissingEnvVars:  dedupeStrings(missing),
			Instructions:    strings.TrimSpace(body),
		}
		return nil
	})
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

// standardSkillExtraKeys are optional metadata fields defined by the open Agent Skills
// specification that should not produce unknown-key warnings on third-party skills.
var standardSkillExtraKeys = map[string]bool{
	"license":       true,
	"compatibility": true,
	"allowed-tools": true,
}

var commonFieldHints = map[string]string{
	"user-env":         "did you mean 'user_env'?",
	"userEnv":          "did you mean 'user_env'?",
	"user_envs":        "did you mean 'user_env'?",
	"disallowed-tools": "did you mean 'disallowed_tools'?",
	"mcp-servers":      "did you mean 'mcp_servers'?",
	"max-turns":        "did you mean 'max_turns'?",
	"approval-users":   "did you mean 'approval_users'?",
	"approvalUsers":    "did you mean 'approval_users'?",
	"approvers":        "did you mean 'approval_users'?",
}

var channelFieldHints = map[string]string{
	"dm_agent":         "removed (channels use 1:1 channel-agent binding via 'agent')",
	"group_agent":      "removed (channels use 1:1 channel-agent binding via 'agent')",
	"corp_id":          "removed (WeCom now uses AI Bot WebSocket with 'bot_id' and 'secret')",
	"corp_secret":      "removed (WeCom now uses AI Bot WebSocket with 'bot_id' and 'secret')",
	"agent_id":         "removed (WeCom now uses AI Bot WebSocket with 'bot_id' and 'secret')",
	"token":            "removed (WeCom now uses AI Bot WebSocket with 'bot_id' and 'secret')",
	"encoding_aes_key": "removed (WeCom now uses AI Bot WebSocket with 'bot_id' and 'secret')",
	"msg_format":       "removed (WeCom AI Bot WebSocket uses native Markdown streaming)",
	"base_url":         "removed (use 'ws_url' for WeCom or 'domain' for Feishu)",
	"allowed_users":    "did you mean 'allow_users'?",
	"allowed_chats":    "did you mean 'allow_chats'?",
	"approvers":        "did you mean 'approval_users'?",
	"app_key":          "did you mean 'client_id' (for DingTalk) or 'app_id' (for Feishu)?",
	"clientId":         "did you mean 'client_id'?",
	"clientSecret":     "did you mean 'client_secret'?",
	"cardTemplateId":   "did you mean 'card_template_id'?",
}

func decodeFrontMatterWithUnknowns[T any](raw []byte, extraAllowed map[string]bool) (meta T, body string, hasFM bool, unknownKeys []string, err error) {
	fmBytes, body, hasFM, err := frontmatter.Parse(raw)
	if err != nil {
		return meta, "", false, nil, err
	}
	if !hasFM || len(bytes.TrimSpace(fmBytes)) == 0 {
		return meta, body, hasFM, nil, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(fmBytes, &doc); err != nil {
		return meta, "", true, nil, fmt.Errorf("parse YAML front matter: %w", err)
	}
	if err := doc.Decode(&meta); err != nil {
		return meta, "", true, nil, fmt.Errorf("parse YAML front matter: %w", err)
	}

	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = derefYAMLNode(root.Content[0])
	}
	if root != nil && root.Kind == yaml.MappingNode {
		known := structYAMLKeys(reflect.TypeFor[T]())
		for i := 0; i+1 < len(root.Content); i += 2 {
			kNode := derefYAMLNode(root.Content[i])
			var key string
			if kNode == nil || kNode.Kind != yaml.ScalarNode || kNode.Decode(&key) != nil {
				continue
			}
			if !known[key] && !extraAllowed[key] {
				unknownKeys = append(unknownKeys, key)
			}
		}
		unknownKeys = dedupeStrings(unknownKeys)
		slices.Sort(unknownKeys)
	}
	return meta, body, true, unknownKeys, nil
}

func structYAMLKeys(t reflect.Type) map[string]bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	keys := make(map[string]bool)
	if t.Kind() != reflect.Struct {
		return keys
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("yaml")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		keys[name] = true
	}
	return keys
}

func appendUnknownKeyDiagnostics(reg *Registry, kind, owner, file string, unknownKeys []string, extraHints map[string]string) {
	for _, k := range unknownKeys {
		hint := ""
		if extraHints != nil {
			hint = extraHints[k]
		}
		if hint == "" {
			hint = commonFieldHints[k]
		}
		msg := fmt.Sprintf("%s %q has unknown front matter field %q", kind, owner, k)
		if hint != "" {
			msg += " — " + hint
		}
		reg.Diagnostics = append(reg.Diagnostics, Diagnostic{
			Severity: "warning",
			File:     file,
			Message:  msg,
		})
	}
}
