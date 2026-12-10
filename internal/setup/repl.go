package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ergochat/readline"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/modelsdev"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/ui"
)

// Options configures a `weft setup` session in RootDir.
type Options struct {
	RootDir      string
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	IsTTY        bool
	HTTPClient   *http.Client
	ModelsDevURL string // Defaults to modelsdev.DefaultAPIURL
	ApprovalMode tools.ApprovalMode
	Version      string
}

type setupState struct {
	opts         Options
	rootDir      string
	model        *config.ModelConfig
	setupAgent   *config.AgentConfig
	setupReg     *config.Registry
	setupTools   *tools.Registry
	systemPrompt string
	history      []llm.Message
	usage        llm.Usage
	approver     tools.Approver
	renderer     *ui.TerminalRenderer
}

// Run executes the complete `weft setup` lifecycle in opts.RootDir:
// 1. Ensure models/, agents/, skills/ exist; populate starter placeholders (excluding models/) if all are empty.
// 2. Resolve setup model:
//    - models/ empty -> launch models.dev interactive wizard to create a default model
//    - models/ has an explicit default: true model -> use it directly
//    - models/ non-empty without default: true -> ask user to select one
// 3. Enter Setup TUI operating directly on RootDir with only the embedded weft-setup-guide skill loaded.
func Run(ctx context.Context, opts Options) error {
	rootDir := opts.RootDir
	if strings.TrimSpace(rootDir) == "" {
		var err error
		rootDir, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("get working directory: %w", err)
		}
	}
	var err error
	rootDir, err = filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("resolve root dir: %w", err)
	}

	boot, err := BootstrapRoot(rootDir)
	if err != nil {
		return err
	}
	if len(boot.CreatedDirs) > 0 {
		fmt.Fprintf(opts.Stdout, "Initialized directories in %s: %s\n", rootDir, strings.Join(boot.CreatedDirs, ", "))
	}
	if boot.PopulatedPlaceholders && len(boot.CreatedFiles) > 0 {
		fmt.Fprintln(opts.Stdout, "Populated starter placeholders (models/ left empty for guided setup):")
		for _, f := range boot.CreatedFiles {
			fmt.Fprintf(opts.Stdout, "  + %s\n", f)
		}
	}

	reg, err := config.Load(rootDir)
	if err != nil {
		return err
	}

	var (
		activeModel *config.ModelConfig
		cachedCat   *modelsdev.Catalog
	)

	switch {
	case len(reg.Models) == 0:
		if !opts.IsTTY {
			return errors.New("models/ is empty; run `weft setup` in an interactive terminal to launch the models.dev setup wizard")
		}
		draft, cat, err := RunModelWizard(ctx, rootDir, opts.HTTPClient, opts.ModelsDevURL)
		if err != nil {
			if errors.Is(err, ErrSetupCancelled) {
				fmt.Fprintln(opts.Stdout, "Setup cancelled.")
				return nil
			}
			return err
		}
		cachedCat = cat
		writtenPath, err := WriteModelDraft(rootDir, *draft)
		if err != nil {
			return err
		}
		relWritten := writtenPath
		if r, rerr := filepath.Rel(rootDir, writtenPath); rerr == nil {
			relWritten = "./" + filepath.ToSlash(r)
		}
		fmt.Fprintf(opts.Stdout, "Saved default model to %s\n", relWritten)
		if strings.TrimSpace(draft.APIKeyValue) != "" && strings.TrimSpace(draft.EnvVar) != "" {
			fmt.Fprintf(opts.Stdout, "Saved %s to ./.env (mode 0600)\n", draft.EnvVar)
		}
		reg, err = config.Load(rootDir)
		if err != nil {
			return err
		}
		if m, ok := reg.ExplicitDefaultModel(); ok {
			activeModel = m
		} else {
			activeModel, err = reg.ResolveModel(nil)
			if err != nil {
				return err
			}
		}

	default:
		if defModel, ok := reg.ExplicitDefaultModel(); ok {
			activeModel = defModel
		} else {
			names := reg.ModelNames()
			models := make([]*config.ModelConfig, 0, len(names))
			for _, n := range names {
				models = append(models, reg.Models[n])
			}
			picked, err := RunModelPicker(models, opts.IsTTY, opts.Stdin, opts.Stdout)
			if err != nil {
				if errors.Is(err, ErrSetupCancelled) {
					fmt.Fprintln(opts.Stdout, "Setup cancelled.")
					return nil
				}
				return err
			}
			activeModel = picked
		}
	}

	// Build isolated setup registry: do NOT load user ./skills/, ./agents/, or ./AGENTS.md.
	// Load ONLY the embedded weft-setup-guide skill.
	setupSkill := EmbeddedSetupSkill()
	setupReg := &config.Registry{
		RootDir: rootDir,
		Skills: map[string]*config.SkillConfig{
			setupSkill.Name: setupSkill,
		},
	}

	setupTools := tools.NewRegistry()
	setupTools.Register(&tools.ReadFileTool{})
	setupTools.Register(&tools.WriteFileTool{})
	setupTools.Register(&tools.EditFileTool{})
	setupTools.Register(&tools.GlobTool{})
	setupTools.Register(&tools.GrepTool{})
	setupTools.Register(&tools.BashTool{})
	setupTools.Register(&tools.LoadSkillTool{})
	setupTools.Register(NewSearchModelsDevTool(opts.HTTPClient, opts.ModelsDevURL, cachedCat))

	setupAgent := &config.AgentConfig{
		Name:        "weft-setup",
		Description: "Interactive weft configuration assistant",
		Skills:      []string{setupSkill.Name},
		MaxTurns:    50,
	}

	approvalMode := opts.ApprovalMode
	if approvalMode == "" {
		if opts.IsTTY {
			approvalMode = tools.ApprovalAsk
		} else {
			approvalMode = tools.ApprovalReadOnly
		}
	}
	var approver tools.Approver = tools.StaticApprover{Allow: approvalMode == tools.ApprovalAuto}
	if approvalMode == tools.ApprovalAsk && opts.IsTTY {
		approver = ui.NewTerminalApprover(opts.Stdin, opts.Stdout)
	}

	st := &setupState{
		opts:         opts,
		rootDir:      rootDir,
		model:        activeModel,
		setupAgent:   setupAgent,
		setupReg:     setupReg,
		setupTools:   setupTools,
		systemPrompt: composeSetupSystemPrompt(rootDir, activeModel, setupSkill),
		approver:     approver,
		renderer:     ui.NewTerminalRenderer(opts.Stdout, opts.Stdout, true),
	}
	st.opts.ApprovalMode = approvalMode

	st.printBanner(setupSkill)
	if opts.IsTTY {
		return st.runReadlineLoop(ctx)
	}
	return st.runScannerLoop(ctx)
}

