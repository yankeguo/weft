package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/setup"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/ui"
)

func (a *App) cmdSetup(ctx context.Context) error {
	rootDir, err := a.resolveRootDir()
	if err != nil {
		return err
	}
	approvalMode := tools.ApprovalAsk
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("WEFT_APPROVAL"))); raw != "" {
		switch tools.ApprovalMode(raw) {
		case tools.ApprovalAsk, tools.ApprovalAuto, tools.ApprovalReadOnly:
			approvalMode = tools.ApprovalMode(raw)
		default:
			return fmt.Errorf("invalid WEFT_APPROVAL %q (expected ask|auto|readonly)", raw)
		}
	} else if !a.isStdinTTY() {
		approvalMode = tools.ApprovalReadOnly
	}
	return setup.Run(ctx, setup.Options{
		RootDir:      rootDir,
		Stdin:        a.Stdin,
		Stdout:       a.Stdout,
		Stderr:       a.Stderr,
		IsTTY:        a.isStdinTTY(),
		HTTPClient:   a.HTTPClient,
		ApprovalMode: approvalMode,
		Version:      a.version(),
	})
}

func (a *App) cmdCheck(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft check [flags]\n\nValidate ./models, ./agents, ./skills, and environment variable references.")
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
	if err := session.ValidateUser(base.User); err != nil {
		return err
	}
	isoMode, err := base.effectiveIsolation()
	if err != nil {
		return err
	}
	isoStatus := sandbox.InspectStatus(reg.RootDir, base.User, isoMode)

	color := a.useStdoutColor()
	var styles cliPalette
	if color {
		styles = newCLIPalette(a.hasDarkBackground())
	}
	fmt.Fprintf(a.Stdout, "Root dir:    %s\n", reg.RootDir)
	fmt.Fprintf(a.Stdout, "User:        %s (workspace: %s)\n", base.User, filepath.Join(session.UsersRoot(reg.RootDir), base.User, "workspace"))
	fmt.Fprintf(a.Stdout, "Isolation:   %s\n", formatIsolationStatus(isoStatus))
	if spec, matchedKeys, _ := sandbox.ResolveBashEnvPass(reg.RootDir); spec != "" {
		if len(matchedKeys) > 0 {
			fmt.Fprintf(a.Stdout, "Bash env:    %s=%s (passing %d var(s): %s)\n",
				sandbox.EnvBashPass, spec, len(matchedKeys), strings.Join(matchedKeys, ", "))
		} else {
			fmt.Fprintf(a.Stdout, "Bash env:    %s=%s (0 matching vars currently set)\n",
				sandbox.EnvBashPass, spec)
		}
	}
	fmt.Fprintf(a.Stdout, "Discovered:  %d model(s), %d agent(s), %d skill(s)\n", len(reg.Models), len(reg.Agents), len(reg.Skills))

	diags := reg.Validate()
	if len(diags) == 0 {
		status := "Status: OK (no errors or warnings)"
		if color {
			status = styles.green.Render("✓ ") + status
		}
		fmt.Fprintln(a.Stdout, status)
		return nil
	}
	errCount, warnCount := 0, 0
	for _, d := range diags {
		if d.Severity == "error" {
			errCount++
		} else {
			warnCount++
		}
		if color {
			sev := styles.amber.Render("[warning]")
			if d.Severity == "error" {
				sev = styles.red.Render("[error]  ")
			}
			if d.File != "" {
				fmt.Fprintf(a.Stdout, "  %s %s: %s\n", sev, styles.bold.Render(config.RelDisplayPath(reg.RootDir, d.File)), d.Message)
			} else {
				fmt.Fprintf(a.Stdout, "  %s %s\n", sev, d.Message)
			}
		} else {
			fmt.Fprintln(a.Stdout, " ", d.RelativeString(reg.RootDir))
		}
	}
	fmt.Fprintf(a.Stdout, "Summary:     %d error(s), %d warning(s)\n", errCount, warnCount)
	if config.HasErrors(diags) {
		return fmt.Errorf("configuration check failed with %d error(s)", errCount)
	}
	return nil
}

