package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/llm/factory"
	"github.com/yankeguo/weft/internal/mcp"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

// Observer receives real-time streaming and tool execution callbacks.
type Observer interface {
	OnThinkingDelta(text string)
	OnTextDelta(text string)
	OnToolCallStart(id, name, summary string)
	OnToolCallResult(id, name string, res tools.Result)
	OnSubagentStart(targetAgent, task string, depth int)
	OnSubagentEnd(targetAgent string, err error)
	OnUsage(usage llm.Usage)
	OnTurnEnd(stopReason string)
}

// NopObserver discards all observer callbacks.
type NopObserver struct{}

func (NopObserver) OnThinkingDelta(string)                        {}
func (NopObserver) OnTextDelta(string)                            {}
func (NopObserver) OnToolCallStart(string, string, string)        {}
func (NopObserver) OnToolCallResult(string, string, tools.Result) {}
func (NopObserver) OnSubagentStart(string, string, int)           {}
func (NopObserver) OnSubagentEnd(string, error)                   {}
func (NopObserver) OnUsage(llm.Usage)                             {}
func (NopObserver) OnTurnEnd(string)                              {}

// ProviderFactory constructs a Provider for a given ModelConfig.
type ProviderFactory func(model *config.ModelConfig) (llm.Provider, error)

// Runner orchestrates multi-turn LLM calls, tool execution, session persistence, and subagents.
type Runner struct {
	Registry              *config.Registry
	Store                 *session.Store
	Tools                 *tools.Registry
	HTTPClient            *http.Client
	ProviderFactory       ProviderFactory
	Approver              tools.Approver
	UserApprovalRequester tools.UserApprovalRequester
	ApprovalMode          tools.ApprovalMode
	Observer              Observer
	PathPolicy            func(op, absPath string) error
	Isolation             *sandbox.UserIsolation
	MCPManager            *mcp.Manager
}

// TurnRequest specifies all inputs for a single user turn.
type TurnRequest struct {
	Session               *session.Session
	UserContext           *session.UserContext
	Agent                 *config.AgentConfig
	Model                 *config.ModelConfig
	ThinkingOverride      *config.ThinkingConfig
	UserParts             []llm.ContentPart
	ExtraTools            []tools.Tool                // Optional per-turn channel-provided tools
	ChannelContext        string                      // Optional stable <channel_context> section for system prompt
	Observer              Observer                    // Optional per-turn observer override (defaults to Runner.Observer)
	Approver              tools.Approver              // Optional per-turn approver override (defaults to Runner.Approver)
	UserApprovalRequester tools.UserApprovalRequester // Optional per-turn agent approval_users requester (defaults to Runner.UserApprovalRequester)
	ApprovalMode          tools.ApprovalMode          // Optional per-turn approval mode override (defaults to Runner.ApprovalMode)
	Isolation             *sandbox.UserIsolation      // Optional per-turn user isolation (defaults to Runner.Isolation)
}

// TurnResult summarizes the completed user turn.
type TurnResult struct {
	FinalMessage llm.Message
	Messages     []llm.Message
	Usage        llm.Usage
	Turns        int
}

// EphemeralTurnRequest specifies inputs for an in-memory multi-turn conversation
// (such as `weft setup`) without persisting to ./data/users/.
type EphemeralTurnRequest struct {
	User                 string
	WorkDir              string
	Agent                *config.AgentConfig
	Model                *config.ModelConfig
	ThinkingOverride     *config.ThinkingConfig
	SystemPromptOverride string
	History              []llm.Message
	UserParts            []llm.ContentPart
}

