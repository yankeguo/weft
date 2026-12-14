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
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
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
	thinkingOverride      *config.ThinkingConfig
	approvalMode          tools.ApprovalMode
	approver              tools.Approver
	userApprovalRequester tools.UserApprovalRequester
	renderer              *ui.TerminalRenderer
	pendingImages    []llm.ContentPart
	usage            llm.Usage
}

func (a *App) cmdChat(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindRun(fs)
	var noTUI bool
	fs.BoolVar(&noTUI, "no-tui", false, "Force plain line-mode REPL instead of full-screen TUI")
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft [chat] [flags]\n\nStart an interactive full-screen terminal session (falls back to line mode if stdin/stdout is not a TTY or --no-tui is set).")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q for `weft chat` (did you mean `weft run %q`?)", fs.Arg(0), strings.Join(fs.Args(), " "))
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

	interactive := a.isInteractiveTTY()
	defaultApproval := tools.ApprovalAsk
	if !a.isStdinTTY() {
		defaultApproval = tools.ApprovalReadOnly
	}
	approvalMode, err := base.effectiveApproval(defaultApproval)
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

	var approver tools.Approver = tools.StaticApprover{Allow: false}
	var interactivePrompt tools.Approver
	if a.isStdinTTY() {
		termApprover := ui.NewTerminalApprover(a.Stdin, a.Stdout)
		interactivePrompt = termApprover
		if approvalMode == tools.ApprovalAsk {
			approver = termApprover
		}
	}

	st := &replState{
		app:                   a,
		rootDir:               reg.RootDir,
		reg:                   reg,
		store:                 store,
		uctx:                  uctx,
		isolation:             iso,
		mcpMgr:                mcpMgr,
		sess:                  sess,
		ag:                    ag,
		model:                 model,
		thinkingOverride:      thinkingOverride,
		approvalMode:          approvalMode,
		approver:              approver,
		userApprovalRequester: &cliUserApprovalRequester{currentUser: uctx.User, prompt: interactivePrompt},
		renderer:              ui.NewTerminalRenderer(a.Stdout, a.Stdout, true),
		usage:                 sess.Usage,
	}

	if !noTUI && interactive {
		return tui.Run(ctx, &chatTUIController{st: st})
	}

	st.printBanner()
	return st.runScannerLoop(ctx)
}

func (st *replState) effectiveThinking() config.ThinkingConfig {
	override := st.thinkingOverride
	if (override == nil || !override.Explicit) && st.ag != nil && st.ag.Thinking != nil {
		override = st.ag.Thinking
	}
	return st.model.EffectiveThinking(override)
}

func (st *replState) thinkingLabel() string {
	return st.effectiveThinking().Label()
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
	if userEnv, err := session.LoadUserEnv(st.uctx.UserDir); err == nil {
		if sum := summarizeUserEnv(st.reg, st.ag, userEnv); len(sum.missingRequired) > 0 {
			fmt.Fprintf(st.app.Stdout, "  user_env:  %d required var(s) unset (%s; run /env or /set <KEY> <VALUE>)\n",
				len(sum.missingRequired), strings.Join(sum.missingRequired, ", "))
		}
	}
	fmt.Fprintf(st.app.Stdout, "  session:   %s (%d msgs, %d assets)\n",
		st.sess.Meta.ID, len(st.sess.Messages), st.sess.AssetCount())
	fmt.Fprintln(st.app.Stdout, "Type /help for commands, Ctrl+C to interrupt a turn, Ctrl+D or /exit to quit.")
	fmt.Fprintln(st.app.Stdout)
}