func (a *App) cmdModels(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft models [show <name>]\n\nList configured models in ./models/ or inspect a single model.")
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

	if fs.NArg() >= 2 && fs.Arg(0) == "show" {
		name := fs.Arg(1)
		m, ok := reg.Models[name]
		if !ok {
			return fmt.Errorf("model %q not found", name)
		}
		a.printModelDetail(m)
		return nil
	}

	names := reg.ModelNames()
	if len(names) == 0 {
		fmt.Fprintln(a.Stdout, "No models found in ./models/. Run `weft setup` or add ./models/<name>.md.")
		return nil
	}
	defName := reg.DefaultModelName()
	rows := make([][]string, 0, len(names))
	for _, n := range names {
		m := reg.Models[n]
		label := m.Name
		if m.Name == defName {
			label += "*"
		}
		rows = append(rows, []string{
			label,
			m.Provider,
			m.EffectiveModelID(),
			fmt.Sprintf("%v", m.Vision),
			m.Thinking.Label(),
			config.RelDisplayPath(reg.RootDir, m.SourcePath),
		})
	}
	a.renderCLITable([]string{"NAME", "PROVIDER", "MODEL ID", "VISION", "THINKING", "SOURCE"}, rows)
	return nil
}

func (a *App) printModelDetail(m *config.ModelConfig) {
	fmt.Fprintf(a.Stdout, "Name:           %s\n", m.Name)
	fmt.Fprintf(a.Stdout, "Default:        %v\n", m.Default)
	fmt.Fprintf(a.Stdout, "Source:         %s\n", m.SourcePath)
	fmt.Fprintf(a.Stdout, "Provider:       %s\n", m.Provider)
	fmt.Fprintf(a.Stdout, "URL:            %s\n", m.EffectiveURL())
	fmt.Fprintf(a.Stdout, "Model ID:       %s\n", m.EffectiveModelID())
	fmt.Fprintf(a.Stdout, "API Key:        %s\n", m.MaskedAPIKey())
	fmt.Fprintf(a.Stdout, "Capabilities:   vision=%v tools=%v streaming=%v\n", m.Vision, m.Tools, m.Streaming)
	fmt.Fprintf(a.Stdout, "Limits:         context_window=%d max_tokens=%d timeout=%s\n", m.ContextWindow, m.MaxTokens, m.EffectiveTimeout())
	fmt.Fprintf(a.Stdout, "Thinking:       enabled=%v effort=%q budget_tokens=%d include_thoughts=%v\n",
		m.Thinking.Enabled, m.Thinking.Effort, m.Thinking.BudgetTokens, m.Thinking.ShouldIncludeThoughts())
	if len(m.MissingEnvVars) > 0 {
		fmt.Fprintf(a.Stdout, "Missing Env:    %s\n", strings.Join(m.MissingEnvVars, ", "))
	}
	if m.SystemPrompt != "" {
		fmt.Fprintf(a.Stdout, "\nModel Prompt Addendum:\n%s\n", m.SystemPrompt)
	}
}

