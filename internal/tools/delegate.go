package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const defaultMaxDelegateDepth = 3

// DelegateAgentTool spawns a child agent defined in ./agents/<name>.md to handle a focused subtask.
type DelegateAgentTool struct{}

func (t *DelegateAgentTool) Name() string { return "delegate_agent" }
func (t *DelegateAgentTool) Description() string {
	return "Delegate a focused subtask to one of the subagents listed in <available_agents> and return its final response."
}
func (t *DelegateAgentTool) Mutating() bool { return false }
func (t *DelegateAgentTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "agent": { "type": "string", "description": "Target subagent name from <available_agents>." },
    "task": { "type": "string", "description": "Clear, self-contained task description for the subagent." }
  },
  "required": ["agent", "task"]
}`)
}

func (t *DelegateAgentTool) Summarize(args json.RawMessage) (string, string) {
	var in struct {
		Agent string `json:"agent"`
		Task  string `json:"task"`
	}
	_ = json.Unmarshal(args, &in)
	return fmt.Sprintf("delegate_agent %s: %s", in.Agent, truncatePreview(in.Task, 100)), ""
}

func (t *DelegateAgentTool) Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error) {
	var in struct {
		Agent string `json:"agent"`
		Task  string `json:"task"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	target := strings.TrimSpace(in.Agent)
	task := strings.TrimSpace(in.Task)
	if target == "" || task == "" {
		return ErrorResult("both agent and task are required"), nil
	}
	if ectx.SubagentRunner == nil {
		return ErrorResult("subagent delegation is not configured"), nil
	}
	if ectx.Agent != nil && !ectx.Agent.AllowsSubagent(target) {
		return ErrorResult(fmt.Sprintf("agent %q is not allowed to delegate to %q", ectx.Agent.Name, target)), nil
	}
	if _, ok := ectx.Subagents[target]; !ok {
		avail := make([]string, 0, len(ectx.Subagents))
		for k := range ectx.Subagents {
			avail = append(avail, k)
		}
		slices.Sort(avail)
		if len(avail) > 0 {
			return ErrorResult(fmt.Sprintf("subagent %q not found (available: %s)", target, strings.Join(avail, ", "))), nil
		}
		return ErrorResult(fmt.Sprintf("subagent %q not found", target)), nil
	}
	maxDepth := ectx.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxDelegateDepth
	}
	if ectx.Depth >= maxDepth {
		return ErrorResult(fmt.Sprintf("maximum subagent delegation depth (%d) reached", maxDepth)), nil
	}

	out, err := ectx.SubagentRunner.RunSubagent(ctx, target, task, ectx.Depth+1)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ErrorResult("[subagent interrupted]"), err
		}
		return ErrorResult(fmt.Sprintf("subagent %q failed: %v", target, err)), nil
	}
	if strings.TrimSpace(out) == "" {
		return TextResult("(subagent returned empty response)"), nil
	}
	return TextResult(out), nil
}
