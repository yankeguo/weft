package agent

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
)

const (
	maxRuntimeMCPInstructionsBytes = 8 * 1024
	maxMCPFailureReasonBytes       = 300
)

// ComposeSystemPrompt builds the complete system prompt in deterministic order:
// 1. Runtime environment metadata
// 2. Active agent's Markdown body (./agents/<name>.md)
// 3. Active model's Markdown body (./models/<name>.md, if non-empty)
// 4. <available_skills> catalog (progressive disclosure)
// 5. <available_agents> catalog (if subagents are permitted)
// 6. <mcp_servers> usage guidance (if active MCP servers provide instructions)
// 7. <channel_context> channel capabilities & guidelines (if active in a channel)
func ComposeSystemPrompt(reg *config.Registry, ag *config.AgentConfig, model *config.ModelConfig, workDir, user string) string {
	return ComposeSystemPromptWithOptions(reg, ag, model, workDir, user, PromptOptions{})
}

// PromptOptions supplies optional runtime sections for system prompt assembly.
type PromptOptions struct {
	ServerInstructions map[string]string
	UnavailableMCP     map[string][]config.UserEnvSpec
	FailedMCP          map[string]error
	ChannelContext     string
}

// ComposeSystemPromptWithMCP builds the system prompt including optional runtime
// instructions advertised by connected MCP servers.
func ComposeSystemPromptWithMCP(
	reg *config.Registry,
	ag *config.AgentConfig,
	model *config.ModelConfig,
	workDir, user string,
	serverInstructions map[string]string,
) string {
	return ComposeSystemPromptWithOptions(reg, ag, model, workDir, user, PromptOptions{
		ServerInstructions: serverInstructions,
	})
}

