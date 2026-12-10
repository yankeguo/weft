package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/mcp"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/tui"
	"github.com/yankeguo/weft/internal/ui"
)

type replState struct {
	mu               sync.Mutex
	app              *App
	rootDir          string // Captured startup weft root (survives os.Chdir into workspace)
	reg              *config.Registry
	store            *session.Store
	uctx             *session.UserContext
	isolation        *sandbox.UserIsolation
	mcpMgr           *mcp.Manager
	sess             *session.Session
	ag               *config.AgentConfig
	model            *config.ModelConfig
	thinkingOverride *config.ThinkingConfig
	approvalMode     tools.ApprovalMode
	approver         tools.Approver
	renderer         *ui.TerminalRenderer
	pendingImages    []llm.ContentPart
	usage            llm.Usage
}

func (a *App) cmdChat(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindRun(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft [chat] [flags]\n\nStart an interactive full-screen terminal session (falls back to line mode if stdin is not a TTY).")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	uctx, err := session.ResolveUserContext(reg.RootDir, base.User)
	if err != nil {
		return err
	}
	isoMode, err := base.effectiveIsolation()
	if err != nil {
		return err
	}
	iso, err := sandbox.PrepareUser(reg.RootDir, uctx, isoMode)
	if err != nil {
		return err
	}
	if err := a.enterUserWorkspace(uctx); err != nil {
		return err
	}

	ag, err := reg.ResolveAgent(base.Agent)
	if err != nil {
		return err
	}
	model, err := reg.ResolveModel(ag)
	if err != nil {
		return err
	}

	var thinkingOverride *config.ThinkingConfig
	if base.Thinking != "" {
		tc, err := config.ParseThinkingEffort(base.Thinking)
		if err != nil {
			return err
		}
		thinkingOverride = &tc
	}

	approvalMode, err := base.effectiveApproval(tools.ApprovalAsk)
	if err != nil {
		return err
	}

	store := session.NewStore(reg.RootDir)
	sess, err := loadOrCreateSession(store, uctx, base.Session, ag.Name, model.Name)
	if err != nil {
		return err
	}

	if base.Session != "" && base.Agent == "" && sess.Meta.Agent != "" {
		if restored, err := reg.ResolveAgent(sess.Meta.Agent); err == nil {
			if m, merr := reg.ResolveModel(restored); merr == nil {
				ag = restored
				model = m
			}
		}
	}

	mcpMgr := mcp.NewManager(a.HTTPClient, a.version())
	defer mcpMgr.Close()

	st := &replState{
		app:              a,
		rootDir:          reg.RootDir,
		reg:              reg,
		store:            store,
		uctx:             uctx,
		isolation:        iso,
		mcpMgr:           mcpMgr,
		sess:             sess,
		ag:               ag,
		model:            model,
		thinkingOverride: thinkingOverride,
		approvalMode:     approvalMode,
		approver:         ui.NewTerminalApprover(a.Stdin, a.Stdout),
		renderer:         ui.NewTerminalRenderer(a.Stdout, a.Stdout, true),
		usage:            sess.Usage,
	}

	if a.isStdinTTY() {
		return tui.Run(ctx, &chatTUIController{st: st})
	}

	st.printBanner()
	return st.runScannerLoop(ctx)
}

func (st *replState) thinkingLabel() string {
	return st.model.EffectiveThinking(st.thinkingOverride).Label()
}

func (st *replState) printBanner() {
	fmt.Fprintf(st.app.Stdout, "weft %s interactive session\n", st.app.version())
	fmt.Fprintf(st.app.Stdout, "  root:      %s\n", st.rootDir)
	fmt.Fprintf(st.app.Stdout, "  user:      %s\n", st.uctx.User)
	fmt.Fprintf(st.app.Stdout, "  workspace: %s\n", st.uctx.WorkspaceDir)
	fmt.Fprintf(st.app.Stdout, "  isolation: %s\n", formatUserIsolation(st.isolation))
	fmt.Fprintf(st.app.Stdout, "  agent:     %s\n", st.ag.Name)
	fmt.Fprintf(st.app.Stdout, "  model:     %s (%s / %s, vision=%v, thinking=%s)\n",
		st.model.Name, st.model.Provider, st.model.EffectiveModelID(), st.model.Vision, st.thinkingLabel())
	if srvs := agent.PermittedMCPServers(st.reg, st.ag); len(srvs) > 0 {
		names := make([]string, 0, len(srvs))
		for _, srv := range srvs {
			names = append(names, srv.Name)
		}
		fmt.Fprintf(st.app.Stdout, "  mcp:       %s\n", strings.Join(names, ", "))
	}
	fmt.Fprintf(st.app.Stdout, "  session:   %s (%d msgs, %d assets)\n",
		st.sess.Meta.ID, len(st.sess.Messages), st.sess.AssetCount())
	fmt.Fprintln(st.app.Stdout, "Type /help for commands, Ctrl+C to interrupt a turn, Ctrl+D or /exit to quit.")
	fmt.Fprintln(st.app.Stdout)
}

func (st *replState) runScannerLoop(ctx context.Context) error {
	scanner := bufio.NewScanner(st.app.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		quit, err := st.handleLine(ctx, scanner.Text())
		if err != nil {
			fmt.Fprintf(st.app.Stderr, "error: %v\n", err)
		}
		if quit {
			return nil
		}
	}
	return scanner.Err()
}

func (st *replState) handleLine(ctx context.Context, raw string) (quit bool, err error) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return false, nil
	}
	if strings.HasPrefix(line, "/") {
		return st.handleSlashCommand(ctx, line)
	}
	return false, st.executeTurn(ctx, line, nil)
}