// RunEphemeralTurn executes a complete user turn against in-memory message history.
func (r *Runner) RunEphemeralTurn(ctx context.Context, req EphemeralTurnRequest) (*TurnResult, error) {
	if req.Model == nil {
		return nil, errors.New("model is required")
	}
	if len(req.UserParts) == 0 {
		return nil, errors.New("user message is empty")
	}
	userMsg := llm.Message{
		Role:  llm.RoleUser,
		Parts: req.UserParts,
	}
	if userMsg.HasImages() && !req.Model.Vision {
		return nil, fmt.Errorf(
			"model %q does not support images (vision: false in %s)",
			req.Model.Name, req.Model.SourcePath,
		)
	}
	msgs := append(append([]llm.Message(nil), req.History...), userMsg)
	return r.runLoop(ctx, loopParams{
		user:                 req.User,
		workDir:              req.WorkDir,
		agent:                req.Agent,
		model:                req.Model,
		thinkingOverride:     req.ThinkingOverride,
		systemPromptOverride: req.SystemPromptOverride,
		messages:             msgs,
		depth:                0,
		observer:             r.observer(),
	})
}

// RunTurn executes a complete user turn (including all tool-calling iterations)
// and persists messages, assets, and usage to the session store.
func (r *Runner) RunTurn(ctx context.Context, req TurnRequest) (*TurnResult, error) {
	if req.Session == nil || req.UserContext == nil || req.Model == nil {
		return nil, errors.New("session, user context, and model are required")
	}
	if r.Store == nil {
		return nil, errors.New("session store is required")
	}
	if len(req.UserParts) == 0 {
		return nil, errors.New("user message is empty")
	}

	unlock := r.Store.Lock(req.Session.Meta.User, req.Session.Meta.ID)
	defer unlock()

	userMsg := llm.Message{
		Role:  llm.RoleUser,
		Parts: req.UserParts,
	}

	// Fail fast if user explicitly attached images while using a non-vision model.
	if userMsg.HasImages() && !req.Model.Vision {
		agentName := "default"
		if req.Agent != nil {
			agentName = req.Agent.Name
		}
		return nil, fmt.Errorf(
			"model %q (bound to agent %q) does not support images (vision: false in %s); switch to an agent with a vision-capable model",
			req.Model.Name, agentName, req.Model.SourcePath,
		)
	}

	// Preflight provider construction, per-user env loading, and workspace sandbox
	// before persisting the user message so setup/config errors do not leave orphaned
	// user messages in session.jsonl.
	provider, err := r.buildProvider(req.Model)
	if err != nil {
		return nil, err
	}

	obs := req.Observer
	if obs == nil {
		obs = r.observer()
	}
	iso := req.Isolation
	if iso == nil {
		iso = r.Isolation
	}
	userEnv, err := session.LoadUserEnv(req.UserContext.UserDir)
	if err != nil {
		return nil, fmt.Errorf("load user env: %w", err)
	}
	// Always ensure iso carries RootDir so WEFT_BASH_ENV_PASS works consistently in
	// bash and load_skill even when ModeOff and userEnv is empty.
	if iso == nil {
		iso = &sandbox.UserIsolation{
			Mode:    sandbox.ModeOff,
			User:    req.UserContext.User,
			WorkDir: req.UserContext.WorkDir,
		}
		if r.Registry != nil {
			iso.RootDir = r.Registry.RootDir
		}
	} else if iso.RootDir == "" && r.Registry != nil && r.Registry.RootDir != "" {
		cp := *iso
		cp.RootDir = r.Registry.RootDir
		iso = &cp
	}

	var preflightFS *sandbox.FS
	if req.UserContext.WorkDir != "" {
		allowedSkills := PermittedSkills(r.Registry, req.Agent)
		skillMap := make(map[string]*config.SkillConfig, len(allowedSkills))
		for _, sk := range allowedSkills {
			skillMap[sk.Name] = sk
		}
		preflightFS, err = sandbox.OpenFS(req.UserContext.WorkDir, skillMap, iso.Cred)
		if err != nil {
			return nil, fmt.Errorf("open workspace sandbox: %w", err)
		}
		defer preflightFS.Close()
	}

	if err := r.Store.AppendMessage(req.Session, userMsg); err != nil {
		return nil, fmt.Errorf("persist user message: %w", err)
	}

	approver := req.Approver
	if approver == nil {
		approver = r.Approver
	}
	userApprovalReq := req.UserApprovalRequester
	if userApprovalReq == nil {
		userApprovalReq = r.UserApprovalRequester
	}
	approvalMode := req.ApprovalMode
	if approvalMode == "" {
		approvalMode = r.ApprovalMode
	}
	return r.runLoop(ctx, loopParams{
		user:                  req.UserContext.User,
		sessionID:             req.Session.Meta.ID,
		workDir:               req.UserContext.WorkDir,
		agent:                 req.Agent,
		model:                 req.Model,
		provider:              provider,
		thinkingOverride:      req.ThinkingOverride,
		sess:                  req.Session,
		isolation:             iso,
		sbFS:                  preflightFS,
		userEnv:               userEnv,
		extraTools:            req.ExtraTools,
		channelContext:        req.ChannelContext,
		approver:              approver,
		userApprovalRequester: userApprovalReq,
		approvalMode:          approvalMode,
		depth:                 0,
		observer:              obs,
	})
}