// ComposeSystemPromptWithOptions builds the system prompt with optional MCP and channel context.
func ComposeSystemPromptWithOptions(
	reg *config.Registry,
	ag *config.AgentConfig,
	model *config.ModelConfig,
	workDir, user string,
	opts PromptOptions,
) string {
	serverInstructions := opts.ServerInstructions
	var sections []string

	// 1. Minimal runtime context
	var env strings.Builder
	env.WriteString("<runtime_context>\n")
	if user != "" {
		fmt.Fprintf(&env, "User: %s\n", user)
	}
	if workDir != "" {
		fmt.Fprintf(&env, "Working Directory: %s\n", workDir)
	}
	fmt.Fprintf(&env, "OS/Arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&env, "Current Date: %s\n", time.Now().Format("2006-01-02"))
	if ag != nil {
		fmt.Fprintf(&env, "Active Agent: %s\n", ag.Name)
	}
	if model != nil {
		fmt.Fprintf(&env, "Active Model: %s (provider=%s, vision=%v)\n", model.Name, model.Provider, model.Vision)
	}
	env.WriteString("</runtime_context>")
	sections = append(sections, env.String())

	// 2. Active agent prompt body
	if ag != nil && strings.TrimSpace(ag.SystemPrompt) != "" {
		sections = append(sections, strings.TrimSpace(ag.SystemPrompt))
	}

	// 3. Active model prompt body (optional per-model addendum)
	if model != nil && strings.TrimSpace(model.SystemPrompt) != "" {
		sections = append(sections, strings.TrimSpace(model.SystemPrompt))
	}

	toolsEnabled := model == nil || model.Tools

	// 4. Permitted skills catalog
	if reg != nil && toolsEnabled && (ag == nil || ag.AllowsTool("load_skill")) {
		skills := PermittedSkills(reg, ag)
		if len(skills) > 0 {
			var sb strings.Builder
			sb.WriteString("<available_skills>\n")
			sb.WriteString("The following skills are available on disk. When a task matches a skill's description, call `load_skill` with its exact name to load full instructions before proceeding.\n")
			for _, sk := range skills {
				desc := singleLineText(sk.Description)
				if desc == "" {
					desc = "(no description)"
				}
				if len(sk.UserEnv) > 0 {
					envNames := make([]string, 0, len(sk.UserEnv))
					for _, sp := range sk.UserEnv {
						envNames = append(envNames, sp.Name)
					}
					fmt.Fprintf(&sb, "- %s: %s (location: %s; user_env: %s)\n", sk.Name, desc, sk.FilePath, strings.Join(envNames, ", "))
				} else {
					fmt.Fprintf(&sb, "- %s: %s (location: %s)\n", sk.Name, desc, sk.FilePath)
				}
			}
			sb.WriteString("</available_skills>")
			sections = append(sections, sb.String())
		}
	}

	// 5. Permitted subagents catalog
	if reg != nil && toolsEnabled && (ag == nil || ag.AllowsTool("delegate_agent")) {
		subs := PermittedSubagents(reg, ag)
		if len(subs) > 0 {
			var sb strings.Builder
			sb.WriteString("<available_agents>\n")
			sb.WriteString("You may delegate focused subtasks to the following subagents using `delegate_agent`:\n")
			for _, sub := range subs {
				desc := singleLineText(sub.Description)
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Fprintf(&sb, "- %s: %s\n", sub.Name, desc)
			}
			sb.WriteString("</available_agents>")
			sections = append(sections, sb.String())
		}
	}

	// 6. Active MCP server usage guidance (Markdown body, server initialize instructions,
	// or setup hints for servers awaiting per-user credentials)
	if reg != nil && toolsEnabled {
		mcps := PermittedMCPServers(reg, ag)
		var mcpNotes []string
		for _, srv := range mcps {
			if missing := opts.UnavailableMCP[srv.Name]; len(missing) > 0 {
				var sb strings.Builder
				fmt.Fprintf(&sb, "## MCP Server: %s (unavailable — missing user credentials)\n", srv.Name)
				if srv.Description != "" {
					fmt.Fprintf(&sb, "Description: %s\n", singleLineText(srv.Description))
				}
				sb.WriteString("This MCP server is disabled for the current user until the following required user environment variable(s) are set:\n")
				for _, spec := range missing {
					if spec.Hint != "" {
						fmt.Fprintf(&sb, "- `%s`: %s (set with `/set %s <value>`)\n", spec.Name, spec.Hint, spec.Name)
					} else {
						fmt.Fprintf(&sb, "- `%s` (set with `/set %s <value>`)\n", spec.Name, spec.Name)
					}
				}
				sb.WriteString("If the user's request depends on this MCP server, share the hint(s) above and ask the user to run `/set <KEY> <value>` (in a direct message — never ask users to paste personal secrets in a group chat; CLI users can also run `weft env set <KEY>`) and then retry.")
				mcpNotes = append(mcpNotes, sb.String())
				continue
			}
			if ferr := opts.FailedMCP[srv.Name]; ferr != nil {
				var sb strings.Builder
				reason := formatMCPFailureReason(ferr)
				fmt.Fprintf(&sb, "## MCP Server: %s (unavailable — connection failed: %s)\n", srv.Name, reason)
				if srv.Description != "" {
					fmt.Fprintf(&sb, "Description: %s\n", singleLineText(srv.Description))
				}
				if len(srv.UserEnv) > 0 {
					sb.WriteString("This MCP server failed to connect and its tools are currently unavailable. If the user's request depends on it, inform them of the failure and suggest checking their `/env` credentials (or updating them in a direct message via `/set`) before retrying.")
				} else {
					sb.WriteString("This MCP server failed to connect and its tools are currently unavailable. If the user's request depends on it, inform them clearly instead of attempting to call its tools.")
				}
				mcpNotes = append(mcpNotes, sb.String())
				continue
			}
			var parts []string
			if srv.Instructions != "" {
				parts = append(parts, sanitizeMCPPromptBlock(srv.Instructions))
			}
			if rtIns := strings.TrimSpace(serverInstructions[srv.Name]); rtIns != "" && rtIns != srv.Instructions {
				parts = append(parts, sanitizeMCPPromptBlock(truncatePromptUTF8(rtIns, maxRuntimeMCPInstructionsBytes)))
			}
			if len(parts) > 0 {
				mcpNotes = append(mcpNotes, fmt.Sprintf("## MCP Server: %s\n%s", srv.Name, strings.Join(parts, "\n\n")))
			}
		}
		if len(mcpNotes) > 0 {
			sections = append(sections, "<mcp_servers>\n"+strings.Join(mcpNotes, "\n\n")+"\n</mcp_servers>")
		}
	}

	// 7. Explicit agent approval workflow guidance (when approval_users is configured)
	if toolsEnabled && ag != nil && ag.HasApprovalUsers() && ag.AllowsTool("request_approval") {
		sections = append(sections, strings.Join([]string{
			"<approval_workflow>",
			"This agent has dedicated `approval_users` configured and provides the `request_approval` tool.",
			"Before performing sensitive, destructive, or high-impact operations (or any action requiring human sign-off per your instructions), call `request_approval` with a clear `title`, `reason`, and exact `details`.",
			"Calling `request_approval` sends a separate interactive approval card directly to the configured approver(s) and waits for their decision. Proceed ONLY if it returns `APPROVED`; if it returns `DENIED`, times out, or fails, do NOT perform the operation and inform the user clearly.",
			"</approval_workflow>",
		}, "\n"))
	}

	// 8. Stable channel capabilities and formatting guidelines (cache-friendly)
	if chCtx := strings.TrimSpace(opts.ChannelContext); chCtx != "" {
		sections = append(sections, "<channel_context>\n"+chCtx+"\n</channel_context>")
	}

	return strings.Join(sections, "\n\n")
}

func singleLineText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

// PermittedMCPServers returns all enabled MCP servers from reg allowed for ag, sorted by name.
func PermittedMCPServers(reg *config.Registry, ag *config.AgentConfig) []*config.MCPServerConfig {
	if reg == nil {
		return nil
	}
	var out []*config.MCPServerConfig
	for _, name := range reg.MCPServerNames() {
		srv := reg.MCPServers[name]
		if srv == nil || !srv.Enabled {
			continue
		}
		if ag == nil || ag.AllowsMCPServer(name) {
			out = append(out, srv)
		}
	}
	return out
}

// PermittedSkills returns all skills from reg that ag is allowed to access, sorted by name.
func PermittedSkills(reg *config.Registry, ag *config.AgentConfig) []*config.SkillConfig {
	if reg == nil {
		return nil
	}
	var out []*config.SkillConfig
	for _, name := range reg.SkillNames() {
		sk := reg.Skills[name]
		if sk != nil && (ag == nil || ag.AllowsSkill(name)) {
			out = append(out, sk)
		}
	}
	return out
}

// DeclaredUserEnv represents an aggregated user_env declaration across permitted
// skills and MCP servers for display in `/env` and CLI listings.
type DeclaredUserEnv struct {
	Spec    config.UserEnvSpec
	Sources []string // e.g. "skill:uploader", "mcp:remote"
}

// CollectDeclaredUserEnv aggregates all user_env declarations across the active agent's
// permitted skills and enabled MCP servers in deterministic order.
func CollectDeclaredUserEnv(reg *config.Registry, ag *config.AgentConfig) []DeclaredUserEnv {
	if reg == nil {
		return nil
	}
	var order []string
	byName := make(map[string]*DeclaredUserEnv)
	add := func(spec config.UserEnvSpec, source string) {
		if spec.Name == "" {
			return
		}
		entry, ok := byName[spec.Name]
		if !ok {
			entry = &DeclaredUserEnv{Spec: spec}
			byName[spec.Name] = entry
			order = append(order, spec.Name)
		} else {
			if entry.Spec.Hint == "" && spec.Hint != "" {
				entry.Spec.Hint = spec.Hint
			}
			if spec.Required {
				entry.Spec.Required = true
			}
			if spec.Secret {
				entry.Spec.Secret = true
			}
		}
		if !slices.Contains(entry.Sources, source) {
			entry.Sources = append(entry.Sources, source)
		}
	}
	for _, sk := range PermittedSkills(reg, ag) {
		for _, sp := range sk.UserEnv {
			add(sp, "skill:"+sk.Name)
		}
	}
	for _, srv := range PermittedMCPServers(reg, ag) {
		for _, sp := range srv.UserEnv {
			add(sp, "mcp:"+srv.Name)
		}
	}
	out := make([]DeclaredUserEnv, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out
}

// FormatUserEnvReport renders a secret-safe Markdown overview of declared and configured
// per-user environment variables for `/env`, checking both per-user env.json and system
// fallback sources (WEFT_BASH_ENV_PASS for skills, OS env > ./.env for MCP servers).
func FormatUserEnvReport(reg *config.Registry, ag *config.AgentConfig, userEnv map[string]string, user string) string {
	declared := CollectDeclaredUserEnv(reg, ag)
	declaredSet := make(map[string]bool, len(declared))

	var (
		sysLookup func(string) (string, bool)
		bashPass  map[string]string
	)
	if reg != nil {
		sysLookup = reg.EnvLookup()
		if reg.RootDir != "" {
			_, _, bashPass = sandbox.ResolveBashEnvPass(reg.RootDir)
		}
	}

	var sb strings.Builder

	if len(declared) > 0 {
		sb.WriteString("Declared user environment variables:\n")
		for _, item := range declared {
			declaredSet[item.Spec.Name] = true
			src := strings.Join(item.Sources, ", ")
			if val, ok := userEnv[item.Spec.Name]; ok && val != "" {
				preview := session.MaskEnvValue(val)
				if !item.Spec.Secret {
					preview = sanitizeEnvPreview(val)
				}
				fmt.Fprintf(&sb, "- `%s` (%s): **SET** (user, %s)\n", item.Spec.Name, src, formatInlineMarkdownCode(preview))
				continue
			}

			hasSkillSrc, hasMCPSrc := false, false
			for _, s := range item.Sources {
				if strings.HasPrefix(s, "skill:") {
					hasSkillSrc = true
				} else if strings.HasPrefix(s, "mcp:") {
					hasMCPSrc = true
				}
			}
			inBashPass := bashPass != nil && bashPass[item.Spec.Name] != ""
			inSysEnv := false
			if sysLookup != nil {
				if sv, ok := sysLookup(item.Spec.Name); ok && sv != "" {
					inSysEnv = true
				}
			}

			switch {
			case hasSkillSrc && hasMCPSrc && inBashPass && inSysEnv:
				fmt.Fprintf(&sb, "- `%s` (%s): **SET** (env fallback)\n", item.Spec.Name, src)
			case hasSkillSrc && !hasMCPSrc && inBashPass:
				fmt.Fprintf(&sb, "- `%s` (%s): **SET** (env fallback)\n", item.Spec.Name, src)
			case hasMCPSrc && !hasSkillSrc && inSysEnv:
				fmt.Fprintf(&sb, "- `%s` (%s): **SET** (env fallback)\n", item.Spec.Name, src)
			case hasSkillSrc && hasMCPSrc && inSysEnv && !inBashPass:
				fmt.Fprintf(&sb, "- `%s` (%s): **SET** (env fallback for MCP; unset for bash)\n", item.Spec.Name, src)
			default:
				req := "required"
				if !item.Spec.Required {
					req = "optional"
				}
				if item.Spec.Hint != "" {
					fmt.Fprintf(&sb, "- `%s` (%s, %s): **NOT SET** — %s\n", item.Spec.Name, src, req, item.Spec.Hint)
				} else {
					fmt.Fprintf(&sb, "- `%s` (%s, %s): **NOT SET**\n", item.Spec.Name, src, req)
				}
			}
		}
	}

	var extraKeys []string
	for k, v := range userEnv {
		if !declaredSet[k] && v != "" {
			extraKeys = append(extraKeys, k)
		}
	}
	slices.Sort(extraKeys)
	if len(extraKeys) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("Additional configured variables:\n")
		for _, k := range extraKeys {
			fmt.Fprintf(&sb, "- `%s`: **SET** (user, `%s`)\n", k, session.MaskEnvValue(userEnv[k]))
		}
	}

	if sb.Len() == 0 {
		fmt.Fprintf(&sb, "No user environment variables declared or configured for `%s`.\n", user)
	}
	sb.WriteString("\nUse `/set <KEY> <VALUE>` to save or `/unset <KEY>` to remove.")
	return sb.String()
}

func sanitizeEnvPreview(val string) string {
	s := strings.ReplaceAll(val, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func formatInlineMarkdownCode(s string) string {
	if !strings.ContainsRune(s, '`') {
		return "`" + s + "`"
	}
	maxRun, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

func truncatePromptUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n... [truncated]"
}

func sanitizeMCPPromptBlock(s string) string {
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "mcp_servers") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		if s[i] == '<' {
			rest := lower[i:]
			if strings.HasPrefix(rest, "</mcp_servers>") {
				out.WriteString("&lt;/mcp_servers&gt;")
				i += len("</mcp_servers>")
				continue
			}
			if strings.HasPrefix(rest, "<mcp_servers>") {
				out.WriteString("&lt;mcp_servers&gt;")
				i += len("<mcp_servers>")
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func formatMCPFailureReason(err error) string {
	if err == nil {
		return "unknown error"
	}
	msg := singleLineText(err.Error())
	msg = redactAuthTokens(msg)
	msg = sanitizeMCPPromptBlock(msg)
	msg = truncatePromptUTF8(msg, maxMCPFailureReasonBytes)
	if msg == "" {
		return "unknown error"
	}
	return msg
}

func redactAuthTokens(s string) string {
	for _, scheme := range []string{"Bearer ", "Basic ", "bearer ", "basic ", "BEARER ", "BASIC "} {
		pos := 0
		for pos < len(s) {
			rel := strings.Index(s[pos:], scheme)
			if rel < 0 {
				break
			}
			valStart := pos + rel + len(scheme)
			if strings.HasPrefix(s[valStart:], "[REDACTED]") {
				pos = valStart + len("[REDACTED]")
				continue
			}
			valEnd := valStart
			for valEnd < len(s) && s[valEnd] != ' ' && s[valEnd] != '\t' && s[valEnd] != '"' && s[valEnd] != '\'' && s[valEnd] != ',' && s[valEnd] != ';' && s[valEnd] != ')' {
				valEnd++
			}
			s = s[:valStart] + "[REDACTED]" + s[valEnd:]
			pos = valStart + len("[REDACTED]")
		}
	}
	return s
}

// PermittedSubagents returns all agents from reg that ag is allowed to delegate to, sorted by name.
func PermittedSubagents(reg *config.Registry, ag *config.AgentConfig) []*config.AgentConfig {
	if reg == nil || ag == nil {
		return nil
	}
	var out []*config.AgentConfig
	for _, name := range reg.AgentNames() {
		sub := reg.Agents[name]
		if sub != nil && ag.AllowsSubagent(name) {
			out = append(out, sub)
		}
	}
	return out
}