func (st *replState) handleSlashCommand(ctx context.Context, line string) (bool, error) {
	cmd, rest, _ := strings.Cut(line, " ")
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	rest = strings.TrimSpace(rest)

	switch cmd {
	case "/exit", "/quit", "/q":
		return true, nil
	case "/help", "/h":
		fmt.Fprint(st.app.Stdout, `Commands:
  /agent [name]              Show active agent (with bound model) or switch agent
  /thinking [effort]         Override thinking effort (none|minimal|low|medium|high|xhigh|max)
  /skills                    List available skills for the active agent
  /skill <name> [prompt]     Load a skill and optionally send a prompt immediately
  /mcp                       List configured MCP servers and active status
  /image <path> [prompt]     Attach a local image (immediately if prompt given, else queued for next message)
  /reload                    Hot-reload ./models, ./agents, ./skills, ./mcp_servers, ./.env from root
  /user                      Show active user, workspace, session directory, and asset count
  /sessions                  List sessions for the current user
  /resume <id|last>          Switch to an existing session
  /new                       Start a fresh session
  /clear                     Clear pending images and start a fresh session
  /usage                     Show cumulative token usage for the current session
  /prompt                    Print the assembled system prompt
  /exit                      Exit weft
`)
		return false, nil

	case "/agent":
		if rest == "" {
			fmt.Fprintf(st.app.Stdout, "Active agent: %s — %s\nAvailable:    %s\n\nBound Model:\n",
				st.ag.Name, st.ag.Description, strings.Join(st.reg.AgentNames(), ", "))
			st.app.printModelDetail(st.model)
			return false, nil
		}
		ag, err := st.reg.ResolveAgent(rest)
		if err != nil {
			return false, err
		}
		m, err := st.reg.ResolveModel(ag)
		if err != nil {
			return false, err
		}
		st.ag = ag
		st.model = m
		_ = st.store.AppendAgentSwitch(st.sess, ag.Name, m.Name)
		fmt.Fprintf(st.app.Stdout, "Switched agent to %s (model=%s, %s / %s, vision=%v)\n",
			st.ag.Name, st.model.Name, st.model.Provider, st.model.EffectiveModelID(), st.model.Vision)
		return false, nil

	case "/thinking":
		if rest == "" {
			eff := st.model.EffectiveThinking(st.thinkingOverride)
			fmt.Fprintf(st.app.Stdout, "Thinking: enabled=%v effort=%q budget_tokens=%d\n", eff.Enabled, eff.Effort, eff.BudgetTokens)
			return false, nil
		}
		tc, err := config.ParseThinkingEffort(rest)
		if err != nil {
			return false, err
		}
		st.thinkingOverride = &tc
		fmt.Fprintf(st.app.Stdout, "Thinking override set to enabled=%v effort=%q\n", tc.Enabled, tc.Effort)
		return false, nil

	case "/skills":
		skills := agent.PermittedSkills(st.reg, st.ag)
		if len(skills) == 0 {
			fmt.Fprintln(st.app.Stdout, "No skills available for this agent.")
			return false, nil
		}
		for _, sk := range skills {
			fmt.Fprintf(st.app.Stdout, "  - %-20s %s\n", sk.Name, sk.Description)
		}
		return false, nil

	case "/skill":
		if rest == "" {
			return false, errors.New("usage: /skill <name> [prompt]")
		}
		name, msg, _ := strings.Cut(rest, " ")
		sk, ok := st.reg.Skills[name]
		if !ok {
			return false, fmt.Errorf("skill %q not found", name)
		}
		if !st.ag.AllowsSkill(name) {
			return false, fmt.Errorf("skill %q is not permitted for agent %q", name, st.ag.Name)
		}
		skillPrompt := buildSkillTurnPrompt(sk, msg)
		return false, st.executeTurn(ctx, skillPrompt, nil)

	case "/mcp":
		names := st.reg.MCPServerNames()
		if len(names) == 0 {
			fmt.Fprintln(st.app.Stdout, "No MCP servers configured in ./mcp_servers/.")
			return false, nil
		}
		for _, n := range names {
			srv := st.reg.MCPServers[n]
			status := "active"
			if !srv.Enabled {
				status = "disabled"
			} else if !st.ag.AllowsMCPServer(n) {
				status = "not bound to agent"
			}
			fmt.Fprintf(st.app.Stdout, "  - %-18s %-15s scope=%-7s (%s)  %s\n", srv.Name, srv.Transport, srv.EffectiveScope(), status, srv.TargetSummary())
		}
		return false, nil

	case "/image":
		if rest == "" {
			return false, errors.New("usage: /image <path> [optional prompt]")
		}
		imgPath, msg, hasMsg := splitPathAndPrompt(rest)
		resolved := resolveInputImagePath(imgPath, st.uctx.WorkspaceDir, st.rootDir)
		part, err := tools.LoadImageFile(resolved)
		if err != nil {
			return false, err
		}
		if hasMsg && strings.TrimSpace(msg) != "" {
			return false, st.executeTurn(ctx, strings.TrimSpace(msg), []llm.ContentPart{part})
		}
		st.pendingImages = append(st.pendingImages, part)
		fmt.Fprintf(st.app.Stdout, "Attached image %s (%s, %s). Send your next message to include it.\n",
			part.OrigName, part.MIMEType, llm.FormatByteSize(part.Size))
		return false, nil

	case "/reload":
		newReg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		st.reg = newReg
		if st.mcpMgr != nil {
			_ = st.mcpMgr.Close()
		}
		var warnings []string
		if ag, err := newReg.ResolveAgent(st.ag.Name); err == nil {
			st.ag = ag
		} else {
			warnings = append(warnings, fmt.Sprintf("active agent %q no longer exists (keeping previous in memory)", st.ag.Name))
		}
		if m, err := newReg.ResolveModel(st.ag); err == nil {
			st.model = m
		} else {
			warnings = append(warnings, fmt.Sprintf("bound model could not be resolved: %v", err))
		}
		fmt.Fprintf(st.app.Stdout, "Reloaded configs from %s: %d model(s), %d agent(s), %d skill(s), %d mcp server(s).\n",
			st.rootDir, len(st.reg.Models), len(st.reg.Agents), len(st.reg.Skills), len(st.reg.MCPServers))
		for _, w := range warnings {
			fmt.Fprintf(st.app.Stdout, "  warning: %s\n", w)
		}
		if diags := newReg.Validate(); len(diags) > 0 {
			fmt.Fprintf(st.app.Stdout, "  config check: %d issue(s) found (run `weft check` for details)\n", len(diags))
		}
		return false, nil

	case "/user":
		fmt.Fprintf(st.app.Stdout, "Root:        %s\n", st.rootDir)
		fmt.Fprintf(st.app.Stdout, "User:        %s\n", st.uctx.User)
		fmt.Fprintf(st.app.Stdout, "User Dir:    %s\n", st.uctx.UserDir)
		fmt.Fprintf(st.app.Stdout, "Workspace:   %s\n", st.uctx.WorkspaceDir)
		fmt.Fprintf(st.app.Stdout, "Session:     %s\n", st.sess.Meta.ID)
		fmt.Fprintf(st.app.Stdout, "Session Dir: %s\n", st.sess.Dir)
		fmt.Fprintf(st.app.Stdout, "Assets:      %d file(s)\n", st.sess.AssetCount())
		return false, nil

	case "/sessions":
		sums, err := st.store.List(st.uctx.User)
		if err != nil {
			return false, err
		}
		if len(sums) == 0 {
			fmt.Fprintln(st.app.Stdout, "No saved sessions.")
			return false, nil
		}
		for _, s := range sums {
			mark := " "
			if s.Meta.ID == st.sess.Meta.ID {
				mark = "*"
			}
			fmt.Fprintf(st.app.Stdout, "%s %s  model=%-14s msgs=%-3d assets=%-2d  %s\n",
				mark, s.Meta.ID, s.Meta.Model, s.MessageCount, s.AssetCount, s.Meta.Title)
		}
		return false, nil

	case "/resume":
		if rest == "" {
			return false, errors.New("usage: /resume <session-id|last>")
		}
		loaded, err := st.resumeSession(rest)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(st.app.Stdout, "Resumed session %s (%d msgs, %d assets, agent=%s, model=%s)\n",
			loaded.Meta.ID, len(loaded.Messages), loaded.AssetCount(), st.ag.Name, st.model.Name)
		return false, nil

	case "/new", "/clear":
		sess, err := st.startNewSession()
		if err != nil {
			return false, err
		}
		fmt.Fprintf(st.app.Stdout, "Started new session %s\n", sess.Meta.ID)
		return false, nil

	case "/usage":
		u := st.sess.Usage
		fmt.Fprintf(st.app.Stdout, "Session %s token usage: in=%d out=%d thinking=%d cache_read=%d cache_write=%d\n",
			st.sess.Meta.ID, u.InputTokens, u.OutputTokens, u.ThinkingTokens, u.CacheReadTokens, u.CacheWriteTokens)
		return false, nil

	case "/prompt":
		fmt.Fprintln(st.app.Stdout, agent.ComposeSystemPrompt(st.reg, st.ag, st.model, st.uctx.WorkDir, st.uctx.User))
		return false, nil

	default:
		return false, fmt.Errorf("unknown command %q (type /help)", cmd)
	}
}

