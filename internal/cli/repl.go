package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/ergochat/readline"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/ui"
)

type replState struct {
	app              *App
	rootDir          string // Captured startup weft root (survives os.Chdir into workspace)
	reg              *config.Registry
	store            *session.Store
	uctx             *session.UserContext
	sess             *session.Session
	ag               *config.AgentConfig
	model            *config.ModelConfig
	thinkingOverride *config.ThinkingConfig
	approvalMode     tools.ApprovalMode
	approver         tools.Approver
	renderer         *ui.TerminalRenderer
	pendingImages    []llm.ContentPart
}

func (a *App) cmdChat(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindRun(fs)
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
	if err := a.enterUserWorkspace(uctx); err != nil {
		return err
	}

	ag, err := reg.ResolveAgent(base.Agent)
	if err != nil {
		return err
	}
	model, err := reg.ResolveModel(base.Model, ag)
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

	// If resuming a session without explicit --agent/--model flags, restore session's recorded agent/model.
	if base.Session != "" {
		if base.Agent == "" && sess.Meta.Agent != "" {
			if restored, err := reg.ResolveAgent(sess.Meta.Agent); err == nil {
				ag = restored
			}
		}
		if base.Model == "" && sess.Meta.Model != "" {
			if restored, err := reg.ResolveModel(sess.Meta.Model, ag); err == nil {
				model = restored
			}
		}
	}

	st := &replState{
		app:              a,
		rootDir:          reg.RootDir,
		reg:              reg,
		store:            store,
		uctx:             uctx,
		sess:             sess,
		ag:               ag,
		model:            model,
		thinkingOverride: thinkingOverride,
		approvalMode:     approvalMode,
		approver:         ui.NewTerminalApprover(a.Stdin, a.Stdout),
		renderer:         ui.NewTerminalRenderer(a.Stdout, a.Stdout, true),
	}

	st.printBanner()

	if a.isStdinTTY() {
		return st.runReadlineLoop(ctx)
	}
	return st.runScannerLoop(ctx)
}

func (st *replState) promptString() string {
	label := st.model.Name
	if st.ag != nil && st.ag.Name != st.reg.DefaultAgentName() && st.ag.Name != "default" {
		label = st.ag.Name + ":" + label
	}
	if len(st.pendingImages) > 0 {
		label += fmt.Sprintf(" +%dimg", len(st.pendingImages))
	}
	return fmt.Sprintf("weft[%s]> ", label)
}

func (st *replState) printBanner() {
	effThink := st.model.EffectiveThinking(st.thinkingOverride)
	thinkDesc := "off"
	if effThink.Enabled {
		if effThink.BudgetTokens > 0 {
			thinkDesc = fmt.Sprintf("budget:%d", effThink.BudgetTokens)
		} else if effThink.Effort != "" {
			thinkDesc = effThink.Effort
		} else {
			thinkDesc = "on"
		}
	}
	fmt.Fprintf(st.app.Stdout, "weft %s interactive session\n", st.app.version())
	fmt.Fprintf(st.app.Stdout, "  root:      %s\n", st.rootDir)
	fmt.Fprintf(st.app.Stdout, "  user:      %s\n", st.uctx.User)
	fmt.Fprintf(st.app.Stdout, "  workspace: %s\n", st.uctx.WorkspaceDir)
	fmt.Fprintf(st.app.Stdout, "  agent:     %s\n", st.ag.Name)
	fmt.Fprintf(st.app.Stdout, "  model:     %s (%s / %s, vision=%v, thinking=%s)\n",
		st.model.Name, st.model.Provider, st.model.EffectiveModelID(), st.model.Vision, thinkDesc)
	fmt.Fprintf(st.app.Stdout, "  session:   %s (%d msgs, %d assets)\n",
		st.sess.Meta.ID, len(st.sess.Messages), st.sess.AssetCount())
	fmt.Fprintln(st.app.Stdout, "Type /help for commands, Ctrl+C to interrupt a turn, Ctrl+D or /exit to quit.")
	fmt.Fprintln(st.app.Stdout)
}

