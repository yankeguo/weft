package agent

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/yankeguo/weft/internal/config"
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
				fmt.Fprintf(&sb, "- %s: %s (location: %s)\n", sk.Name, desc, sk.FilePath)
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

	// 6. Active MCP server usage guidance (Markdown body and/or server initialize instructions)
	if reg != nil && toolsEnabled {
		mcps := PermittedMCPServers(reg, ag)
		var mcpNotes []string
		for _, srv := range mcps {
			var parts []string
			if srv.Instructions != "" {
				parts = append(parts, srv.Instructions)
			}
			if rtIns := strings.TrimSpace(serverInstructions[srv.Name]); rtIns != "" && rtIns != srv.Instructions {
				parts = append(parts, rtIns)
			}
			if len(parts) > 0 {
				mcpNotes = append(mcpNotes, fmt.Sprintf("## MCP Server: %s\n%s", srv.Name, strings.Join(parts, "\n\n")))
			}
		}
		if len(mcpNotes) > 0 {
			sections = append(sections, "<mcp_servers>\n"+strings.Join(mcpNotes, "\n\n")+"\n</mcp_servers>")
		}
	}

	// 7. Stable channel capabilities and formatting guidelines (cache-friendly)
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