func (st *replState) resumeSession(target string) (*session.Session, error) {
	var loaded *session.Session
	var err error
	if target == "last" || target == "latest" {
		loaded, err = st.store.Latest(st.uctx.User)
	} else {
		loaded, err = st.store.Load(st.uctx.User, target)
	}
	if err != nil {
		return nil, err
	}
	if st.sess != nil && st.sess.Meta.ID != loaded.Meta.ID && st.mcpMgr != nil {
		_ = st.mcpMgr.CloseSession(st.uctx.User, st.sess.Meta.ID)
	}
	st.sess = loaded
	st.usage = loaded.Usage
	st.pendingImages = nil
	if loaded.Meta.Agent != "" {
		if ag, err := st.reg.ResolveAgent(loaded.Meta.Agent); err == nil {
			st.ag = ag
		}
	}
	if m, err := st.reg.ResolveModel(st.ag); err == nil {
		st.model = m
	}
	return loaded, nil
}

func (st *replState) startNewSession() (*session.Session, error) {
	sess, err := st.store.Create(st.uctx, session.Meta{
		Channel: "cli",
		Agent:   st.ag.Name,
		Model:   st.model.Name,
		WorkDir: st.uctx.WorkDir,
	})
	if err != nil {
		return nil, err
	}
	if st.sess != nil && st.mcpMgr != nil {
		_ = st.mcpMgr.CloseSession(st.uctx.User, st.sess.Meta.ID)
	}
	st.sess = sess
	st.usage = llm.Usage{}
	st.pendingImages = nil
	return sess, nil
}