func (st *replState) runReadlineLoop(ctx context.Context) error {
	_ = os.MkdirAll(st.uctx.UserDir, 0o755)
	histFile := filepath.Join(st.uctx.UserDir, ".history")

	rl, err := readline.NewFromConfig(&readline.Config{
		Prompt:            st.promptString(),
		HistoryFile:       histFile,
		HistorySearchFold: true,
		AutoComplete:      &replCompleter{st: st},
		InterruptPrompt:   "^C",
		EOFPrompt:         "exit",
		Stdin:             st.app.Stdin,
		Stdout:            st.app.Stdout,
		Stderr:            st.app.Stderr,
	})
	if err != nil {
		return st.runScannerLoop(ctx)
	}
	defer rl.Close()

	for {
		if ctx.Err() != nil {
			return nil
		}
		rl.SetPrompt(st.promptString())
		line, err := rl.ReadLine()
		if err != nil {
			if errors.Is(err, readline.ErrInterrupt) {
				if strings.TrimSpace(line) == "" {
					fmt.Fprintln(st.app.Stdout, "(use /exit or Ctrl+D to quit)")
				}
				continue
			}
			if errors.Is(err, io.EOF) {
				fmt.Fprintln(st.app.Stdout)
				return nil
			}
			return err
		}
		quit, err := st.handleLine(ctx, line)
		if err != nil {
			fmt.Fprintf(st.app.Stderr, "error: %v\n", err)
		}
		if quit {
			return nil
		}
	}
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
  /model [name]              Show or switch active model
  /agent [name]              Show or switch active agent
  /thinking [effort]         Override thinking effort (none|minimal|low|medium|high|xhigh|max)
  /skills                    List available skills for the active agent
  /skill <name> [prompt]     Load a skill and optionally send a prompt immediately
  /image <path> [prompt]     Attach a local image (immediately if prompt given, else queued for next message)
  /reload                    Hot-reload ./models, ./agents, ./skills, ./AGENTS.md, ./.env from root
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

	case "/model":
		if rest == "" {
			st.app.printModelDetail(st.model)
			return false, nil
		}
		m, ok := st.reg.Models[rest]
		if !ok {
			return false, fmt.Errorf("model %q not found (available: %s)", rest, strings.Join(st.reg.ModelNames(), ", "))
		}
		st.model = m
		_ = st.store.AppendModelSwitch(st.sess, m.Name)
		fmt.Fprintf(st.app.Stdout, "Switched model to %s (%s / %s, vision=%v)\n", m.Name, m.Provider, m.EffectiveModelID(), m.Vision)
		return false, nil

	case "/agent":
		if rest == "" {
			fmt.Fprintf(st.app.Stdout, "Active agent: %s — %s\nAvailable: %s\n", st.ag.Name, st.ag.Description, strings.Join(st.reg.AgentNames(), ", "))
			return false, nil
		}
		ag, err := st.reg.ResolveAgent(rest)
		if err != nil {
			return false, err
		}
		st.ag = ag
		_ = st.store.AppendAgentSwitch(st.sess, ag.Name)
		if ag.Model != "" {
			if m, ok := st.reg.Models[ag.Model]; ok {
				st.model = m
				_ = st.store.AppendModelSwitch(st.sess, m.Name)
			}
		}
		fmt.Fprintf(st.app.Stdout, "Switched agent to %s (model=%s)\n", st.ag.Name, st.model.Name)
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
		skillPrompt := fmt.Sprintf("Apply skill %q (base dir: %s):\n\n%s", sk.Name, sk.BaseDir, sk.Body)
		if strings.TrimSpace(msg) != "" {
			skillPrompt += "\n\nUser request:\n" + strings.TrimSpace(msg)
		} else {
			skillPrompt += "\n\nAcknowledge that you have loaded this skill and ask how I would like to proceed."
		}
		return false, st.executeTurn(ctx, skillPrompt, nil)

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
		if ag, err := newReg.ResolveAgent(st.ag.Name); err == nil {
			st.ag = ag
		}
		if m, err := newReg.ResolveModel(st.model.Name, st.ag); err == nil {
			st.model = m
		}
		fmt.Fprintf(st.app.Stdout, "Reloaded configs from %s: %d model(s), %d agent(s), %d skill(s).\n",
			st.rootDir, len(st.reg.Models), len(st.reg.Agents), len(st.reg.Skills))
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
		var loaded *session.Session
		var err error
		if rest == "last" || rest == "latest" {
			loaded, err = st.store.Latest(st.uctx.User)
		} else {
			loaded, err = st.store.Load(st.uctx.User, rest)
		}
		if err != nil {
			return false, err
		}
		st.sess = loaded
		st.pendingImages = nil
		if loaded.Meta.Agent != "" {
			if ag, err := st.reg.ResolveAgent(loaded.Meta.Agent); err == nil {
				st.ag = ag
			}
		}
		if loaded.Meta.Model != "" {
			if m, err := st.reg.ResolveModel(loaded.Meta.Model, st.ag); err == nil {
				st.model = m
			}
		}
		fmt.Fprintf(st.app.Stdout, "Resumed session %s (%d msgs, %d assets, agent=%s, model=%s)\n",
			loaded.Meta.ID, len(loaded.Messages), loaded.AssetCount(), st.ag.Name, st.model.Name)
		return false, nil

	case "/new", "/clear":
		sess, err := st.store.Create(st.uctx, session.Meta{
			Channel: "cli",
			Agent:   st.ag.Name,
			Model:   st.model.Name,
			WorkDir: st.uctx.WorkDir,
		})
		if err != nil {
			return false, err
		}
		st.sess = sess
		st.pendingImages = nil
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
	}

	_, err := runner.RunTurn(turnCtx, agent.TurnRequest{
		Session:          st.sess,
		UserContext:      st.uctx,
		Agent:            st.ag,
		Model:            st.model,
		ThinkingOverride: st.thinkingOverride,
		UserParts:        parts,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			st.renderer.Reset()
			fmt.Fprintln(st.app.Stdout, "[Interrupted]")
			return nil
		}
		return err
	}
	st.pendingImages = nil
	return nil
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

