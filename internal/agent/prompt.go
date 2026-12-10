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
// 2. Layered SYSTEM.md files
// 3. Active agent's Markdown body (./agents/<name>.md)
// 4. Active model's Markdown body (./models/<name>.md, if non-empty)
// 5. Workspace AGENTS.md (if present)
// 6. <available_skills> catalog (progressive disclosure)
// 7. <available_agents> catalog (if subagents are permitted)
func ComposeSystemPrompt(reg *config.Registry, ag *config.AgentConfig, model *config.ModelConfig, workDir, user string) string {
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

	// 2. Layered SYSTEM.md
	if reg != nil {
		for _, frag := range reg.SystemPrompts {
			if s := strings.TrimSpace(frag.Content); s != "" {
				sections = append(sections, s)
			}
		}
	}

	// 3. Active agent prompt body
	if ag != nil && strings.TrimSpace(ag.SystemPrompt) != "" {
		sections = append(sections, strings.TrimSpace(ag.SystemPrompt))
	}

	// 4. Active model prompt body (optional per-model addendum)
	if model != nil && strings.TrimSpace(model.SystemPrompt) != "" {
		sections = append(sections, strings.TrimSpace(model.SystemPrompt))
	}

	// 5. Workspace AGENTS.md
	if reg != nil && reg.AgentsMD != nil && strings.TrimSpace(reg.AgentsMD.Content) != "" {
		sections = append(sections, "<workspace_instructions source=\"AGENTS.md\">\n"+strings.TrimSpace(reg.AgentsMD.Content)+"\n</workspace_instructions>")
	}

	// 6. Permitted skills catalog
	if reg != nil {
		skills := PermittedSkills(reg, ag)
		if len(skills) > 0 {
			var sb strings.Builder
			sb.WriteString("<available_skills>\n")
			sb.WriteString("The following skills are available on disk. When a task matches a skill's description, call `load_skill` with its exact name to load full instructions before proceeding.\n")
			for _, sk := range skills {
				desc := sk.Description
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Fprintf(&sb, "- %s: %s (location: %s)\n", sk.Name, desc, sk.FilePath)
			}
			sb.WriteString("</available_skills>")
			sections = append(sections, sb.String())
		}
	}

	// 7. Permitted subagents catalog
	if reg != nil {
		subs := PermittedSubagents(reg, ag)
		if len(subs) > 0 {
			var sb strings.Builder
			sb.WriteString("<available_agents>\n")
			sb.WriteString("You may delegate focused subtasks to the following subagents using `delegate_agent`:\n")
			for _, sub := range subs {
				desc := sub.Description
				if desc == "" {
					desc = "(no description)"
				}
				fmt.Fprintf(&sb, "- %s: %s\n", sub.Name, desc)
			}
			sb.WriteString("</available_agents>")
			sections = append(sections, sb.String())
		}
	}

	return strings.Join(sections, "\n\n")
}

// PermittedSkills returns all skills from reg that ag is allowed to access, sorted by name.
func PermittedSkills(reg *config.Registry, ag *config.AgentConfig) []*config.SkillConfig {
	if reg == nil {
		return nil
	}
	var out []*config.SkillConfig
	for _, name := range reg.SkillNames() {
		if ag == nil || ag.AllowsSkill(name) {
			out = append(out, reg.Skills[name])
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
		if ag.AllowsSubagent(name) {
			out = append(out, reg.Agents[name])
		}
	}
	return out
}