func (st *replState) executeTurn(ctx context.Context, text string, extraImages []llm.ContentPart) error {
	parts := make([]llm.ContentPart, 0, 1+len(st.pendingImages)+len(extraImages))
	if text != "" {
		parts = append(parts, llm.TextPart(text))
	}
	parts = append(parts, st.pendingImages...)
	parts = append(parts, extraImages...)

	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-turnCtx.Done():
		}
	}()

	runner := &agent.Runner{
		Registry:     st.reg,
		Store:        st.store,
		Tools:        tools.DefaultRegistry(),
		HTTPClient:   st.app.HTTPClient,
		Approver:     st.approver,
		ApprovalMode: st.approvalMode,
		Observer:     st.renderer,
		Isolation:    st.isolation,
		MCPManager:   st.mcpMgr,
	}

	res, err := runner.RunTurn(turnCtx, agent.TurnRequest{
		Session:          st.sess,
		UserContext:      st.uctx,
		Agent:            st.ag,
		Model:            st.model,
		ThinkingOverride: st.thinkingOverride,
		UserParts:        parts,
	})
	if res != nil {
		st.usage = st.sess.Usage
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			st.renderer.Reset()
			fmt.Fprintln(st.app.Stdout, "[Interrupted]")
			return nil
		}
		return err
	}
	st.usage = st.sess.Usage
	st.pendingImages = nil
	return nil
}

func buildSkillTurnPrompt(sk *config.SkillConfig, msg string) string {
	prompt := fmt.Sprintf("Apply skill %q (base dir: %s):\n\n%s", sk.Name, sk.BaseDir, sk.Body)
	if strings.TrimSpace(msg) != "" {
		return prompt + "\n\nUser request:\n" + strings.TrimSpace(msg)
	}
	return prompt + "\n\nAcknowledge that you have loaded this skill and ask how I would like to proceed."
}

func splitPathAndPrompt(s string) (path, prompt string, hasPrompt bool) {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return "", "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		if end := strings.IndexByte(s[1:], quote); end >= 0 {
			p := s[1 : 1+end]
			rest := strings.TrimSpace(s[2+end:])
			return p, rest, rest != ""
		}
	}
	p, rest, ok := strings.Cut(s, " ")
	return p, strings.TrimSpace(rest), ok && strings.TrimSpace(rest) != ""
}

// chatTUIController adapts replState to the shared full-screen Bubble Tea TUI.
type chatTUIController struct {
	st *replState
}