// replCompleter provides dynamic Tab completion for slash commands, models, agents, skills, and efforts.
type replCompleter struct {
	st *replState
}

var slashCommands = []string{
	"/help", "/model", "/agent", "/thinking", "/skills", "/skill",
	"/image", "/reload", "/user", "/sessions", "/resume", "/new",
	"/clear", "/usage", "/prompt", "/exit",
}

var thinkingEfforts = []string{
	config.EffortNone, config.EffortMinimal, config.EffortLow,
	config.EffortMedium, config.EffortHigh, config.EffortXHigh, config.EffortMax,
}

func (c *replCompleter) Do(line []rune, pos int) ([][]rune, int) {
	prefix := string(line[:pos])
	if !strings.HasPrefix(prefix, "/") {
		return nil, 0
	}

	if !strings.ContainsRune(prefix, ' ') {
		return matchCandidates(prefix, slashCommands)
	}

	cmd, arg, _ := strings.Cut(prefix, " ")
	arg = strings.TrimLeft(arg, " ")
	switch strings.ToLower(cmd) {
	case "/model":
		return matchCandidates(arg, c.st.reg.ModelNames())
	case "/agent":
		return matchCandidates(arg, c.st.reg.AgentNames())
	case "/skill":
		return matchCandidates(arg, c.st.reg.SkillNames())
	case "/thinking":
		return matchCandidates(arg, thinkingEfforts)
	case "/resume":
		var ids []string
		if sums, err := c.st.store.List(c.st.uctx.User); err == nil {
			for _, s := range sums {
				ids = append(ids, s.Meta.ID)
			}
		}
		ids = append(ids, "last")
		return matchCandidates(arg, ids)
	default:
		return nil, 0
	}
}

func matchCandidates(prefix string, candidates []string) ([][]rune, int) {
	var out [][]rune
	sorted := slices.Clone(candidates)
	slices.Sort(sorted)
	for _, cand := range sorted {
		if strings.HasPrefix(cand, prefix) {
			suffix := cand[len(prefix):]
			out = append(out, []rune(suffix))
		}
	}
	return out, len([]rune(prefix))
}