type loopParams struct {
	user                  string
	sessionID             string
	workDir               string
	agent                 *config.AgentConfig
	model                 *config.ModelConfig
	provider              llm.Provider // optional prebuilt provider
	thinkingOverride      *config.ThinkingConfig
	systemPromptOverride  string
	channelContext        string
	extraTools            []tools.Tool
	sess                  *session.Session // nil for isolated in-memory loops
	messages              []llm.Message    // used when sess == nil
	isolation             *sandbox.UserIsolation
	sbFS                  *sandbox.FS // optional preflighted sandbox FS owned by caller
	userEnv               map[string]string
	approver              tools.Approver
	userApprovalRequester tools.UserApprovalRequester
	approvalMode          tools.ApprovalMode
	depth                 int
	observer              Observer
}

func (r *Runner) runLoop(ctx context.Context, p loopParams) (*TurnResult, error) {
	provider := p.provider
	var err error
	if provider == nil {
		provider, err = r.buildProvider(p.model)
		if err != nil {
			return nil, err
		}
	}

	toolReg := r.Tools
	if toolReg == nil {
		toolReg = tools.DefaultRegistry()
	}
	clonedToolReg := false
	if p.model.Tools && len(p.extraTools) > 0 {
		toolReg = toolReg.Clone()
		clonedToolReg = true
		for _, et := range p.extraTools {
			if et != nil {
				toolReg.RegisterDynamic(et)
			}
		}
	}

	// Scope per-user env injected into bash strictly for the active agent: exclude keys
	// declared only in MCP servers or disallowed skills so bash never sees MCP-only or
	// unpermitted-skill secrets. Full p.userEnv is still passed to MCP resolution (which
	// filters per server to declared user_env keys) and load_skill status checks.
	bashIso := p.isolation
	if bashIso != nil {
		if bashUserEnv := filterBashUserEnv(r.Registry, p.agent, p.userEnv); len(bashUserEnv) > 0 {
			bashIso = bashIso.WithUserEnv(bashUserEnv)
		} else {
			bashIso = bashIso.WithoutUserEnv()
		}
	}

	allowedSkills := PermittedSkills(r.Registry, p.agent)
	skillMap := make(map[string]*config.SkillConfig, len(allowedSkills))
	for _, sk := range allowedSkills {
		skillMap[sk.Name] = sk
	}

	allowedSubs := PermittedSubagents(r.Registry, p.agent)
	subMap := make(map[string]*config.AgentConfig, len(allowedSubs))
	for _, sub := range allowedSubs {
		subMap[sub.Name] = sub
	}

	var (
		mcpServerInstructions map[string]string
		unavailableMCP        map[string][]config.UserEnvSpec
		failedMCP             map[string]error
	)
	if p.model.Tools && (p.sess != nil || p.isolation != nil) {
		allowedMCP := PermittedMCPServers(r.Registry, p.agent)
		if len(allowedMCP) > 0 {
			mgr := r.MCPManager
			if mgr == nil {
				localMgr := mcp.NewManager(r.HTTPClient, "")
				defer localMgr.Close()
				mgr = localMgr
			}
			var sysLookup func(string) (string, bool)
			if r.Registry != nil {
				sysLookup = r.Registry.EnvLookup()
			}
			prep, err := mgr.PrepareToolsWithEnv(ctx, allowedMCP, p.isolation, p.user, p.sessionID, p.workDir, p.userEnv, sysLookup)
			if err != nil {
				return nil, err
			}
			if prep != nil {
				mcpServerInstructions = prep.Instructions
				unavailableMCP = prep.UnavailableMCP
				failedMCP = prep.Failed
				if len(prep.Tools) > 0 {
					if !clonedToolReg {
						toolReg = toolReg.Clone()
						clonedToolReg = true
					}
					for _, mt := range prep.Tools {
						toolReg.RegisterDynamic(mt)
					}
				}
			}
		}
	}

	var toolDefs []llm.ToolDefinition
	if p.model.Tools {
		toolDefs = toolReg.DefinitionsFor(p.agent, len(skillMap) > 0, len(subMap) > 0)
	}

	effectiveThinking := p.thinkingOverride
	if (effectiveThinking == nil || !effectiveThinking.Explicit) && p.agent != nil && p.agent.Thinking != nil {
		effectiveThinking = p.agent.Thinking
	}

	var tempOverride *float64
	if p.agent != nil && p.agent.Temperature != nil {
		tempOverride = p.agent.Temperature
	}

	maxTurns := p.agent.EffectiveMaxTurns()
	systemPrompt := p.systemPromptOverride
	if systemPrompt == "" {
		systemPrompt = ComposeSystemPromptWithOptions(r.Registry, p.agent, p.model, p.workDir, p.user, PromptOptions{
			ServerInstructions: mcpServerInstructions,
			UnavailableMCP:     unavailableMCP,
			FailedMCP:          failedMCP,
			ChannelContext:     p.channelContext,
		})
	}

	var totalUsage llm.Usage
	var lastMsg llm.Message

	// Enforce kernel-level os.Root confinement for all persistent user sessions
	// and explicitly isolated runs (ephemeral `weft setup` runs keep root access).
	sbFS := p.sbFS
	if sbFS == nil && p.workDir != "" && (p.sess != nil || p.isolation != nil) {
		var cred sandbox.Credential
		if p.isolation != nil {
			cred = p.isolation.Cred
		}
		sbFS, err = sandbox.OpenFS(p.workDir, skillMap, cred)
		if err != nil {
			return nil, fmt.Errorf("open workspace sandbox: %w", err)
		}
		defer sbFS.Close()
	}

	turnApprover := p.approver
	if turnApprover == nil {
		turnApprover = r.Approver
	}
	turnUserApprovalReq := p.userApprovalRequester
	if turnUserApprovalReq == nil {
		turnUserApprovalReq = r.UserApprovalRequester
	}
	turnApprovalMode := p.approvalMode
	if turnApprovalMode == "" {
		turnApprovalMode = r.ApprovalMode
	}

	subRunner := &subagentAdapter{
		runner:                r,
		user:                  p.user,
		sessionID:             p.sessionID,
		workDir:               p.workDir,
		isolation:             p.isolation,
		userEnv:               p.userEnv,
		approver:              turnApprover,
		userApprovalRequester: turnUserApprovalReq,
		approvalMode:          turnApprovalMode,
		observer:              p.observer,
		confined:              sbFS != nil,
		onUsage: func(u llm.Usage) {
			if !hasUsage(u) {
				return
			}
			totalUsage.Add(u)
			p.observer.OnUsage(u)
			if p.sess != nil {
				_ = r.Store.AppendUsage(p.sess, u)
			}
		},
	}

	for turn := 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return &TurnResult{FinalMessage: lastMsg, Usage: totalUsage, Turns: turn - 1}, err
		}

		var msgs []llm.Message
		if p.sess != nil {
			if p.model.Vision {
				hydrated, err := p.sess.HydrateMessages(p.sess.Messages)
				if err != nil {
					return nil, err
				}
				msgs = hydrated
			} else {
				msgs = p.sess.Messages
			}
		} else {
			msgs = p.messages
		}

		genReq := &llm.GenerateRequest{
			Model:               p.model,
			SystemPrompt:        systemPrompt,
			Messages:            msgs,
			Tools:               toolDefs,
			ThinkingOverride:    effectiveThinking,
			TemperatureOverride: tempOverride,
		}

		resp, err := provider.Stream(ctx, genReq, func(ev llm.StreamEvent) error {
			switch ev.Type {
			case llm.EventThinkingDelta:
				p.observer.OnThinkingDelta(ev.Thinking)
			case llm.EventTextDelta:
				p.observer.OnTextDelta(ev.Text)
			}
			return nil
		})
		if err != nil {
			return &TurnResult{FinalMessage: lastMsg, Usage: totalUsage, Turns: turn}, err
		}

		lastMsg = resp.Message
		totalUsage.Add(resp.Usage)
		p.observer.OnUsage(resp.Usage)

		toolCalls := resp.Message.ToolCalls()
		if len(resp.Message.Parts) > 0 {
			if p.sess != nil {
				if err := r.Store.AppendMessage(p.sess, resp.Message); err != nil {
					return nil, fmt.Errorf("persist assistant message: %w", err)
				}
			} else {
				p.messages = append(p.messages, resp.Message)
			}
		}
		if p.sess != nil && hasUsage(resp.Usage) {
			_ = r.Store.AppendUsage(p.sess, resp.Usage)
		}

		if len(toolCalls) == 0 {
			p.observer.OnTurnEnd(resp.StopReason)
			return &TurnResult{
				FinalMessage: resp.Message,
				Messages:     p.messages,
				Usage:        totalUsage,
				Turns:        turn,
			}, nil
		}

		// Execute tool calls sequentially so mutating operations & approval prompts stay deterministic.
		ectx := &tools.ExecContext{
			User:                  p.user,
			WorkDir:               p.workDir,
			Model:                 p.model,
			Agent:                 p.agent,
			Skills:                skillMap,
			Subagents:             subMap,
			Approver:              turnApprover,
			UserApprovalRequester: turnUserApprovalReq,
			PathPolicy:            r.PathPolicy,
			Sandbox:               sbFS,
			Isolation:             bashIso,
			UserEnv:               p.userEnv,
			SubagentRunner:        subRunner,
			Depth:                 p.depth,
		}

		resultParts := make([]llm.ContentPart, 0, len(toolCalls))
		var execErr error
		for i, tc := range toolCalls {
			if cerr := ctx.Err(); cerr != nil {
				execErr = cerr
				errMsg := "tool execution interrupted before completion"
				for _, rem := range toolCalls[i:] {
					resultParts = append(resultParts, llm.ToolResultPart(
						rem.ToolCallID, rem.ToolName,
						[]llm.ContentPart{llm.TextPart(errMsg)}, true,
					))
				}
				break
			}
			res, err := r.executeOneTool(ctx, toolReg, ectx, tc, p.observer, turnApprovalMode, turnApprover)
			if err != nil {
				execErr = err
				// Persist synthetic error tool results for the interrupted call and any remaining calls
				// so the persisted conversation history remains valid for subsequent API turns.
				errMsg := "tool execution interrupted before completion"
				if !errors.Is(err, context.Canceled) {
					errMsg = fmt.Sprintf("tool execution aborted: %v", err)
				}
				for _, rem := range toolCalls[i:] {
					resultParts = append(resultParts, llm.ToolResultPart(
						rem.ToolCallID, rem.ToolName,
						[]llm.ContentPart{llm.TextPart(errMsg)}, true,
					))
				}
				break
			}
			resultParts = append(resultParts, llm.ToolResultPart(tc.ToolCallID, tc.ToolName, res.Parts, res.IsError))
			if cerr := ctx.Err(); cerr != nil && i+1 < len(toolCalls) {
				execErr = cerr
				errMsg := "tool execution interrupted before completion"
				for _, rem := range toolCalls[i+1:] {
					resultParts = append(resultParts, llm.ToolResultPart(
						rem.ToolCallID, rem.ToolName,
						[]llm.ContentPart{llm.TextPart(errMsg)}, true,
					))
				}
				break
			}
		}

		toolMsg := llm.Message{
			Role:  llm.RoleTool,
			Parts: resultParts,
		}
		if p.sess != nil {
			if err := r.Store.AppendMessage(p.sess, toolMsg); err != nil {
				if execErr != nil {
					return &TurnResult{FinalMessage: lastMsg, Usage: totalUsage, Turns: turn}, execErr
				}
				return nil, fmt.Errorf("persist tool results: %w", err)
			}
		} else {
			p.messages = append(p.messages, toolMsg)
		}
		if execErr != nil {
			return &TurnResult{FinalMessage: lastMsg, Messages: p.messages, Usage: totalUsage, Turns: turn}, execErr
		}
	}

	return &TurnResult{FinalMessage: lastMsg, Messages: p.messages, Usage: totalUsage, Turns: maxTurns},
		fmt.Errorf("reached max_turns limit (%d) without a final response", maxTurns)
}