var chatSlashCommands = []tui.SlashCommand{
	{Name: "/agent", ArgsHint: "[name]", Description: "Show active agent & bound model, or switch agent"},
	{Name: "/thinking", ArgsHint: "[effort]", Description: "Override thinking effort (none|minimal|low|medium|high|xhigh|max)"},
	{Name: "/skills", Description: "List available skills for the active agent"},
	{Name: "/skill", ArgsHint: "<name> [prompt]", Description: "Load a skill and optionally run a prompt"},
	{Name: "/mcp", Description: "List configured MCP servers and active status"},
	{Name: "/image", ArgsHint: "<path> [prompt]", Description: "Attach a local image to the next or current turn"},
	{Name: "/reload", Description: "Hot-reload models/, agents/, skills/, mcp_servers/, .env from root"},
	{Name: "/user", Description: "Show active user, workspace, session path, and asset count"},
	{Name: "/sessions", Description: "List saved sessions for the current user"},
	{Name: "/resume", ArgsHint: "<id|last>", Description: "Switch to an existing saved session"},
	{Name: "/new", Description: "Start a fresh session"},
	{Name: "/clear", Description: "Clear staged images and start a fresh session"},
	{Name: "/usage", Description: "Show cumulative token usage for the current session"},
	{Name: "/prompt", Description: "Inspect the assembled system prompt"},
	{Name: "/help", Description: "Show available commands and keyboard shortcuts"},
	{Name: "/exit", Description: "Exit weft"},
}

var thinkingEfforts = []string{
	config.EffortNone, config.EffortMinimal, config.EffortLow,
	config.EffortMedium, config.EffortHigh, config.EffortXHigh, config.EffortMax,
}

func (c *chatTUIController) Status() tui.StatusSnapshot {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	imgs := make([]string, 0, len(c.st.pendingImages))
	for _, p := range c.st.pendingImages {
		imgs = append(imgs, p.OrigName)
	}
	return tui.StatusSnapshot{
		Mode:          "chat",
		Version:       c.st.app.version(),
		User:          c.st.uctx.User,
		Location:      c.st.uctx.WorkspaceDir,
		Agent:         c.st.ag.Name,
		Model:         c.st.model.Name,
		Provider:      c.st.model.Provider,
		ModelID:       c.st.model.EffectiveModelID(),
		Vision:        c.st.model.Vision,
		Thinking:      c.st.thinkingLabel(),
		SessionID:     c.st.sess.Meta.ID,
		PendingImages: imgs,
		Usage:         c.st.usage,
	}
}

func (c *chatTUIController) Commands() []tui.SlashCommand {
	return chatSlashCommands
}

func (c *chatTUIController) CompleteArg(cmd, prefix string) []string {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	var candidates []string
	switch cmd {
	case "/agent":
		candidates = c.st.reg.AgentNames()
	case "/skill":
		for _, sk := range agent.PermittedSkills(c.st.reg, c.st.ag) {
			candidates = append(candidates, sk.Name)
		}
	case "/thinking":
		candidates = thinkingEfforts
	case "/resume":
		candidates = append(candidates, "last")
		if sums, err := c.st.store.List(c.st.uctx.User); err == nil {
			for _, s := range sums {
				candidates = append(candidates, s.Meta.ID)
			}
		}
	}
	var out []string
	lowPrefix := strings.ToLower(prefix)
	for _, cand := range candidates {
		if strings.HasPrefix(strings.ToLower(cand), lowPrefix) {
			out = append(out, cand)
		}
	}
	return out
}

func (c *chatTUIController) HistoryFile() string {
	return filepath.Join(c.st.uctx.UserDir, ".history")
}

func (c *chatTUIController) InitialBlocks() []tui.Block {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	readyBody := fmt.Sprintf(
		"- **Agent**: `%s` · **Model**: `%s` (`%s` / `%s`, vision=`%v`, thinking=`%s`)\n- **User**: `%s` · **Workspace**: `%s`\n- **Isolation**: `%s`\n- **Session**: `%s` (%d msgs, %d assets)",
		c.st.ag.Name, c.st.model.Name, c.st.model.Provider, c.st.model.EffectiveModelID(),
		c.st.model.Vision, c.st.thinkingLabel(),
		c.st.uctx.User, c.st.uctx.WorkspaceDir,
		formatUserIsolation(c.st.isolation),
		c.st.sess.Meta.ID, len(c.st.sess.Messages), c.st.sess.AssetCount(),
	)
	if srvs := agent.PermittedMCPServers(c.st.reg, c.st.ag); len(srvs) > 0 {
		names := make([]string, 0, len(srvs))
		for _, srv := range srvs {
			names = append(names, "`"+srv.Name+"`")
		}
		readyBody += "\n- **MCP Servers**: " + strings.Join(names, ", ")
	}
	blocks := []tui.Block{
		{
			Kind:  tui.BlockSystem,
			Title: "Session Ready",
			Body:  readyBody,
			Done:  true,
		},
	}
	blocks = append(blocks, sessionMessagesToBlocks(c.st.sess)...)
	return blocks
}

