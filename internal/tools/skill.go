package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/sandbox"
)

// LoadSkillTool implements progressive disclosure for ./skills/<name>/SKILL.md.
type LoadSkillTool struct{}

func (t *LoadSkillTool) Name() string { return "load_skill" }
func (t *LoadSkillTool) Description() string {
	return "Load the full instructions and companion file listing of a skill listed in <available_skills>."
}
func (t *LoadSkillTool) Mutating() bool { return false }
func (t *LoadSkillTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": { "type": "string", "description": "Exact skill name from <available_skills>." }
  },
  "required": ["name"]
}`)
}

func (t *LoadSkillTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("load_skill %s", in.Name), ""
}

func (t *LoadSkillTool) Execute(_ context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return ErrorResult("skill name is required"), nil
	}
	if ectx.Agent != nil && !ectx.Agent.AllowsSkill(name) {
		return ErrorResult(fmt.Sprintf("skill %q is not permitted for agent %q", name, ectx.Agent.Name)), nil
	}
	sk, ok := ectx.Skills[name]
	if !ok || sk == nil {
		avail := make([]string, 0, len(ectx.Skills))
		for k := range ectx.Skills {
			avail = append(avail, k)
		}
		slices.Sort(avail)
		if len(avail) > 0 {
			return ErrorResult(fmt.Sprintf("skill %q not found (available: %s)", name, strings.Join(avail, ", "))), nil
		}
		return ErrorResult(fmt.Sprintf("skill %q not found", name)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Skill: %s\n", sk.Name)
	fmt.Fprintf(&sb, "Base directory: %s\n", sk.BaseDir)
	if len(sk.Files) > 0 {
		fmt.Fprintf(&sb, "Companion files (relative to base directory):\n")
		for _, f := range sk.Files {
			fmt.Fprintf(&sb, "- %s\n", f)
		}
	}
	if len(sk.UserEnv) > 0 {
		rootDir := ""
		if ectx.Isolation != nil {
			rootDir = ectx.Isolation.RootDir
		}
		_, _, passVals := sandbox.ResolveBashEnvPass(rootDir)
		sb.WriteString("User environment variables:\n")
		for _, spec := range sk.UserEnv {
			isSet := false
			if ectx.UserEnv != nil && ectx.UserEnv[spec.Name] != "" {
				isSet = true
			} else if passVals != nil && passVals[spec.Name] != "" {
				isSet = true
			}
			if isSet {
				fmt.Fprintf(&sb, "- %s: [SET] (available as $%s in bash; never print, echo, or trace its value via set -x / curl -v / env)\n", spec.Name, spec.Name)
			} else {
				reqTag := "required"
				if !spec.Required {
					reqTag = "optional"
				}
				if spec.Hint != "" {
					fmt.Fprintf(&sb, "- %s: [NOT SET] (%s) — Hint: %s\n", spec.Name, reqTag, spec.Hint)
				} else {
					fmt.Fprintf(&sb, "- %s: [NOT SET] (%s)\n", spec.Name, reqTag)
				}
				fmt.Fprintf(&sb, "  -> Tell the user how to obtain it and ask them to run `/set %s <value>` (in a direct message — never ask users to paste personal secrets in a group chat) before running commands that depend on `$%s`.\n", spec.Name, spec.Name)
			}
		}
	}
	sb.WriteString("\n")
	sb.WriteString(sk.Body)
	return TextResult(sb.String()), nil
}