func (st *replState) runScannerLoop(ctx context.Context) error {
	loopCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	// When interactive stdin is a TTY (e.g. --no-tui), use unbuffered line reading
	// so TerminalApprover never contends with bufio.Scanner read-ahead.
	if st.app.isStdinTTY() {
		for {
			if loopCtx.Err() != nil {
				return nil
			}
			fmt.Fprint(st.app.Stdout, "❯ ")
			line, err := ui.ReadLineUnbufferedContext(loopCtx, st.app.Stdin)
			if err != nil {
				if loopCtx.Err() != nil {
					fmt.Fprintln(st.app.Stdout)
				}
				return nil
			}
			quit, herr := st.handleLine(ctx, line)
			if herr != nil {
				fmt.Fprintf(st.app.Stderr, "error: %v\n", herr)
			}
			if quit {
				return nil
			}
		}
	}

	scanner := bufio.NewScanner(st.app.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if loopCtx.Err() != nil {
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

func splitSlashCommand(line string) (cmd, rest string) {
	trimmed := strings.TrimSpace(line)
	idx := strings.IndexAny(trimmed, " \t\r\n")
	if idx < 0 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(trimmed[:idx]), strings.TrimSpace(trimmed[idx+1:])
}

func (st *replState) handleSlashCommand(ctx context.Context, line string) (bool, error) {
	cmd, rest := splitSlashCommand(line)

	switch cmd {
	case "/exit", "/quit", "/q":
		return true, nil
	case "/help", "/h":
		fmt.Fprint(st.app.Stdout, `Commands:
  /agent [name]              Show active agent (with bound model) or switch agent
  /thinking [effort]         Override thinking effort (none|minimal|low|medium|high|xhigh|max)
  /tools                     List active built-in tools and connected MCP tools
  /skills                    List available skills for the active agent
  /skill <name> [prompt]     Load a skill and optionally send a prompt immediately
  /mcp                       List configured MCP servers and live connection status
  /env                       List declared and configured per-user environment variables
  /set <KEY> [VALUE]         Save a per-user environment variable (for skills & MCP)
  /unset <KEY>               Remove a saved per-user environment variable
  /image <path> [prompt]     Attach a local image (or '/image clear' to unstage pending images)
  /reload                    Hot-reload ./models, ./agents, ./skills, ./mcp_servers, ./channels, ./.env
  /user                      Show active user, workspace, session directory, and asset count
  /whoami                    Show current user ID (alias: /id)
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
			eff := st.effectiveThinking()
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

	case "/tools":
		if !st.model.Tools {
			fmt.Fprintf(st.app.Stdout, "Tool calling is disabled on active model %q (tools: false).\n", st.model.Name)
			return false, nil
		}
		skills := agent.PermittedSkills(st.reg, st.ag)
		subs := agent.PermittedSubagents(st.reg, st.ag)
		defs := tools.DefaultRegistry().DefinitionsFor(st.ag, len(skills) > 0, len(subs) > 0)
		fmt.Fprintf(st.app.Stdout, "Built-in tools (%d) [approval=%s]:\n", len(defs), st.approvalMode)
		for _, d := range defs {
			fmt.Fprintf(st.app.Stdout, "  - %-16s %s\n", d.Name, d.Description)
		}
		if snap := st.mcpMgr.Snapshot(st.uctx.User, st.sess.Meta.ID); len(snap) > 0 {
			fmt.Fprintln(st.app.Stdout, "\nConnected MCP servers:")
			for _, name := range st.reg.MCPServerNames() {
				if info, ok := snap[name]; ok {
					state := "connected"
					if !info.Connected {
						state = "disconnected"
					}
					fmt.Fprintf(st.app.Stdout, "  - %-16s %s (%d tool(s))\n", name, state, info.ToolCount)
				}
			}
		}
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
		userEnv, _ := session.LoadUserEnv(st.uctx.UserDir)
		snap := st.mcpMgr.Snapshot(st.uctx.User, st.sess.Meta.ID)
		for _, n := range names {
			srv := st.reg.MCPServers[n]
			status := st.mcpServerStatusLabel(srv, snap, userEnv)
			fmt.Fprintf(st.app.Stdout, "  - %-18s %-15s scope=%-7s (%s)  %s\n", srv.Name, srv.Transport, srv.EffectiveScope(), status, srv.TargetSummary())
		}
		return false, nil

	case "/image":
		if rest == "" {
			return false, errors.New("usage: /image <path> [optional prompt] | /image clear")
		}
		if strings.EqualFold(rest, "clear") {
			n := len(st.pendingImages)
			st.pendingImages = nil
			fmt.Fprintf(st.app.Stdout, "Cleared %d pending image(s).\n", n)
			return false, nil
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
		fmt.Fprintf(st.app.Stdout, "Reloaded configs from %s: %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %d channel(s).\n",
			st.rootDir, len(st.reg.Models), len(st.reg.Agents), len(st.reg.Skills), len(st.reg.MCPServers), len(st.reg.Channels))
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

	case "/whoami", "/id":
		fmt.Fprintf(st.app.Stdout, "User ID: %s\n", st.uctx.User)
		if ch := strings.TrimSpace(st.uctx.Meta.Channel); ch != "" {
			fmt.Fprintf(st.app.Stdout, "Channel: %s\n", ch)
		}
		if ext := strings.TrimSpace(st.uctx.Meta.ExternalID); ext != "" {
			fmt.Fprintf(st.app.Stdout, "External ID: %s\n", ext)
		}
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
		userEnv, _ := session.LoadUserEnv(st.uctx.UserDir)
		fmt.Fprintln(st.app.Stdout, agent.ComposeSystemPromptWithOptions(st.reg, st.ag, st.model, st.uctx.WorkDir, st.uctx.User, agent.PromptOptions{
			ServerInstructions: st.liveMCPInstructions(),
			UnavailableMCP:     st.unavailableMCPMap(userEnv),
		}))
		return false, nil

	case "/env":
		userEnv, err := session.LoadUserEnv(st.uctx.UserDir)
		if err != nil {
			return false, err
		}
		st.app.renderUserEnvTable(st.reg, st.ag, userEnv, st.uctx.User, false)
		return false, nil

	case "/set":
		var (
			key, val string
			err      error
		)
		if rest != "" && !strings.ContainsAny(rest, " \t\r\n=") && st.app.isStdinTTY() {
			if verr := dotenv.ValidateUserEnvKey(rest); verr != nil {
				return false, verr
			}
			key = rest
			val, err = st.app.readSecretInteractive(fmt.Sprintf("Enter value for %s (input hidden): ", key))
			if err != nil {
				return false, err
			}
		} else {
			key, val, err = session.ParseSetArgs(rest)
			if err != nil {
				return false, err
			}
		}
		if err := session.SetUserEnv(st.uctx.UserDir, key, val); err != nil {
			return false, err
		}
		if st.mcpMgr != nil {
			_ = st.mcpMgr.CloseUser(st.uctx.User)
		}
		fmt.Fprintf(st.app.Stdout, "Saved user environment variable %s (%s)\n", key, session.MaskEnvValue(val))
		return false, nil

	case "/unset":
		key := strings.TrimSpace(rest)
		if key == "" {
			return false, errors.New("usage: /unset <KEY>")
		}
		existed, err := session.UnsetUserEnv(st.uctx.UserDir, key)
		if err != nil {
			return false, err
		}
		if st.mcpMgr != nil {
			_ = st.mcpMgr.CloseUser(st.uctx.User)
		}
		if !existed {
			fmt.Fprintf(st.app.Stdout, "User environment variable %s is not set.\n", key)
		} else {
			fmt.Fprintf(st.app.Stdout, "Removed user environment variable %s.\n", key)
		}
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
	beforeMsgs := len(st.sess.Messages)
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
		Registry:              st.reg,
		Store:                 st.store,
		Tools:                 tools.DefaultRegistry(),
		HTTPClient:            st.app.HTTPClient,
		Approver:              st.approver,
		UserApprovalRequester: st.userApprovalRequester,
		ApprovalMode:          st.approvalMode,
		Observer:              st.renderer,
		Isolation:             st.isolation,
		MCPManager:            st.mcpMgr,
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
	if len(st.sess.Messages) > beforeMsgs {
		st.pendingImages = nil
	}
	if err != nil {
		st.renderer.Reset()
		if errors.Is(err, context.Canceled) {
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

// cliUserApprovalRequester supports local one-shot approval prompts in CLI/TUI when
// the active local user is explicitly listed in the agent's approval_users; otherwise it
// fails closed so remote approvers are never bypassed locally.
type cliUserApprovalRequester struct {
	currentUser string
	prompt      tools.Approver
}

func (r *cliUserApprovalRequester) RequestUserApproval(ctx context.Context, req tools.UserApprovalRequest) (tools.UserApprovalResult, error) {
	if !slices.Contains(req.ApprovalUsers, r.currentUser) {
		return tools.UserApprovalResult{}, fmt.Errorf("local CLI user %q is not in agent approval_users (%s); run via `weft serve` to send approval cards to remote approvers", r.currentUser, strings.Join(req.ApprovalUsers, ", "))
	}
	if r.prompt == nil {
		return tools.UserApprovalResult{}, errors.New("interactive terminal is required for local approval_users confirmation")
	}
	var detail strings.Builder
	if strings.TrimSpace(req.Reason) != "" {
		detail.WriteString("Reason: " + strings.TrimSpace(req.Reason))
	}
	if strings.TrimSpace(req.Details) != "" {
		if detail.Len() > 0 {
			detail.WriteString("\n\n")
		}
		detail.WriteString(strings.TrimSpace(req.Details))
	}
	ok, err := r.prompt.Approve(ctx, tools.ApprovalRequest{
		ToolName: "request_approval",
		Summary:  req.Title,
		Detail:   detail.String(),
		OneShot:  true,
	})
	if err != nil {
		return tools.UserApprovalResult{}, err
	}
	return tools.UserApprovalResult{
		Approved:   ok,
		ApproverID: r.currentUser,
	}, nil
}

// chatTUIController adapts replState to the shared full-screen Bubble Tea TUI.
type chatTUIController struct {
	st *replState
}

func (st *replState) mcpServerStatusLabel(srv *config.MCPServerConfig, snap map[string]mcp.ServerStatus, userEnv map[string]string) string {
	if !srv.Enabled {
		return "disabled"
	}
	if !st.ag.AllowsMCPServer(srv.Name) {
		return "unbound"
	}
	if !st.model.Tools {
		return "tools off"
	}
	if info, ok := snap[srv.Name]; ok {
		if info.Connected {
			return fmt.Sprintf("connected (%d tools)", info.ToolCount)
		}
		return "disconnected"
	}
	if _, missing := srv.ResolveForUser(userEnv, st.reg.EnvLookup()); len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for _, sp := range missing {
			names = append(names, sp.Name)
		}
		return fmt.Sprintf("missing user_env: %s", strings.Join(names, ", "))
	}
	return "idle"
}

func (st *replState) unavailableMCPMap(userEnv map[string]string) map[string][]config.UserEnvSpec {
	srvs := agent.PermittedMCPServers(st.reg, st.ag)
	if len(srvs) == 0 {
		return nil
	}
	sysLookup := st.reg.EnvLookup()
	var out map[string][]config.UserEnvSpec
	for _, srv := range srvs {
		if _, missing := srv.ResolveForUser(userEnv, sysLookup); len(missing) > 0 {
			if out == nil {
				out = make(map[string][]config.UserEnvSpec)
			}
			out[srv.Name] = missing
		}
	}
	return out
}

func (st *replState) liveMCPInstructions() map[string]string {
	snap := st.mcpMgr.Snapshot(st.uctx.User, st.sess.Meta.ID)
	if len(snap) == 0 {
		return nil
	}
	out := make(map[string]string, len(snap))
	for name, info := range snap {
		if info.Instructions != "" {
			out[name] = info.Instructions
		}
	}
	return out
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func escapeMDCodeCell(s string) string {
	s = escapeMDCell(s)
	s = strings.ReplaceAll(s, "`", "'")
	return "`" + s + "`"
}

func wrapMarkdownFence(body, lang string) string {
	fenceLen := 3
	for strings.Contains(body, strings.Repeat("`", fenceLen)) {
		fenceLen++
	}
	fence := strings.Repeat("`", fenceLen)
	return fence + lang + "\n" + body + "\n" + fence
}

func formatInlineCode(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	maxRun := 0
	curRun := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if len(s) > 0 && (s[0] == '`' || s[len(s)-1] == '`' || (maxRun > 0 && (s[0] == ' ' || s[len(s)-1] == ' '))) {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

var chatSlashCommands = []tui.SlashCommand{
	{Name: "/agent", ArgsHint: "[name]", Description: "Show active agent & bound model, or switch agent"},
	{Name: "/thinking", ArgsHint: "[effort]", Description: "Override thinking effort (none|minimal|low|medium|high|xhigh|max)"},
	{Name: "/tools", Description: "List active built-in tools and connected MCP tools"},
	{Name: "/skills", Description: "List available skills for the active agent"},
	{Name: "/skill", ArgsHint: "<name> [prompt]", Description: "Load a skill and optionally run a prompt"},
	{Name: "/mcp", Description: "List configured MCP servers and live connection status"},
	{Name: "/env", Description: "List declared and configured per-user environment variables"},
	{Name: "/set", ArgsHint: "<KEY> <VALUE>", Description: "Save a per-user environment variable (for skills & MCP)"},
	{Name: "/unset", ArgsHint: "<KEY>", Description: "Remove a saved per-user environment variable"},
	{Name: "/image", ArgsHint: "<path|clear> [prompt]", Description: "Attach a local image or clear staged images"},
	{Name: "/reload", Description: "Hot-reload models/, agents/, skills/, mcp_servers/, channels/, .env from root"},
	{Name: "/user", Description: "Show active user, workspace, session path, and asset count"},
	{Name: "/whoami", Description: "Show current user ID (alias: /id)"},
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
	case "/set":
		seen := make(map[string]bool)
		for _, d := range agent.CollectDeclaredUserEnv(c.st.reg, c.st.ag) {
			if !seen[d.Spec.Name] {
				candidates = append(candidates, d.Spec.Name)
				seen[d.Spec.Name] = true
			}
		}
		if vars, err := session.LoadUserEnv(c.st.uctx.UserDir); err == nil {
			var extra []string
			for k := range vars {
				if !seen[k] {
					extra = append(extra, k)
				}
			}
			slices.Sort(extra)
			candidates = append(candidates, extra...)
		}
	case "/unset":
		if vars, err := session.LoadUserEnv(c.st.uctx.UserDir); err == nil {
			for k := range vars {
				candidates = append(candidates, k)
			}
			slices.Sort(candidates)
		}
	case "/thinking":
		candidates = thinkingEfforts
	case "/image":
		if len(c.st.pendingImages) > 0 {
			candidates = []string{"clear"}
		}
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
	if userEnv, err := session.LoadUserEnv(c.st.uctx.UserDir); err == nil {
		if sum := summarizeUserEnv(c.st.reg, c.st.ag, userEnv); len(sum.missingRequired) > 0 {
			vars := make([]string, 0, len(sum.missingRequired))
			for _, name := range sum.missingRequired {
				vars = append(vars, "`"+name+"`")
			}
			readyBody += fmt.Sprintf("\n- **User Env**: %d required var(s) unset (%s — run `/env`)", len(sum.missingRequired), strings.Join(vars, ", "))
		}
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
						displayName := p.ToolName
						if strings.HasPrefix(displayName, "mcp__") {
							rest := strings.TrimPrefix(displayName, "mcp__")
							if srv, tool, ok := strings.Cut(rest, "__"); ok {
								displayName = "mcp:" + srv + "/" + tool
							}
						}
						argsStr := strings.TrimSpace(string(p.ToolArguments))
						if argsStr == "" || argsStr == "{}" {
							summary = displayName
						} else {
							summary = displayName + " " + truncateRunes(argsStr, 90)
						}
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

	cmd, rest := splitSlashCommand(line)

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
		sb.WriteString("\n**Shortcuts**: `Enter` send · `Shift+Enter` / `Alt+Enter` / `Ctrl+J` newline · `Ctrl+T` toggle thinking · `Ctrl+L` jump to bottom · `PgUp/PgDn` or mouse wheel scroll · `Esc`/`Ctrl+C` interrupt · `Ctrl+D` quit")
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
			eff := c.st.effectiveThinking()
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

	case "/tools":
		if !c.st.model.Tools {
			return tui.CommandResult{Output: fmt.Sprintf("Tool calling is disabled on active model `%s` (`tools: false`).", c.st.model.Name)}
		}
		skills := agent.PermittedSkills(c.st.reg, c.st.ag)
		subs := agent.PermittedSubagents(c.st.reg, c.st.ag)
		defs := tools.DefaultRegistry().DefinitionsFor(c.st.ag, len(skills) > 0, len(subs) > 0)
		var sb strings.Builder
		fmt.Fprintf(&sb, "**Approval policy**: `%s`\n\n| Tool | Description |\n| --- | --- |\n", c.st.approvalMode)
		for _, d := range defs {
			fmt.Fprintf(&sb, "| `%s` | %s |\n", d.Name, escapeMDCell(d.Description))
		}
		if snap := c.st.mcpMgr.Snapshot(c.st.uctx.User, c.st.sess.Meta.ID); len(snap) > 0 {
			sb.WriteString("\n**Connected MCP Servers**:\n")
			for _, name := range c.st.reg.MCPServerNames() {
				if info, ok := snap[name]; ok {
					state := "connected"
					if !info.Connected {
						state = "disconnected"
					}
					fmt.Fprintf(&sb, "- `%s`: %s (**%d** tool(s))\n", name, state, info.ToolCount)
				}
			}
		}
		return tui.CommandResult{Output: sb.String()}

	case "/skills":
		skills := agent.PermittedSkills(c.st.reg, c.st.ag)
		if len(skills) == 0 {
			return tui.CommandResult{Output: "No skills available for this agent."}
		}
		var sb strings.Builder
		sb.WriteString("| Skill | Files | Description |\n| --- | --- | --- |\n")
		for _, sk := range skills {
			fmt.Fprintf(&sb, "| `%s` | %d | %s |\n", sk.Name, len(sk.Files), escapeMDCell(sk.Description))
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
		userEnv, _ := session.LoadUserEnv(c.st.uctx.UserDir)
		snap := c.st.mcpMgr.Snapshot(c.st.uctx.User, c.st.sess.Meta.ID)
		var sb strings.Builder
		sb.WriteString("| Server | Transport | Scope | Status | Approval | Target |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, n := range names {
			srv := c.st.reg.MCPServers[n]
			status := c.st.mcpServerStatusLabel(srv, snap, userEnv)
			fmt.Fprintf(&sb, "| %s | `%s` | `%s` | %s | `%s` | %s |\n",
				escapeMDCodeCell(srv.Name), srv.Transport, srv.EffectiveScope(), escapeMDCell(status), srv.EffectiveApproval(), escapeMDCodeCell(srv.TargetSummary()))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/image":
		if rest == "" {
			return tui.CommandResult{Output: "Usage: `/image <path> [optional prompt]` or `/image clear`", IsError: true}
		}
		if strings.EqualFold(rest, "clear") {
			n := len(c.st.pendingImages)
			c.st.pendingImages = nil
			return tui.CommandResult{
				Output:    fmt.Sprintf("Cleared %d staged image(s).", n),
				IsSuccess: true,
			}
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
		summary := fmt.Sprintf("Reloaded configs from `%s`: **%d** model(s), **%d** agent(s), **%d** skill(s), **%d** mcp server(s), **%d** channel(s).",
			c.st.rootDir, len(newReg.Models), len(newReg.Agents), len(newReg.Skills), len(newReg.MCPServers), len(newReg.Channels))
		if diags := newReg.Validate(); len(diags) > 0 {
			notes = append(notes, fmt.Sprintf("- **Config check**: %d issue(s) found (run `weft check` for details)", len(diags)))
		}
		if len(notes) > 0 {
			return tui.CommandResult{Output: summary + "\n\n" + strings.Join(notes, "\n")}
		}
		return tui.CommandResult{
			Output:    fmt.Sprintf("Reloaded configs: %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %d channel(s).", len(newReg.Models), len(newReg.Agents), len(newReg.Skills), len(newReg.MCPServers), len(newReg.Channels)),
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

	case "/whoami", "/id":
		lines := []string{fmt.Sprintf("- **User ID**: `%s`", c.st.uctx.User)}
		if ch := strings.TrimSpace(c.st.uctx.Meta.Channel); ch != "" {
			lines = append(lines, fmt.Sprintf("- **Channel**: %s", formatInlineCode(ch)))
		}
		if ext := strings.TrimSpace(c.st.uctx.Meta.ExternalID); ext != "" {
			lines = append(lines, fmt.Sprintf("- **External ID**: %s", formatInlineCode(ext)))
		}
		return tui.CommandResult{Output: strings.Join(lines, "\n")}

	case "/sessions":
		sums, err := c.st.store.List(c.st.uctx.User)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		if len(sums) == 0 {
			return tui.CommandResult{Output: "No saved sessions."}
		}
		var sb strings.Builder
		sb.WriteString("| Session ID | Agent | Model | Msgs | Updated | Title |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, s := range sums {
			id := s.Meta.ID
			if id == c.st.sess.Meta.ID {
				id += " *"
			}
			ts := s.Meta.UpdatedAt
			if ts.IsZero() {
				ts = s.Meta.CreatedAt
			}
			fmt.Fprintf(&sb, "| `%s` | %s | %s | %d | %s | %s |\n",
				id, escapeMDCell(s.Meta.Agent), escapeMDCell(s.Meta.Model), s.MessageCount, formatRelativeTime(ts), escapeMDCell(s.Meta.Title))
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
		userEnv, _ := session.LoadUserEnv(c.st.uctx.UserDir)
		prompt := agent.ComposeSystemPromptWithOptions(c.st.reg, c.st.ag, c.st.model, c.st.uctx.WorkDir, c.st.uctx.User, agent.PromptOptions{
			ServerInstructions: c.st.liveMCPInstructions(),
			UnavailableMCP:     c.st.unavailableMCPMap(userEnv),
		})
		return tui.CommandResult{Output: wrapMarkdownFence(prompt, "markdown")}

	case "/env":
		userEnv, err := session.LoadUserEnv(c.st.uctx.UserDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		return tui.CommandResult{Output: agent.FormatUserEnvReport(c.st.reg, c.st.ag, userEnv, c.st.uctx.User)}

	case "/set":
		key, val, err := session.ParseSetArgs(rest)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		if err := session.SetUserEnv(c.st.uctx.UserDir, key, val); err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		if c.st.mcpMgr != nil {
			_ = c.st.mcpMgr.CloseUser(c.st.uctx.User)
		}
		return tui.CommandResult{
			Output:    fmt.Sprintf("Saved user environment variable `%s` (`%s`).", key, session.MaskEnvValue(val)),
			IsSuccess: true,
		}

	case "/unset":
		key := strings.TrimSpace(rest)
		if key == "" {
			return tui.CommandResult{Output: "Usage: `/unset <KEY>`", IsError: true}
		}
		existed, err := session.UnsetUserEnv(c.st.uctx.UserDir, key)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		if c.st.mcpMgr != nil {
			_ = c.st.mcpMgr.CloseUser(c.st.uctx.User)
		}
		if !existed {
			return tui.CommandResult{Output: fmt.Sprintf("User environment variable `%s` is not set.", key)}
		}
		return tui.CommandResult{
			Output:    fmt.Sprintf("Removed user environment variable `%s`.", key),
			IsSuccess: true,
		}

	default:
		return tui.CommandResult{Output: fmt.Sprintf("Unknown command %q (type `/help`)", cmd), IsError: true}
	}
}

func (c *chatTUIController) RunTurn(ctx context.Context, text string, obs agent.Observer, approver tools.Approver) error {
	c.st.mu.Lock()
	beforeMsgs := len(c.st.sess.Messages)
	consumedImages := append([]llm.ContentPart(nil), c.st.pendingImages...)
	c.st.pendingImages = nil
	parts := make([]llm.ContentPart, 0, 1+len(consumedImages))
	if text != "" {
		parts = append(parts, llm.TextPart(text))
	}
	parts = append(parts, consumedImages...)
	req := agent.TurnRequest{
		Session:          c.st.sess,
		UserContext:      c.st.uctx,
		Agent:            c.st.ag,
		Model:            c.st.model,
		ThinkingOverride: c.st.thinkingOverride,
		UserParts:        parts,
	}
	runner := &agent.Runner{
		Registry:              c.st.reg,
		Store:                 c.st.store,
		Tools:                 tools.DefaultRegistry(),
		HTTPClient:            c.st.app.HTTPClient,
		Approver:              approver,
		UserApprovalRequester: &cliUserApprovalRequester{currentUser: c.st.uctx.User, prompt: approver},
		ApprovalMode:          c.st.approvalMode,
		Observer:              obs,
		Isolation:             c.st.isolation,
		MCPManager:            c.st.mcpMgr,
	}
	c.st.mu.Unlock()

	_, err := runner.RunTurn(ctx, req)

	c.st.mu.Lock()
	c.st.usage = c.st.sess.Usage
	if err != nil && len(consumedImages) > 0 && len(c.st.sess.Messages) == beforeMsgs {
		c.st.pendingImages = append(consumedImages, c.st.pendingImages...)
	}
	c.st.mu.Unlock()
	return err
}