func sessionMessagesToBlocks(sess *session.Session) []tui.Block {
	toolReg := tools.DefaultRegistry()
	var blocks []tui.Block
	for _, msg := range sess.Messages {
		switch msg.Role {
		case llm.RoleUser:
			var imgs []string
			for _, p := range msg.Parts {
				if p.Type == llm.PartImage {
					name := p.OrigName
					if name == "" {
						name = p.AssetPath
					}
					imgs = append(imgs, name)
				}
			}
			blocks = append(blocks, tui.Block{
				Kind:   tui.BlockUser,
				Body:   msg.TextContent(),
				Images: imgs,
				Done:   true,
			})
		case llm.RoleAssistant:
			for _, p := range msg.Parts {
				switch p.Type {
				case llm.PartThinking:
					if strings.TrimSpace(p.Thinking) != "" {
						blocks = append(blocks, tui.Block{
							Kind: tui.BlockThinking,
							Body: p.Thinking,
							Done: true,
						})
					}
				case llm.PartText:
					if strings.TrimSpace(p.Text) != "" {
						blocks = append(blocks, tui.Block{
							Kind:      tui.BlockAssistant,
							ModelName: sess.Meta.Model,
							Body:      p.Text,
							Done:      true,
						})
					}
				case llm.PartToolCall:
					summary := ""
					if t, ok := toolReg.Get(p.ToolName); ok {
						summary, _ = t.Summarize(p.ToolArguments)
					}
					if summary == "" {
						summary = fmt.Sprintf("%s %s", p.ToolName, string(p.ToolArguments))
					}
					blocks = append(blocks, tui.Block{
						Kind:     tui.BlockTool,
						ToolID:   p.ToolCallID,
						ToolName: p.ToolName,
						Summary:  summary,
						Done:     true,
					})
				}
			}
		case llm.RoleTool:
			for _, p := range msg.Parts {
				if p.Type != llm.PartToolResult {
					continue
				}
				preview := tools.SummarizeParts(p.ToolResult, 140)
				for i := len(blocks) - 1; i >= 0; i-- {
					if blocks[i].Kind == tui.BlockTool && blocks[i].ToolID == p.ToolCallID {
						blocks[i].Result = preview
						blocks[i].IsError = p.IsError
						break
					}
				}
			}
		}
	}
	return blocks
}