func (r *Runner) executeOneTool(
	ctx context.Context,
	toolReg *tools.Registry,
	ectx *tools.ExecContext,
	tc llm.ContentPart,
	obs Observer,
	approvalMode tools.ApprovalMode,
	approver tools.Approver,
) (tools.Result, error) {
	if ectx.Model != nil && !ectx.Model.Tools {
		res := tools.ErrorResult(fmt.Sprintf("tool %q cannot run because model %q has tools disabled", tc.ToolName, ectx.Model.Name))
		obs.OnToolCallStart(tc.ToolCallID, tc.ToolName, tc.ToolName)
		obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
		return res, nil
	}
	t, ok := toolReg.Get(tc.ToolName)
	if !ok {
		res := tools.ErrorResult(fmt.Sprintf("unknown tool %q", tc.ToolName))
		obs.OnToolCallStart(tc.ToolCallID, tc.ToolName, tc.ToolName)
		obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
		return res, nil
	}
	if ectx.Agent != nil && !ectx.Agent.AllowsTool(tc.ToolName) {
		res := tools.ErrorResult(fmt.Sprintf("tool %q is not permitted for agent %q", tc.ToolName, ectx.Agent.Name))
		obs.OnToolCallStart(tc.ToolCallID, tc.ToolName, tc.ToolName)
		obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
		return res, nil
	}

	summary, detail := t.Summarize(tc.ToolArguments)
	if summary == "" {
		summary = tc.ToolName
	}
	obs.OnToolCallStart(tc.ToolCallID, tc.ToolName, summary)

	if t.Mutating() {
		allowed, err := authorizeWith(ctx, approvalMode, approver, tools.ApprovalRequest{
			ToolName: tc.ToolName,
			Summary:  summary,
			Detail:   detail,
		})
		if err != nil {
			if errors.Is(err, tools.ErrApprovalTimeout) {
				res := tools.ErrorResult(fmt.Sprintf("execution of %s timed out waiting for approval", tc.ToolName))
				obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
				return res, nil
			}
			obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, tools.ErrorResult(abortedToolMessage(err)))
			return tools.Result{}, err
		}
		if !allowed {
			res := tools.ErrorResult(fmt.Sprintf("execution of %s was denied by approval policy", tc.ToolName))
			obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
			return res, nil
		}
	}

	res, err := t.Execute(ctx, ectx, tc.ToolArguments)
	if err != nil {
		obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, tools.ErrorResult(abortedToolMessage(err)))
		return tools.Result{}, err
	}
	obs.OnToolCallResult(tc.ToolCallID, tc.ToolName, res)
	return res, nil
}