func (a *App) cmdAgents(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("agents", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft agents [show <name>]\n\nList configured agents in ./agents/ or inspect a single agent.")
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
	if fs.NArg() >= 2 && fs.Arg(0) == "show" {
		ag, ok := reg.Agents[fs.Arg(1)]
		if !ok {
			return fmt.Errorf("agent %q not found", fs.Arg(1))
		}
		fmt.Fprintf(a.Stdout, "Name:        %s\n", ag.Name)
		fmt.Fprintf(a.Stdout, "Default:     %v\n", ag.Default)
		fmt.Fprintf(a.Stdout, "Source:      %s\n", ag.SourcePath)
		fmt.Fprintf(a.Stdout, "Description: %s\n", ag.Description)
		fmt.Fprintf(a.Stdout, "Model:       %s\n", ag.Model)
		fmt.Fprintf(a.Stdout, "Max Turns:   %d\n", ag.EffectiveMaxTurns())
		fmt.Fprintf(a.Stdout, "Tools:       %v (disallowed: %v)\n", ag.Tools, ag.DisallowedTools)
		fmt.Fprintf(a.Stdout, "Skills:      %v\n", ag.Skills)
		fmt.Fprintf(a.Stdout, "Subagents:   %v\n", ag.Subagents)
		if ag.SystemPrompt != "" {
			fmt.Fprintf(a.Stdout, "\nPrompt:\n%s\n", ag.SystemPrompt)
		}
		return nil
	}

	names := reg.AgentNames()
	if len(names) == 0 {
		fmt.Fprintln(a.Stdout, "No agent definitions found in ./agents/ (built-in default agent will be used).")
		return nil
	}
	defName := reg.DefaultAgentName()
	defModel := reg.DefaultModelName()
	rows := make([][]string, 0, len(names))
	for _, n := range names {
		ag := reg.Agents[n]
		label := ag.Name
		if ag.Name == defName {
			label += "*"
		}
		modelStr := ag.Model
		if modelStr == "" {
			if defModel != "" {
				modelStr = defModel + " (default)"
			} else {
				modelStr = "(default)"
			}
		}
		rows = append(rows, []string{
			label,
			modelStr,
			strings.Join(ag.Subagents, ","),
			ag.Description,
			config.RelDisplayPath(reg.RootDir, ag.SourcePath),
		})
	}
	a.renderCLITable([]string{"NAME", "MODEL", "SUBAGENTS", "DESCRIPTION", "SOURCE"}, rows)
	return nil
}

func (a *App) cmdSkills(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("skills", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft skills [show <name>]\n\nList configured skills in ./skills/ or inspect a single skill.")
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
	if fs.NArg() >= 2 && fs.Arg(0) == "show" {
		sk, ok := reg.Skills[fs.Arg(1)]
		if !ok {
			return fmt.Errorf("skill %q not found", fs.Arg(1))
		}
		fmt.Fprintf(a.Stdout, "Name:        %s\n", sk.Name)
		fmt.Fprintf(a.Stdout, "Description: %s\n", sk.Description)
		fmt.Fprintf(a.Stdout, "Directory:   %s\n", sk.BaseDir)
		if len(sk.Files) > 0 {
			fmt.Fprintf(a.Stdout, "Files:       %s\n", strings.Join(sk.Files, ", "))
		}
		fmt.Fprintf(a.Stdout, "\n%s\n", sk.Body)
		return nil
	}

	names := reg.SkillNames()
	if len(names) == 0 {
		fmt.Fprintln(a.Stdout, "No skills found in ./skills/.")
		return nil
	}
	rows := make([][]string, 0, len(names))
	for _, n := range names {
		sk := reg.Skills[n]
		rows = append(rows, []string{
			sk.Name,
			fmt.Sprintf("%d", len(sk.Files)),
			sk.Description,
			config.RelDisplayPath(reg.RootDir, sk.BaseDir),
		})
	}
	a.renderCLITable([]string{"NAME", "FILES", "DESCRIPTION", "DIR"}, rows)
	return nil
}

func (a *App) cmdSessions(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	var allUsers bool
	fs.BoolVar(&allUsers, "all-users", false, "List sessions across all users")
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft sessions [flags] [list | show <id> | delete <id>]\n\nManage persisted user sessions under ./data/users/<user>/sessions/.")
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
	store := session.NewStore(reg.RootDir)

	action := "list"
	if fs.NArg() > 0 {
		action = fs.Arg(0)
	}

	switch action {
	case "list":
		users := []string{base.User}
		if allUsers {
			users, err = store.ListUsers()
			if err != nil {
				return err
			}
		}
		var rows [][]string
		for _, u := range users {
			sums, err := store.List(u)
			if err != nil {
				return err
			}
			for _, s := range sums {
				rows = append(rows, []string{
					s.Meta.User,
					s.Meta.ID,
					s.Meta.Model,
					s.Meta.Agent,
					fmt.Sprintf("%d", s.MessageCount),
					fmt.Sprintf("%d", s.AssetCount),
					s.Meta.Title,
				})
			}
		}
		if len(rows) == 0 {
			fmt.Fprintf(a.Stdout, "No sessions found under %s.\n", session.UsersRoot(reg.RootDir))
			return nil
		}
		a.renderCLITable([]string{"USER", "SESSION ID", "MODEL", "AGENT", "MSGS", "ASSETS", "TITLE"}, rows)
		return nil
	case "show":
		if fs.NArg() < 2 {
			return errors.New("usage: weft sessions show <session-id>")
		}
		sess, err := store.Load(base.User, fs.Arg(1))
		if err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Session:  %s (user=%s)\n", sess.Meta.ID, sess.Meta.User)
		fmt.Fprintf(a.Stdout, "Dir:      %s\n", sess.Dir)
		fmt.Fprintf(a.Stdout, "WorkDir:  %s\n", sess.Meta.WorkDir)
		fmt.Fprintf(a.Stdout, "Agent:    %s\n", sess.Meta.Agent)
		fmt.Fprintf(a.Stdout, "Model:    %s\n", sess.Meta.Model)
		fmt.Fprintf(a.Stdout, "Messages: %d, Assets: %d\n", len(sess.Messages), sess.AssetCount())
		fmt.Fprintf(a.Stdout, "Usage:    in=%d out=%d thinking=%d cache_read=%d\n",
			sess.Usage.InputTokens, sess.Usage.OutputTokens, sess.Usage.ThinkingTokens, sess.Usage.CacheReadTokens)
		for i, m := range sess.Messages {
			fmt.Fprintf(a.Stdout, "\n[%d] %s:\n", i+1, m.Role)
			for _, p := range m.Parts {
				switch p.Type {
				case llm.PartText:
					fmt.Fprintln(a.Stdout, p.Text)
				case llm.PartImage:
					fmt.Fprintf(a.Stdout, "[image: %s (%s, %s)]\n", p.OrigName, p.MIMEType, p.AssetPath)
				case llm.PartToolCall:
					fmt.Fprintf(a.Stdout, "[tool_call: %s %s]\n", p.ToolName, string(p.ToolArguments))
				case llm.PartToolResult:
					fmt.Fprintf(a.Stdout, "[tool_result: %s err=%v]\n", p.ToolName, p.IsError)
				}
			}
		}
		return nil
	case "delete", "rm":
		if fs.NArg() < 2 {
			return errors.New("usage: weft sessions delete <session-id>")
		}
		if err := store.Delete(base.User, fs.Arg(1)); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Deleted session %s/%s (including assets).\n", base.User, fs.Arg(1))
		return nil
	default:
		return fmt.Errorf("unknown sessions action %q (expected list|show|delete)", action)
	}
}

func (a *App) cmdRun(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindRun(fs)

	var images stringSliceFlag
	var outputFmt string
	fs.Var(&images, "image", "Attach an image file (repeatable)")
	fs.Var(&images, "i", "Alias for --image")
	fs.StringVar(&outputFmt, "output", "text", "Output format: text | json")
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft run [flags] [prompt]\n\nExecute a single non-interactive turn (supports stdin pipe and --image).")
		fs.PrintDefaults()
	}

	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if piped, ok := a.readPipedStdin(); ok && strings.TrimSpace(piped) != "" {
		if prompt != "" {
			prompt = prompt + "\n\n" + piped
		} else {
			prompt = piped
		}
	}
	if prompt == "" && len(images) == 0 {
		return errors.New("prompt is required (pass arguments, --image, or pipe via stdin)")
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

	var parts []llm.ContentPart
	if prompt != "" {
		parts = append(parts, llm.TextPart(prompt))
	}
	for _, imgPath := range images {
		resolved := resolveInputImagePath(imgPath, uctx.WorkspaceDir, reg.RootDir)
		imgPart, err := tools.LoadImageFile(resolved)
		if err != nil {
			return err
		}
		parts = append(parts, imgPart)
	}

	var obs agent.Observer
	switch strings.ToLower(strings.TrimSpace(outputFmt)) {
	case "json":
		obs = ui.NewJSONRenderer(a.Stdout)
	case "text", "":
		obs = ui.NewTerminalRenderer(a.Stdout, a.Stderr, true)
	default:
		return fmt.Errorf("invalid --output %q (expected text|json)", outputFmt)
	}

	var approver tools.Approver = tools.StaticApprover{Allow: false}
	if approvalMode == tools.ApprovalAsk && a.isStdinTTY() {
		approver = ui.NewTerminalApprover(a.Stdin, a.Stderr)
	}

	runner := &agent.Runner{
		Registry:     reg,
		Store:        store,
		Tools:        tools.DefaultRegistry(),
		HTTPClient:   a.HTTPClient,
		Approver:     approver,
		ApprovalMode: approvalMode,
		Observer:     obs,
		Isolation:    iso,
	}

	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	_, err = runner.RunTurn(runCtx, agent.TurnRequest{
		Session:          sess,
		UserContext:      uctx,
		Agent:            ag,
		Model:            model,
		ThinkingOverride: thinkingOverride,
		UserParts:        parts,
	})
	return err
}

func formatIsolationStatus(st sandbox.Status) string {
	if st.UIDActive {
		if st.HasMapped {
			return fmt.Sprintf("mode=%s -> Linux multi-UID active (uid=%d, gid=%d) + os.OpenRoot", st.Mode, st.UID, st.GID)
		}
		return fmt.Sprintf("mode=%s -> Linux multi-UID ready (UID allocated on first run) + os.OpenRoot", st.Mode)
	}
	return fmt.Sprintf("mode=%s -> %s", st.Mode, st.Reason)
}

func formatUserIsolation(iso *sandbox.UserIsolation) string {
	if iso == nil {
		return "workspace os.OpenRoot"
	}
	if iso.Active {
		return fmt.Sprintf("Linux multi-UID (uid=%d, gid=%d) + os.OpenRoot", iso.Cred.UID, iso.Cred.GID)
	}
	if iso.Notice != "" {
		return fmt.Sprintf("workspace os.OpenRoot (%s)", iso.Notice)
	}
	return "workspace os.OpenRoot"
}

type cliPalette struct {
	header lipgloss.Style
	bold   lipgloss.Style
	accent lipgloss.Style
	green  lipgloss.Style
	amber  lipgloss.Style
	red    lipgloss.Style
}

func newCLIPalette(isDark bool) cliPalette {
	ld := lipgloss.LightDark(isDark)
	return cliPalette{
		header: lipgloss.NewStyle().Bold(true).Foreground(ld(lipgloss.Color("#374151"), lipgloss.Color("#9CA3AF"))),
		bold:   lipgloss.NewStyle().Bold(true),
		accent: lipgloss.NewStyle().Bold(true).Foreground(ld(lipgloss.Color("#0D7C66"), lipgloss.Color("#5EEAD4"))),
		green:  lipgloss.NewStyle().Bold(true).Foreground(ld(lipgloss.Color("#15803D"), lipgloss.Color("#4ADE80"))),
		amber:  lipgloss.NewStyle().Foreground(ld(lipgloss.Color("#B45309"), lipgloss.Color("#FBBF24"))),
		red:    lipgloss.NewStyle().Bold(true).Foreground(ld(lipgloss.Color("#DC2626"), lipgloss.Color("#F87171"))),
	}
}

func (a *App) useStdoutColor() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	f, ok := a.Stdout.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func (a *App) hasDarkBackground() bool {
	inF, okIn := a.Stdin.(*os.File)
	outF, okOut := a.Stdout.(*os.File)
	if !okIn || !okOut || !term.IsTerminal(int(inF.Fd())) || !term.IsTerminal(int(outF.Fd())) {
		return true
	}
	return lipgloss.HasDarkBackground(inF, outF)
}

// renderCLITable renders a Unicode/CJK-safe aligned table with optional TTY styling.
func (a *App) renderCLITable(headers []string, rows [][]string) {
	useColor := a.useStdoutColor()
	var styles cliPalette
	if useColor {
		styles = newCLIPalette(a.hasDarkBackground())
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = lipgloss.Width(h)
	}
	for _, row := range rows {
		for i := 0; i < len(row) && i < len(widths); i++ {
			if cw := lipgloss.Width(row[i]); cw > widths[i] {
				widths[i] = cw
			}
		}
	}

	writeRow := func(cells []string, isHeader bool) {
		var sb strings.Builder
		for i := 0; i < len(headers); i++ {
			val := ""
			if i < len(cells) {
				val = cells[i]
			}
			padded := val
			if i+1 < len(headers) {
				if pad := widths[i] - lipgloss.Width(val); pad > 0 {
					padded += strings.Repeat(" ", pad)
				}
			}
			if useColor {
				switch {
				case isHeader:
					sb.WriteString(styles.header.Render(padded))
				case i == 0 && strings.HasSuffix(val, "*"):
					sb.WriteString(styles.accent.Render(padded))
				default:
					sb.WriteString(padded)
				}
			} else {
				sb.WriteString(padded)
			}
			if i+1 < len(headers) {
				sb.WriteString("  ")
			}
		}
		fmt.Fprintln(a.Stdout, sb.String())
	}

	writeRow(headers, true)
	for _, row := range rows {
		writeRow(row, false)
	}
}

func resolveInputImagePath(imgPath, workspaceDir, rootDir string) string {
	if filepath.IsAbs(imgPath) {
		return imgPath
	}
	wsCandidate := filepath.Join(workspaceDir, imgPath)
	if _, err := os.Stat(wsCandidate); err == nil {
		return wsCandidate
	}
	rootCandidate := filepath.Join(rootDir, imgPath)
	if _, err := os.Stat(rootCandidate); err == nil {
		return rootCandidate
	}
	return wsCandidate
}

func loadOrCreateSession(store *session.Store, uctx *session.UserContext, sessionFlag, agentName, modelName string) (*session.Session, error) {
	switch strings.ToLower(strings.TrimSpace(sessionFlag)) {
	case "":
		return store.Create(uctx, session.Meta{
			Channel: "cli",
			Agent:   agentName,
			Model:   modelName,
			WorkDir: uctx.WorkDir,
		})
	case "last", "latest":
		return store.Latest(uctx.User)
	default:
		return store.Load(uctx.User, sessionFlag)
	}
}

func (a *App) isStdinTTY() bool {
	f, ok := a.Stdin.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func (a *App) readPipedStdin() (string, bool) {
	if a.Stdin == nil || a.isStdinTTY() {
		return "", false
	}
	if f, ok := a.Stdin.(*os.File); ok {
		info, err := f.Stat()
		if err != nil {
			return "", false
		}
		if (info.Mode() & os.ModeCharDevice) != 0 {
			return "", false
		}
	}
	b, err := io.ReadAll(a.Stdin)
	if err != nil || len(b) == 0 {
		return "", false
	}
	return string(b), true
}