func composeSetupSystemPrompt(rootDir string, model *config.ModelConfig, skill *config.SkillConfig) string {
	var sb strings.Builder
	sb.WriteString("<runtime_context>\n")
	sb.WriteString("Mode: weft setup (configuration & authoring mode)\n")
	fmt.Fprintf(&sb, "weft Root Directory (Working Directory): %s\n", rootDir)
	fmt.Fprintf(&sb, "OS/Arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&sb, "Current Date: %s\n", time.Now().Format("2006-01-02"))
	fmt.Fprintf(&sb, "Active Setup Model: %s (provider=%s, vision=%v)\n", model.Name, model.Provider, model.Vision)
	sb.WriteString("Workspace skills & external integrations are intentionally disabled in setup mode.\n")
	sb.WriteString("</runtime_context>\n\n")
	fmt.Fprintf(&sb, "<loaded_skill name=%q>\n%s\n</loaded_skill>", skill.Name, skill.Body)
	return sb.String()
}

func (st *setupState) printBanner(skill *config.SkillConfig) {
	ver := st.opts.Version
	if ver == "" {
		ver = "0.1.0"
	}
	fmt.Fprintf(st.opts.Stdout, "\nweft %s setup mode\n", ver)
	fmt.Fprintf(st.opts.Stdout, "  root:  %s\n", st.rootDir)
	fmt.Fprintf(st.opts.Stdout, "  model: %s (%s / %s, vision=%v)\n",
		st.model.Name, st.model.Provider, st.model.EffectiveModelID(), st.model.Vision)
	fmt.Fprintf(st.opts.Stdout, "  skill: %s (built-in setup guide; workspace skills disabled)\n", skill.Name)
	fmt.Fprintln(st.opts.Stdout, "Describe what you want to configure in this weft directory.")
	fmt.Fprintln(st.opts.Stdout, "Type /help for commands (/check to validate configs), Ctrl+C to interrupt a turn, Ctrl+D or /exit to quit.")
	fmt.Fprintln(st.opts.Stdout)
}

func (st *setupState) promptString() string {
	return fmt.Sprintf("weft-setup[%s]> ", st.model.Name)
}

func (st *setupState) runReadlineLoop(ctx context.Context) error {
	rl, err := readline.NewFromConfig(&readline.Config{
		Prompt:          st.promptString(),
		AutoComplete:    &setupCompleter{},
		InterruptPrompt: "^C",
		EOFPrompt:       "exit",
		Stdin:           st.opts.Stdin,
		Stdout:          st.opts.Stdout,
		Stderr:          st.opts.Stderr,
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
					fmt.Fprintln(st.opts.Stdout, "(use /exit or Ctrl+D to quit)")
				}
				continue
			}
			if errors.Is(err, io.EOF) {
				fmt.Fprintln(st.opts.Stdout)
				return nil
			}
			return err
		}
		quit, err := st.handleLine(ctx, line)
		if err != nil {
			fmt.Fprintf(st.opts.Stderr, "error: %v\n", err)
		}
		if quit {
			return nil
		}
	}
}