func abortedToolMessage(err error) string {
	if errors.Is(err, context.Canceled) {
		return "tool execution interrupted before completion"
	}
	return fmt.Sprintf("tool execution aborted: %v", err)
}

func filterBashUserEnv(reg *config.Registry, ag *config.AgentConfig, userEnv map[string]string) map[string]string {
	if len(userEnv) == 0 {
		return nil
	}
	if reg == nil {
		return userEnv
	}
	allowedBySkill := make(map[string]bool)
	for _, sk := range PermittedSkills(reg, ag) {
		for _, sp := range sk.UserEnv {
			if sp.Name != "" {
				allowedBySkill[sp.Name] = true
			}
		}
	}
	declaredSomewhere := make(map[string]bool)
	for _, sk := range reg.Skills {
		if sk == nil {
			continue
		}
		for _, sp := range sk.UserEnv {
			if sp.Name != "" {
				declaredSomewhere[sp.Name] = true
			}
		}
	}
	for _, srv := range reg.MCPServers {
		if srv == nil {
			continue
		}
		for _, sp := range srv.UserEnv {
			if sp.Name != "" {
				declaredSomewhere[sp.Name] = true
			}
		}
	}
	scoped := make(map[string]string, len(userEnv))
	for k, v := range userEnv {
		if v == "" {
			continue
		}
		if declaredSomewhere[k] && !allowedBySkill[k] {
			continue
		}
		scoped[k] = v
	}
	if len(scoped) == 0 {
		return nil
	}
	return scoped
}