func (c *chatTUIController) HandleCommand(_ context.Context, line string) tui.CommandResult {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	cmd, rest, _ := strings.Cut(line, " ")
	cmd = strings.ToLower(strings.TrimSpace(cmd))
	rest = strings.TrimSpace(rest)

	switch cmd {
	case "/exit", "/quit", "/q":
		return tui.CommandResult{Quit: true}
	case "/help", "/h":
		var sb strings.Builder
		sb.WriteString("| Command | Description |\n| --- | --- |\n")
		for _, sc := range chatSlashCommands {
			name := sc.Name
			if sc.ArgsHint != "" {
				name += " " + sc.ArgsHint
			}
			fmt.Fprintf(&sb, "| `%s` | %s |\n", name, sc.Description)
		}
		sb.WriteString("\n**Shortcuts**: `Enter` send · `Ctrl+J` / `Alt+Enter` newline · `Ctrl+T` toggle thinking · `PgUp/PgDn` or mouse wheel scroll · `Esc`/`Ctrl+C` interrupt turn · `Ctrl+D` quit")
		return tui.CommandResult{Output: sb.String()}

	case "/agent":
		if rest == "" {
			m := c.st.model
			out := fmt.Sprintf(
				"- **Active Agent**: `%s` — %s\n- **Available Agents**: `%s`\n- **Bound Model**: `%s` (`%s` / `%s`)\n- **URL**: `%s`\n- **API Key**: `%s`\n- **Capabilities**: vision=`%v`, tools=`%v`, streaming=`%v`, thinking=`%s`",
				c.st.ag.Name, c.st.ag.Description,
				strings.Join(c.st.reg.AgentNames(), "`, `"),
				m.Name, m.Provider, m.EffectiveModelID(),
				m.EffectiveURL(), m.MaskedAPIKey(),
				m.Vision, m.Tools, m.Streaming, c.st.thinkingLabel(),
			)
			return tui.CommandResult{Output: out}
		}
		ag, err := c.st.reg.ResolveAgent(rest)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		m, err := c.st.reg.ResolveModel(ag)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		c.st.ag = ag
		c.st.model = m
		_ = c.st.store.AppendAgentSwitch(c.st.sess, ag.Name, m.Name)
		return tui.CommandResult{
			Output: fmt.Sprintf("Switched agent to **`%s`** (bound model: `%s` · `%s` / `%s`, vision=`%v`).",
				ag.Name, m.Name, m.Provider, m.EffectiveModelID(), m.Vision),
		}

	case "/thinking":
		if rest == "" {
			eff := c.st.model.EffectiveThinking(c.st.thinkingOverride)
			return tui.CommandResult{
				Output: fmt.Sprintf("Thinking: `enabled=%v`, `effort=%q`, `budget_tokens=%d`", eff.Enabled, eff.Effort, eff.BudgetTokens),
			}
		}
		tc, err := config.ParseThinkingEffort(rest)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		c.st.thinkingOverride = &tc
		return tui.CommandResult{
			Output: fmt.Sprintf("Thinking override set to **`%s`** (`enabled=%v`).", c.st.thinkingLabel(), tc.Enabled),
		}

	case "/skills":
		skills := agent.PermittedSkills(c.st.reg, c.st.ag)
		if len(skills) == 0 {
			return tui.CommandResult{Output: "No skills available for this agent."}
		}
		var sb strings.Builder
		sb.WriteString("| Skill | Files | Description |\n| --- | --- | --- |\n")
		for _, sk := range skills {
			fmt.Fprintf(&sb, "| `%s` | %d | %s |\n", sk.Name, len(sk.Files), sk.Description)
		}
		return tui.CommandResult{Output: sb.String()}

	case "/skill":
		if rest == "" {
			return tui.CommandResult{Output: "Usage: `/skill <name> [prompt]`", IsError: true}
		}
		name, msg, _ := strings.Cut(rest, " ")
		sk, ok := c.st.reg.Skills[name]
		if !ok {
			return tui.CommandResult{Output: fmt.Sprintf("skill %q not found", name), IsError: true}
		}
		if !c.st.ag.AllowsSkill(name) {
			return tui.CommandResult{Output: fmt.Sprintf("skill %q is not permitted for agent %q", name, c.st.ag.Name), IsError: true}
		}
		display := "/skill " + name
		if strings.TrimSpace(msg) != "" {
			display += " " + strings.TrimSpace(msg)
		}
		return tui.CommandResult{
			TriggerTurn:   buildSkillTurnPrompt(sk, msg),
			DisplayPrompt: display,
		}

	case "/mcp":
		names := c.st.reg.MCPServerNames()
		if len(names) == 0 {
			return tui.CommandResult{Output: "No MCP servers configured in `./mcp_servers/`."}
		}
		var sb strings.Builder
		sb.WriteString("| Server | Transport | Scope | Status | Approval | Target |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, n := range names {
			srv := c.st.reg.MCPServers[n]
			status := "active"
			if !srv.Enabled {
				status = "disabled"
			} else if !c.st.ag.AllowsMCPServer(n) {
				status = "unbound"
			}
			fmt.Fprintf(&sb, "| `%s` | `%s` | `%s` | %s | `%s` | `%s` |\n",
				srv.Name, srv.Transport, srv.EffectiveScope(), status, srv.EffectiveApproval(), srv.TargetSummary())
		}
		return tui.CommandResult{Output: sb.String()}

	case "/image":
		if rest == "" {
			return tui.CommandResult{Output: "Usage: `/image <path> [optional prompt]`", IsError: true}
		}
		imgPath, msg, hasMsg := splitPathAndPrompt(rest)
		resolved := resolveInputImagePath(imgPath, c.st.uctx.WorkspaceDir, c.st.rootDir)
		part, err := tools.LoadImageFile(resolved)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		c.st.pendingImages = append(c.st.pendingImages, part)
		if hasMsg && strings.TrimSpace(msg) != "" {
			names := make([]string, 0, len(c.st.pendingImages))
			for _, p := range c.st.pendingImages {
				names = append(names, p.OrigName)
			}
			return tui.CommandResult{
				TriggerTurn:    strings.TrimSpace(msg),
				DisplayPrompt:  strings.TrimSpace(msg),
				AttachedImages: names,
			}
		}
		return tui.CommandResult{
			Output: fmt.Sprintf("Attached image **`%s`** (`%s`, %s). Send your next message to include it.",
				part.OrigName, part.MIMEType, llm.FormatByteSize(part.Size)),
		}

	case "/reload":
		newReg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		c.st.reg = newReg
		if c.st.mcpMgr != nil {
			_ = c.st.mcpMgr.Close()
		}
		var notes []string
		if ag, err := newReg.ResolveAgent(c.st.ag.Name); err == nil {
			c.st.ag = ag
		} else {
			notes = append(notes, fmt.Sprintf("- **Warning**: active agent `%s` no longer exists (keeping previous in memory)", c.st.ag.Name))
		}
		if m, err := newReg.ResolveModel(c.st.ag); err == nil {
			c.st.model = m
		} else {
			notes = append(notes, fmt.Sprintf("- **Warning**: bound model could not be resolved: %v", err))
		}
		summary := fmt.Sprintf("Reloaded configs from `%s`: **%d** model(s), **%d** agent(s), **%d** skill(s), **%d** mcp server(s).",
			c.st.rootDir, len(newReg.Models), len(newReg.Agents), len(newReg.Skills), len(newReg.MCPServers))
		if diags := newReg.Validate(); len(diags) > 0 {
			notes = append(notes, fmt.Sprintf("- **Config check**: %d issue(s) found (run `weft check` for details)", len(diags)))
		}
		if len(notes) > 0 {
			return tui.CommandResult{Output: summary + "\n\n" + strings.Join(notes, "\n")}
		}
		return tui.CommandResult{
			Output:    fmt.Sprintf("Reloaded configs: %d model(s), %d agent(s), %d skill(s), %d mcp server(s).", len(newReg.Models), len(newReg.Agents), len(newReg.Skills), len(newReg.MCPServers)),
			IsSuccess: true,
		}

	case "/user":
		return tui.CommandResult{
			Output: fmt.Sprintf(
				"- **Root**: `%s`\n- **User**: `%s`\n- **Workspace**: `%s`\n- **Session**: `%s`\n- **Session Dir**: `%s` (%d assets)",
				c.st.rootDir, c.st.uctx.User, c.st.uctx.WorkspaceDir,
				c.st.sess.Meta.ID, c.st.sess.Dir, c.st.sess.AssetCount(),
			),
		}

	case "/sessions":
		sums, err := c.st.store.List(c.st.uctx.User)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		if len(sums) == 0 {
			return tui.CommandResult{Output: "No saved sessions."}
		}
		var sb strings.Builder
		sb.WriteString("| Session ID | Agent | Model | Msgs | Assets | Title |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, s := range sums {
			id := s.Meta.ID
			if id == c.st.sess.Meta.ID {
				id += " *"
			}
			fmt.Fprintf(&sb, "| `%s` | %s | %s | %d | %d | %s |\n",
				id, s.Meta.Agent, s.Meta.Model, s.MessageCount, s.AssetCount, s.Meta.Title)
		}
		return tui.CommandResult{Output: sb.String()}

	case "/resume":
		if rest == "" {
			return tui.CommandResult{Output: "Usage: `/resume <session-id|last>`", IsError: true}
		}
		loaded, err := c.st.resumeSession(rest)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		blocks := []tui.Block{
			{
				Kind:  tui.BlockSystem,
				Title: "Session Resumed",
				Body: fmt.Sprintf("Resumed **`%s`** (%d msgs, %d assets · agent=`%s`, model=`%s`).",
					loaded.Meta.ID, len(loaded.Messages), loaded.AssetCount(), c.st.ag.Name, c.st.model.Name),
				Done: true,
			},
		}
		blocks = append(blocks, sessionMessagesToBlocks(loaded)...)
		return tui.CommandResult{ReplaceBlocks: blocks}

	case "/new", "/clear":
		sess, err := c.st.startNewSession()
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		return tui.CommandResult{
			ClearHistory: true,
			Output:       fmt.Sprintf("Started fresh session **`%s`**.", sess.Meta.ID),
		}

	case "/usage":
		u := c.st.usage
		return tui.CommandResult{
			Output: fmt.Sprintf("Session `%s` usage: **in**=%d · **out**=%d · **thinking**=%d · **cache_read**=%d · **cache_write**=%d",
				c.st.sess.Meta.ID, u.InputTokens, u.OutputTokens, u.ThinkingTokens, u.CacheReadTokens, u.CacheWriteTokens),
		}

	case "/prompt":
		prompt := agent.ComposeSystemPrompt(c.st.reg, c.st.ag, c.st.model, c.st.uctx.WorkDir, c.st.uctx.User)
		return tui.CommandResult{Output: "```markdown\n" + prompt + "\n```"}

	default:
		return tui.CommandResult{Output: fmt.Sprintf("Unknown command %q (type `/help`)", cmd), IsError: true}
	}
}

