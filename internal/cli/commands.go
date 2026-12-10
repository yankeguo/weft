package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/ui"
)

func (a *App) cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	target := "."
	if fs.NArg() > 0 {
		target = fs.Arg(0)
	} else if strings.TrimSpace(a.RootDir) != "" {
		target = a.RootDir
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	created, err := config.InitWorkspace(absTarget)
	if err != nil {
		return err
	}
	if len(created) == 0 {
		fmt.Fprintf(a.Stdout, "Directory %s is already initialized (no files overwritten).\n", absTarget)
		return nil
	}
	fmt.Fprintf(a.Stdout, "Initialized weft root in %s:\n", absTarget)
	for _, f := range created {
		fmt.Fprintf(a.Stdout, "  + %s\n", f)
	}
	fmt.Fprintln(a.Stdout, "\nNext steps:")
	fmt.Fprintln(a.Stdout, "  1. Copy .env.example to .env and add your API key(s) (or export env vars)")
	fmt.Fprintln(a.Stdout, "  2. Run `weft check` from this root directory")
	fmt.Fprintln(a.Stdout, "  3. Run `weft` to start an interactive session (cwd switches to ./data/users/cli/workspace)")
	return nil
}

func (a *App) cmdCheck(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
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

	fmt.Fprintf(a.Stdout, "Root dir:    %s\n", reg.RootDir)
	fmt.Fprintf(a.Stdout, "User:        %s (workspace: %s)\n", base.User, filepath.Join(session.UsersRoot(reg.RootDir), base.User, "workspace"))
	fmt.Fprintf(a.Stdout, "AGENTS.md:   %v\n", reg.AgentsMD != "")
	fmt.Fprintf(a.Stdout, "Discovered:  %d model(s), %d agent(s), %d skill(s)\n", len(reg.Models), len(reg.Agents), len(reg.Skills))

	diags := reg.Validate()
	if len(diags) == 0 {
		fmt.Fprintln(a.Stdout, "Status: OK (no errors or warnings)")
		return nil
	}
	for _, d := range diags {
		fmt.Fprintln(a.Stdout, " ", d.String())
	}
	if config.HasErrors(diags) {
		return fmt.Errorf("configuration check failed with errors")
	}
	return nil
}

func (a *App) cmdModels(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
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
		fmt.Fprintln(a.Stdout, "No models found in ./models/. Run `weft init` or add ./models/<name>.md.")
		return nil
	}
	defName := reg.DefaultModelName()
	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tPROVIDER\tMODEL ID\tVISION\tTHINKING\tSOURCE")
	for _, n := range names {
		m := reg.Models[n]
		thinkStr := "off"
		if m.Thinking.Enabled {
			if m.Thinking.BudgetTokens > 0 {
				thinkStr = fmt.Sprintf("budget:%d", m.Thinking.BudgetTokens)
			} else if m.Thinking.Effort != "" {
				thinkStr = m.Thinking.Effort
			} else {
				thinkStr = "on"
			}
		}
		label := m.Name
		if m.Name == defName {
			label += "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%s\t%s\n", label, m.Provider, m.EffectiveModelID(), m.Vision, thinkStr, relDisplay(reg.RootDir, m.SourcePath))
	}
	return tw.Flush()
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
	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMODEL\tSUBAGENTS\tDESCRIPTION\tSOURCE")
	for _, n := range names {
		ag := reg.Agents[n]
		label := ag.Name
		if ag.Name == defName {
			label += "*"
		}
		modelStr := ag.Model
		if modelStr == "" {
			if defModel := reg.DefaultModelName(); defModel != "" {
				modelStr = defModel + " (default)"
			} else {
				modelStr = "(default)"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", label, modelStr, strings.Join(ag.Subagents, ","), ag.Description, relDisplay(reg.RootDir, ag.SourcePath))
	}
	return tw.Flush()
}

func (a *App) cmdSkills(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("skills", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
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
	tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tFILES\tDESCRIPTION\tDIR")
	for _, n := range names {
		sk := reg.Skills[n]
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", sk.Name, len(sk.Files), sk.Description, relDisplay(reg.RootDir, sk.BaseDir))
	}
	return tw.Flush()
}

func (a *App) cmdSessions(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	var allUsers bool
	fs.BoolVar(&allUsers, "all-users", false, "List sessions across all users")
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
		tw := tabwriter.NewWriter(a.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "USER\tSESSION ID\tMODEL\tAGENT\tMSGS\tASSETS\tTITLE")
		total := 0
		for _, u := range users {
			sums, err := store.List(u)
			if err != nil {
				return err
			}
			for _, s := range sums {
				total++
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
					s.Meta.User, s.Meta.ID, s.Meta.Model, s.Meta.Agent, s.MessageCount, s.AssetCount, s.Meta.Title)
			}
		}
		if total == 0 {
			fmt.Fprintf(a.Stdout, "No sessions found under %s.\n", session.UsersRoot(reg.RootDir))
			return nil
		}
		return tw.Flush()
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
	}

	_, err = runner.RunTurn(ctx, agent.TurnRequest{
		Session:          sess,
		UserContext:      uctx,
		Agent:            ag,
		Model:            model,
		ThinkingOverride: thinkingOverride,
		UserParts:        parts,
	})
	return err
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

func relDisplay(root, target string) string {
	if rel, err := filepath.Rel(root, target); err == nil && !strings.HasPrefix(rel, "..") {
		return "./" + filepath.ToSlash(rel)
	}
	return target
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