func hasUsage(u llm.Usage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 || u.ThinkingTokens > 0
}

func authorizeWith(ctx context.Context, mode tools.ApprovalMode, approver tools.Approver, req tools.ApprovalRequest) (bool, error) {
	if mode == "" {
		mode = tools.ApprovalAsk
	}
	switch mode {
	case tools.ApprovalAuto:
		return true, nil
	case tools.ApprovalReadOnly:
		return false, nil
	case tools.ApprovalAsk:
		if approver == nil {
			return false, nil
		}
		return approver.Approve(ctx, req)
	default:
		return false, fmt.Errorf("unknown approval mode %q", mode)
	}
}

func (r *Runner) buildProvider(model *config.ModelConfig) (llm.Provider, error) {
	if r.ProviderFactory != nil {
		return r.ProviderFactory(model)
	}
	return factory.NewProvider(model, r.HTTPClient)
}

func (r *Runner) observer() Observer {
	if r.Observer != nil {
		return r.Observer
	}
	return NopObserver{}
}

type subagentAdapter struct {
	runner                *Runner
	user                  string
	sessionID             string
	workDir               string
	isolation             *sandbox.UserIsolation
	userEnv               map[string]string
	approver              tools.Approver
	userApprovalRequester tools.UserApprovalRequester
	approvalMode          tools.ApprovalMode
	observer              Observer
	confined              bool
	onUsage               func(llm.Usage)
}

