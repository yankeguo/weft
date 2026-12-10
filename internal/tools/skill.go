package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	sb.WriteString("\n")
	sb.WriteString(sk.Body)
	return TextResult(sb.String()), nil
}
