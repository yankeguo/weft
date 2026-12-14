package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
)

// ErrApprovalTimeout indicates a human-in-the-loop tool approval request expired
// before an operator responded.
var ErrApprovalTimeout = errors.New("approval timed out")

// ApprovalMode controls how mutating tools are authorized.
type ApprovalMode string

const (
	ApprovalAsk      ApprovalMode = "ask"
	ApprovalAuto     ApprovalMode = "auto"
	ApprovalReadOnly ApprovalMode = "readonly"
)

// ApprovalRequest describes a pending side-effecting tool invocation or explicit one-shot approval.
type ApprovalRequest struct {
	ToolName string
	Summary  string
	Detail   string
	OneShot  bool // When true, never reuse or persist sticky session-wide approval
}

// Approver authorizes mutating tool invocations.
type Approver interface {
	Approve(ctx context.Context, req ApprovalRequest) (bool, error)
}

// UserApprovalRequest describes an explicit approval prompt initiated by an agent
// (via the request_approval tool) and delivered as a separate interactive card to
// the agent's configured approval_users.
type UserApprovalRequest struct {
	AgentName     string
	ApprovalUsers []string
	Title         string
	Reason        string
	Details       string
}

// UserApprovalResult records an authorized approver's decision for a UserApprovalRequest.
type UserApprovalResult struct {
	Approved   bool
	ApproverID string
	Reason     string
}

// UserApprovalRequester delivers a separate interactive approval card to one or more
// configured approval_users and waits until an authorized approver responds, timeout
// elapses, or ctx is canceled.
type UserApprovalRequester interface {
	RequestUserApproval(ctx context.Context, req UserApprovalRequest) (UserApprovalResult, error)
}

// StaticApprover always approves or denies based on Allow.
type StaticApprover struct {
	Allow bool
}

func (a StaticApprover) Approve(context.Context, ApprovalRequest) (bool, error) {
	return a.Allow, nil
}

// SubagentRunner executes a delegated task in an isolated child agent loop.
type SubagentRunner interface {
	RunSubagent(ctx context.Context, targetAgent, task string, depth int) (string, error)
}

// ExecContext supplies runtime context and policy hooks to tool executions.
type ExecContext struct {
	User                  string
	WorkDir               string
	Model                 *config.ModelConfig
	Agent                 *config.AgentConfig
	Skills                map[string]*config.SkillConfig
	Subagents             map[string]*config.AgentConfig
	Approver              Approver
	UserApprovalRequester UserApprovalRequester
	PathPolicy            func(op, absPath string) error // Optional hook for custom path enforcement
	Sandbox               *sandbox.FS                    // Kernel-confined os.Root filesystem for user sessions
	Isolation             *sandbox.UserIsolation         // Per-user UID/GID and scrubbed bash environment
	UserEnv               map[string]string              // Per-user environment variables (key existence checked by load_skill)
	SubagentRunner        SubagentRunner
	Depth                 int
	MaxDepth              int
}

// ResolvePath resolves a tool path argument relative to ExecContext.WorkDir
// and runs the optional PathPolicy hook if configured.
func (e *ExecContext) ResolvePath(op, p string) (string, error) {
	if p == "" {
		p = "."
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(e.WorkDir, p)
	}
	var err error
	abs, err = filepath.Abs(abs)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", p, err)
	}
	if e.PathPolicy != nil {
		if err := e.PathPolicy(op, abs); err != nil {
			return "", err
		}
	}
	return abs, nil
}

// Result is the structured output of a tool invocation.
type Result struct {
	Parts   []llm.ContentPart
	IsError bool
}

func TextResult(text string) Result {
	return Result{Parts: []llm.ContentPart{llm.TextPart(text)}}
}

func ErrorResult(msg string) Result {
	return Result{Parts: []llm.ContentPart{llm.TextPart(msg)}, IsError: true}
}

// Tool defines a callable capability exposed to the LLM.
type Tool interface {
	Name() string
	Description() string
	Parameters() json.RawMessage
	Mutating() bool
	Summarize(args json.RawMessage) (summary, detail string)
	Execute(ctx context.Context, ectx *ExecContext, args json.RawMessage) (Result, error)
}

// Registry stores available tools in deterministic registration order.
type Registry struct {
	order []string
	tools map[string]Tool
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]Tool),
	}
}

// Clone returns a shallow copy of r so per-turn dynamic tools (such as MCP tools)
// can be registered without mutating a shared base registry.
func (r *Registry) Clone() *Registry {
	cp := &Registry{
		order: slices.Clone(r.order),
		tools: make(map[string]Tool, len(r.tools)),
	}
	for k, v := range r.tools {
		cp.tools[k] = v
	}
	return cp
}

// DefaultRegistry creates a registry with all built-in weft tools registered.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(&ReadFileTool{})
	r.Register(&WriteFileTool{})
	r.Register(&EditFileTool{})
	r.Register(&GlobTool{})
	r.Register(&GrepTool{})
	r.Register(&BashTool{})
	r.Register(&LoadSkillTool{})
	r.Register(&DelegateAgentTool{})
	r.Register(&RequestApprovalTool{})
	return r
}

var builtinProtectedNames = map[string]bool{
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

// Register adds or replaces a tool in the registry. Nil or unnamed tools are ignored.
func (r *Registry) Register(t Tool) {
	if r == nil || t == nil {
		return
	}
	name := strings.TrimSpace(t.Name())
	if name == "" {
		return
	}
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t
}

// RegisterDynamic registers a per-turn dynamic tool (such as a channel or MCP tool)
// without allowing it to overwrite built-in tools or previously registered tools.
// Returns true if the tool was registered, false if rejected.
func (r *Registry) RegisterDynamic(t Tool) bool {
	if r == nil || t == nil {
		return false
	}
	name := strings.TrimSpace(t.Name())
	if name == "" || builtinProtectedNames[name] {
		return false
	}
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if _, exists := r.tools[name]; exists {
		return false
	}
	r.order = append(r.order, name)
	r.tools[name] = t
	return true
}

// Get retrieves a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// Names returns all registered tool names in registration order.
func (r *Registry) Names() []string {
	return slices.Clone(r.order)
}

// DefinitionsFor returns LLM tool definitions filtered by the active agent's permissions
// and runtime availability of skills and subagents.
func (r *Registry) DefinitionsFor(agent *config.AgentConfig, hasSkills, hasSubagents bool) []llm.ToolDefinition {
	var defs []llm.ToolDefinition
	for _, name := range r.order {
		if name == "load_skill" && !hasSkills {
			continue
		}
		if name == "delegate_agent" && !hasSubagents {
			continue
		}
		if name == "request_approval" && (agent == nil || !agent.HasApprovalUsers()) {
			continue
		}
		if agent != nil && !agent.AllowsTool(name) {
			continue
		}
		t := r.tools[name]
		defs = append(defs, llm.ToolDefinition{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.Parameters(),
		})
	}
	return defs
}