func (a *subagentAdapter) RunSubagent(ctx context.Context, targetAgent, task string, depth int) (string, error) {
	if a.runner == nil || a.runner.Registry == nil {
		return "", errors.New("subagent delegation requires a configured registry")
	}
	ag, err := a.runner.Registry.ResolveAgent(targetAgent)
	if err != nil {
		return "", err
	}
	model, err := a.runner.Registry.ResolveModel(ag)
	if err != nil {
		return "", err
	}

	iso := a.isolation
	if iso == nil && a.confined {
		iso = &sandbox.UserIsolation{
			Mode:    sandbox.ModeOff,
			User:    a.user,
			RootDir: a.runner.Registry.RootDir,
			WorkDir: a.workDir,
		}
	}

	obs := a.observer
	if obs == nil {
		obs = a.runner.observer()
	}
	obs.OnSubagentStart(targetAgent, task, depth)
	res, err := a.runner.runLoop(ctx, loopParams{
		user:                  a.user,
		sessionID:             a.sessionID,
		workDir:               a.workDir,
		agent:                 ag,
		model:                 model,
		messages:              []llm.Message{{Role: llm.RoleUser, Parts: []llm.ContentPart{llm.TextPart(task)}}},
		isolation:             iso,
		userEnv:               a.userEnv,
		approver:              a.approver,
		userApprovalRequester: a.userApprovalRequester,
		approvalMode:          a.approvalMode,
		depth:                 depth,
		observer:              NopObserver{},
	})
	if res != nil && a.onUsage != nil && hasUsage(res.Usage) {
		a.onUsage(res.Usage)
	}
	obs.OnSubagentEnd(targetAgent, err)
	if err != nil {
		return "", err
	}
	return res.FinalMessage.TextContent(), nil
}