func (c *chatTUIController) RunTurn(ctx context.Context, text string, obs agent.Observer, approver tools.Approver) error {
	c.st.mu.Lock()
	parts := make([]llm.ContentPart, 0, 1+len(c.st.pendingImages))
	if text != "" {
		parts = append(parts, llm.TextPart(text))
	}
	parts = append(parts, c.st.pendingImages...)
	req := agent.TurnRequest{
		Session:          c.st.sess,
		UserContext:      c.st.uctx,
		Agent:            c.st.ag,
		Model:            c.st.model,
		ThinkingOverride: c.st.thinkingOverride,
		UserParts:        parts,
	}
	runner := &agent.Runner{
		Registry:     c.st.reg,
		Store:        c.st.store,
		Tools:        tools.DefaultRegistry(),
		HTTPClient:   c.st.app.HTTPClient,
		Approver:     approver,
		ApprovalMode: c.st.approvalMode,
		Observer:     obs,
		Isolation:    c.st.isolation,
		MCPManager:   c.st.mcpMgr,
	}
	c.st.mu.Unlock()

	_, err := runner.RunTurn(ctx, req)

	c.st.mu.Lock()
	c.st.usage = c.st.sess.Usage
	if err == nil {
		c.st.pendingImages = nil
	}
	c.st.mu.Unlock()
	return err
}