func (st *setupState) runScannerLoop(ctx context.Context) error {
	scanner := bufio.NewScanner(st.opts.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		quit, err := st.handleLine(ctx, scanner.Text())
		if err != nil {
			fmt.Fprintf(st.opts.Stderr, "error: %v\n", err)
		}
		if quit {
			return nil
		}
	}
	return scanner.Err()
}

func (st *setupState) handleLine(ctx context.Context, raw string) (bool, error) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return false, nil
	}
	if strings.HasPrefix(line, "/") {
		return st.handleSlashCommand(line)
	}
	return false, st.executeTurn(ctx, line)
}

func (st *setupState) handleSlashCommand(line string) (bool, error) {
	cmd, _, _ := strings.Cut(line, " ")
	cmd = strings.ToLower(strings.TrimSpace(cmd))

	switch cmd {
	case "/exit", "/quit", "/q":
		return true, nil
	case "/help", "/h":
		fmt.Fprint(st.opts.Stdout, `Setup Commands:
  /check     Validate all ./models, ./agents, ./skills, and env references
  /models    List current models in ./models/
  /agents    List current agents in ./agents/
  /skills    List current skills in ./skills/
  /clear     Clear current setup conversation history
  /usage     Show cumulative token usage for this setup session
  /exit      Exit setup mode
`)
		return false, nil
	case "/check":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(st.opts.Stdout, "Root dir:   %s\n", reg.RootDir)
		fmt.Fprintf(st.opts.Stdout, "AGENTS.md:  %v\n", reg.AgentsMD != "")
		fmt.Fprintf(st.opts.Stdout, "Discovered: %d model(s), %d agent(s), %d skill(s)\n",
			len(reg.Models), len(reg.Agents), len(reg.Skills))
		diags := reg.Validate()
		if len(diags) == 0 {
			fmt.Fprintln(st.opts.Stdout, "Status: OK (no errors or warnings)")
			return false, nil
		}
		for _, d := range diags {
			fmt.Fprintln(st.opts.Stdout, " ", d.String())
		}
		return false, nil
	case "/models":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		names := reg.ModelNames()
		if len(names) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No models in ./models/.")
			return false, nil
		}
		defName := reg.DefaultModelName()
		tw := tabwriter.NewWriter(st.opts.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tPROVIDER\tMODEL ID\tVISION\tAPI KEY")
		for _, n := range names {
			m := reg.Models[n]
			label := m.Name
			if m.Name == defName {
				label += "*"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%v\t%s\n", label, m.Provider, m.EffectiveModelID(), m.Vision, m.MaskedAPIKey())
		}
		return false, tw.Flush()
	case "/agents":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		names := reg.AgentNames()
		if len(names) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No agents in ./agents/.")
			return false, nil
		}
		defName := reg.DefaultAgentName()
		defModel := reg.DefaultModelName()
		tw := tabwriter.NewWriter(st.opts.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tMODEL\tDESCRIPTION")
		for _, n := range names {
			ag := reg.Agents[n]
			label := ag.Name
			if ag.Name == defName {
				label += "*"
			}
			ms := ag.Model
			if ms == "" && defModel != "" {
				ms = defModel + " (default)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", label, ms, ag.Description)
		}
		return false, tw.Flush()
	case "/skills":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		names := reg.SkillNames()
		if len(names) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No skills in ./skills/.")
			return false, nil
		}
		tw := tabwriter.NewWriter(st.opts.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tFILES\tDESCRIPTION")
		for _, n := range names {
			sk := reg.Skills[n]
			fmt.Fprintf(tw, "%s\t%d\t%s\n", sk.Name, len(sk.Files), sk.Description)
		}
		return false, tw.Flush()
	case "/clear":
		st.history = nil
		fmt.Fprintln(st.opts.Stdout, "Cleared setup conversation history.")
		return false, nil
	case "/usage":
		u := st.usage
		fmt.Fprintf(st.opts.Stdout, "Setup session token usage: in=%d out=%d thinking=%d cache_read=%d cache_write=%d\n",
			u.InputTokens, u.OutputTokens, u.ThinkingTokens, u.CacheReadTokens, u.CacheWriteTokens)
		return false, nil
	default:
		return false, fmt.Errorf("unknown command %q (type /help)", cmd)
	}
}

func (st *setupState) refreshActiveModel() {
	if reg, err := config.Load(st.rootDir); err == nil {
		if m, ok := reg.Models[st.model.Name]; ok && config.IsValidProvider(m.Provider) {
			st.model = m
		}
	}
}

func (st *setupState) executeTurn(ctx context.Context, text string) error {
	// Pick up any .env or active model file edits made during setup.
	st.refreshActiveModel()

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
		Registry:     st.setupReg,
		Tools:        st.setupTools,
		HTTPClient:   st.opts.HTTPClient,
		Approver:     st.approver,
		ApprovalMode: st.opts.ApprovalMode,
		Observer:     st.renderer,
	}

	res, err := runner.RunEphemeralTurn(turnCtx, agent.EphemeralTurnRequest{
		User:                 "setup",
		WorkDir:              st.rootDir,
		Agent:                st.setupAgent,
		Model:                st.model,
		SystemPromptOverride: st.systemPrompt,
		History:              st.history,
		UserParts:            []llm.ContentPart{llm.TextPart(text)},
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			st.renderer.Reset()
			fmt.Fprintln(st.opts.Stdout, "[Interrupted]")
			return nil
		}
		return err
	}
	st.history = res.Messages
	st.usage.Add(res.Usage)
	return nil
}

type setupCompleter struct{}

var setupSlashCommands = []string{"/help", "/check", "/models", "/agents", "/skills", "/clear", "/usage", "/exit"}

func (*setupCompleter) Do(line []rune, pos int) ([][]rune, int) {
	prefix := string(line[:pos])
	if !strings.HasPrefix(prefix, "/") || strings.ContainsRune(prefix, ' ') {
		return nil, 0
	}
	sorted := slices.Clone(setupSlashCommands)
	slices.Sort(sorted)
	var out [][]rune
	for _, cmd := range sorted {
		if strings.HasPrefix(cmd, prefix) {
			out = append(out, []rune(cmd[len(prefix):]))
		}
	}
	return out, len([]rune(prefix))
}
