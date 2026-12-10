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
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/tui"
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
	mu           sync.Mutex
	opts         Options
	rootDir      string
	model        *config.ModelConfig
	setupAgent   *config.AgentConfig
	setupReg     *config.Registry
	setupTools   *tools.Registry
	setupSkill   *config.SkillConfig
	systemPrompt string
	history      []llm.Message
	usage        llm.Usage
	approver     tools.Approver
	renderer     *ui.TerminalRenderer
	bootResult       *BootstrapResult
	savedModel       string
	savedEnvNote     string
	envShadowWarning string
}

// Run executes the complete `weft setup` lifecycle in opts.RootDir:
//  1. Ensure models/, agents/, skills/, mcp_servers/, channels/ exist; populate starter placeholders (excluding models/) if all are empty.
//  2. Always show the unified model selector (default models pinned first, plus "+ Configure a new model (models.dev wizard)").
//  3. Validate the weft directory and display all discovered issues before entering the Setup TUI/REPL.
//  4. Enter Setup TUI (full-screen Bubble Tea + Glamour on TTY; clean scanner REPL on non-TTY) directly on RootDir
//     with only the embedded weft-setup-guide skill loaded (supporting /fix and /check).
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
	if !opts.IsTTY {
		if len(boot.CreatedDirs) > 0 {
			fmt.Fprintf(opts.Stdout, "Initialized directories in %s: %s\n", rootDir, strings.Join(boot.CreatedDirs, ", "))
		}
		if boot.PopulatedPlaceholders && len(boot.CreatedFiles) > 0 {
			fmt.Fprintln(opts.Stdout, "Populated starter placeholders (models/ left empty for guided setup):")
			for _, f := range boot.CreatedFiles {
				fmt.Fprintf(opts.Stdout, "  + %s\n", f)
			}
		}
	}

	reg, err := config.Load(rootDir)
	if err != nil {
		return err
	}

	orderedModels := OrderedModelsForSetup(reg)
	choice, err := RunSetupModelSelector(ctx, rootDir, orderedModels, opts.IsTTY, opts.Stdin, opts.Stdout, opts.HTTPClient, opts.ModelsDevURL)
	if err != nil {
		if errors.Is(err, ErrSetupCancelled) {
			fmt.Fprintln(opts.Stdout, "Setup cancelled.")
			return nil
		}
		return err
	}

	var (
		activeModel      *config.ModelConfig
		cachedCat        = choice.Catalog
		savedModel       string
		savedEnvNote     string
		envShadowWarning string
	)
	if choice.NewDraft != nil {
		tuiEnvNote, plainEnvNote, shadowWarn := describeDraftEnvOutcome(rootDir, *choice.NewDraft)
		writtenPath, err := WriteModelDraft(rootDir, *choice.NewDraft)
		if err != nil {
			return err
		}
		savedModel = config.RelDisplayPath(rootDir, writtenPath)
		savedEnvNote = tuiEnvNote
		envShadowWarning = shadowWarn
		if !opts.IsTTY {
			fmt.Fprintf(opts.Stdout, "Saved model to %s\n", savedModel)
			if plainEnvNote != "" {
				fmt.Fprintln(opts.Stdout, plainEnvNote)
			}
			if shadowWarn != "" {
				fmt.Fprintf(opts.Stdout, "Warning: %s\n", shadowWarn)
			}
		}
		reg, err = config.Load(rootDir)
		if err != nil {
			return err
		}
		modelKey := strings.Trim(filepath.ToSlash(strings.TrimSuffix(strings.TrimSpace(choice.NewDraft.LocalName), ".md")), "/")
		if m, ok := reg.Models[modelKey]; ok {
			activeModel = m
		} else {
			activeModel, err = reg.ResolveModel(nil)
			if err != nil {
				return err
			}
		}
	} else {
		activeModel = choice.Existing
	}

	// Build isolated setup registry: load ONLY the embedded weft-setup-guide skill.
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

	st := &setupState{
		opts:             opts,
		rootDir:          rootDir,
		model:            activeModel,
		setupAgent:       setupAgent,
		setupReg:         setupReg,
		setupTools:       setupTools,
		setupSkill:       setupSkill,
		systemPrompt:     composeSetupSystemPrompt(rootDir, activeModel, setupSkill),
		approver:         approver,
		renderer:         ui.NewTerminalRenderer(opts.Stdout, opts.Stdout, true),
		bootResult:       boot,
		savedModel:       savedModel,
		savedEnvNote:     savedEnvNote,
		envShadowWarning: envShadowWarning,
	}
	st.opts.ApprovalMode = approvalMode

	if opts.IsTTY {
		return tui.Run(ctx, &setupTUIController{st: st})
	}

	st.printBanner(setupSkill)
	st.printPreREPLDiagnostics()
	return st.runScannerLoop(ctx)
}

func describeDraftEnvOutcome(rootDir string, draft ModelDraft) (tuiNote, plainNote, shadowWarn string) {
	envVar := strings.TrimSpace(draft.EnvVar)
	if envVar == "" {
		return "", "", ""
	}
	osVal, inOS := os.LookupEnv(envVar)
	dotMap, _ := dotenv.LoadFile(filepath.Join(rootDir, ".env"))
	dotVal, inDot := dotMap[envVar]

	if strings.TrimSpace(draft.APIKeyValue) != "" {
		if inDot {
			tuiNote = fmt.Sprintf("updated `%s` in `./.env`", envVar)
			plainNote = fmt.Sprintf("Updated %s in ./.env (mode 0600)", envVar)
		} else {
			tuiNote = fmt.Sprintf("saved `%s` to `./.env`", envVar)
			plainNote = fmt.Sprintf("Saved %s to ./.env (mode 0600)", envVar)
		}
		if inOS {
			shadowWarn = fmt.Sprintf("OS env %s is currently set and takes precedence over ./.env at runtime.", envVar)
		}
		return tuiNote, plainNote, shadowWarn
	}

	if inOS && strings.TrimSpace(osVal) != "" {
		return fmt.Sprintf("using existing `%s` from OS env", envVar),
			fmt.Sprintf("Using existing %s from OS environment", envVar),
			""
	}
	if !inOS && inDot && strings.TrimSpace(dotVal) != "" {
		return fmt.Sprintf("using existing `%s` from `./.env`", envVar),
			fmt.Sprintf("Using existing %s from ./.env", envVar),
			""
	}
	return "", "", ""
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
	fmt.Fprintln(st.opts.Stdout, "Type /help for commands (/check to validate, /fix to auto-resolve issues), Ctrl+D or /exit to quit.")
}

func (st *setupState) collectDiagnostics(reg *config.Registry) []config.Diagnostic {
	diags := reg.Validate()
	_, invalidPatterns, hasCatchAll := sandbox.ValidateBashEnvPass(st.rootDir)
	for _, pat := range invalidPatterns {
		diags = append(diags, config.Diagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("WEFT_BASH_ENV_PASS contains invalid glob pattern %q", pat),
		})
	}
	if hasCatchAll {
		diags = append(diags, config.Diagnostic{
			Severity: "warning",
			Message:  "WEFT_BASH_ENV_PASS contains catch-all pattern \"*\", which exposes non-reserved environment variables to bash subprocesses",
		})
	}
	return diags
}

func (st *setupState) printPreREPLDiagnostics() {
	reg, err := config.Load(st.rootDir)
	if err != nil {
		fmt.Fprintf(st.opts.Stderr, "Config check failed: %v\n\n", err)
		return
	}
	diags := st.collectDiagnostics(reg)
	if len(diags) == 0 {
		fmt.Fprintln(st.opts.Stdout, "Config check: OK (no issues found)")
		fmt.Fprintln(st.opts.Stdout)
		return
	}

	fmt.Fprintf(st.opts.Stdout, "\nConfig check found %d issue(s):\n", len(diags))
	for _, d := range diags {
		fmt.Fprintf(st.opts.Stdout, "  %s\n", d.RelativeString(st.rootDir))
	}
	fmt.Fprintln(st.opts.Stdout, "Tip: run `/fix` to send these issues into the conversation and resolve them with the assistant.")
	fmt.Fprintln(st.opts.Stdout)
}

func buildFixPrompt(rootDir string, diags []config.Diagnostic, extra string) string {
	var sb strings.Builder
	sb.WriteString("Please inspect and help fix the following configuration issues detected by `weft check` in this weft root directory:\n\n")
	for i, d := range diags {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, d.RelativeString(rootDir))
	}
	if extra != "" {
		sb.WriteString("\nAdditional user instructions:\n")
		sb.WriteString(extra)
		sb.WriteString("\n")
	}
	sb.WriteString("\nInspect the relevant files first, propose or apply clean fixes adhering to the weft specification, and explain what was resolved.")
	return sb.String()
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
		return st.handleSlashCommand(ctx, line)
	}
	return false, st.executeTurn(ctx, line)
}

func splitSetupSlashCommand(line string) (cmd, rest string) {
	trimmed := strings.TrimSpace(line)
	idx := strings.IndexAny(trimmed, " \t\r\n")
	if idx < 0 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(trimmed[:idx]), strings.TrimSpace(trimmed[idx+1:])
}

func renderSetupTable(w io.Writer, headers []string, rows [][]string) {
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
	writeRow := func(cells []string) {
		var sb strings.Builder
		for i := 0; i < len(headers); i++ {
			val := ""
			if i < len(cells) {
				val = cells[i]
			}
			sb.WriteString(val)
			if i+1 < len(headers) {
				if pad := widths[i] - lipgloss.Width(val); pad > 0 {
					sb.WriteString(strings.Repeat(" ", pad))
				}
				sb.WriteString("  ")
			}
		}
		fmt.Fprintln(w, sb.String())
	}
	writeRow(headers)
	for _, row := range rows {
		writeRow(row)
	}
}

func formatSetupChannelApproval(ch *config.ChannelConfig) string {
	dm := ch.EffectiveApproval(false)
	grp := ch.EffectiveApproval(true)
	if dm == grp {
		return dm
	}
	return dm + "/" + grp
}

func (st *setupState) handleSlashCommand(ctx context.Context, line string) (bool, error) {
	cmd, rest := splitSetupSlashCommand(line)

	switch cmd {
	case "/exit", "/quit", "/q":
		return true, nil
	case "/help", "/h":
		fmt.Fprint(st.opts.Stdout, `Setup Commands:
  /fix [note]  Inject current config check issues into conversation and ask assistant to help fix them
  /check       Validate all ./models, ./agents, ./skills, ./mcp_servers, ./channels, and env references
  /models      List current models in ./models/
  /agents      List current agents in ./agents/
  /skills      List current skills in ./skills/
  /mcp         List current MCP servers in ./mcp_servers/
  /channels    List current channels in ./channels/
  /clear       Clear current setup conversation history
  /usage       Show cumulative token usage for this setup session
  /exit        Exit setup mode
`)
		return false, nil
	case "/fix":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		diags := st.collectDiagnostics(reg)
		if len(diags) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No configuration issues found — everything passes validation.")
			return false, nil
		}
		fmt.Fprintf(st.opts.Stdout, "Sending %d configuration issue(s) to the setup assistant...\n", len(diags))
		return false, st.executeTurn(ctx, buildFixPrompt(st.rootDir, diags, rest))
	case "/check":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(st.opts.Stdout, "Root dir:   %s\n", reg.RootDir)
		fmt.Fprintf(st.opts.Stdout, "Discovered: %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %d channel(s)\n",
			len(reg.Models), len(reg.Agents), len(reg.Skills), len(reg.MCPServers), len(reg.Channels))
		diags := st.collectDiagnostics(reg)
		if len(diags) == 0 {
			fmt.Fprintln(st.opts.Stdout, "Status: OK (no errors or warnings)")
			return false, nil
		}
		for _, d := range diags {
			fmt.Fprintf(st.opts.Stdout, "  %s\n", d.RelativeString(st.rootDir))
		}
		fmt.Fprintln(st.opts.Stdout, "Tip: run `/fix` to let the assistant help resolve these issues.")
		return false, nil
	case "/models":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		ordered := OrderedModelsForSetup(reg)
		if len(ordered) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No models in ./models/.")
			return false, nil
		}
		rows := make([][]string, 0, len(ordered))
		for _, m := range ordered {
			label := m.Name
			if m.Default {
				label += "*"
			}
			rows = append(rows, []string{label, m.Provider, m.EffectiveModelID(), fmt.Sprintf("%v", m.Vision), m.MaskedAPIKey()})
		}
		renderSetupTable(st.opts.Stdout, []string{"NAME", "PROVIDER", "MODEL ID", "VISION", "API KEY"}, rows)
		return false, nil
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
		defModel, hasDefModel := reg.ExplicitDefaultModel()
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			ag := reg.Agents[n]
			label := ag.Name
			if ag.Name == defName {
				label += "*"
			}
			ms := ag.Model
			if ms == "" {
				if hasDefModel {
					ms = defModel.Name + " (default)"
				} else {
					ms = "(missing default model)"
				}
			}
			rows = append(rows, []string{label, ms, ag.Description})
		}
		renderSetupTable(st.opts.Stdout, []string{"NAME", "MODEL", "DESCRIPTION"}, rows)
		return false, nil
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
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			sk := reg.Skills[n]
			rows = append(rows, []string{sk.Name, fmt.Sprintf("%d", len(sk.Files)), sk.Description})
		}
		renderSetupTable(st.opts.Stdout, []string{"NAME", "FILES", "DESCRIPTION"}, rows)
		return false, nil
	case "/mcp":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		names := reg.MCPServerNames()
		if len(names) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No MCP servers in ./mcp_servers/.")
			return false, nil
		}
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			srv := reg.MCPServers[n]
			rows = append(rows, []string{srv.Name, srv.Transport, srv.EffectiveScope(), fmt.Sprintf("%v", srv.Enabled), srv.EffectiveApproval(), srv.TargetSummary()})
		}
		renderSetupTable(st.opts.Stdout, []string{"NAME", "TRANSPORT", "SCOPE", "ENABLED", "APPROVAL", "TARGET"}, rows)
		return false, nil
	case "/channels":
		reg, err := config.Load(st.rootDir)
		if err != nil {
			return false, err
		}
		names := reg.ChannelNames()
		if len(names) == 0 {
			fmt.Fprintln(st.opts.Stdout, "No channels in ./channels/.")
			return false, nil
		}
		defAgent := reg.DefaultAgentName()
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			ch := reg.Channels[n]
			agLabel := ch.EffectiveAgent()
			if agLabel == "" {
				if defAgent != "" {
					agLabel = defAgent + " (default)"
				} else {
					agLabel = "(default)"
				}
			}
			rows = append(rows, []string{ch.Name, ch.Type, fmt.Sprintf("%v", ch.Enabled), agLabel, formatSetupChannelApproval(ch), ch.TargetSummary()})
		}
		renderSetupTable(st.opts.Stdout, []string{"NAME", "TYPE", "ENABLED", "AGENT", "APPROVAL", "TARGET"}, rows)
		return false, nil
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
			st.systemPrompt = composeSetupSystemPrompt(st.rootDir, st.model, st.setupSkill)
		}
	}
}

func (st *setupState) executeTurn(ctx context.Context, text string) error {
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
		st.renderer.Reset()
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(st.opts.Stdout, "[Interrupted]")
			return nil
		}
		return err
	}
	st.history = res.Messages
	st.usage.Add(res.Usage)
	st.refreshActiveModel()
	return nil
}

// setupTUIController adapts setupState to the shared full-screen Bubble Tea TUI.
type setupTUIController struct {
	st *setupState
}

var setupSlashCommands = []tui.SlashCommand{
	{Name: "/fix", ArgsHint: "[note]", Description: "Send current config check issues to assistant to fix"},
	{Name: "/check", Description: "Validate ./models, ./agents, ./skills, ./mcp_servers, ./channels, and env vars"},
	{Name: "/models", Description: "List configured models in ./models/"},
	{Name: "/agents", Description: "List configured agents in ./agents/"},
	{Name: "/skills", Description: "List configured skills in ./skills/"},
	{Name: "/mcp", Description: "List configured MCP servers in ./mcp_servers/"},
	{Name: "/channels", Description: "List configured channels in ./channels/"},
	{Name: "/clear", Description: "Clear current setup conversation history"},
	{Name: "/usage", Description: "Show cumulative token usage for this setup session"},
	{Name: "/help", Description: "Show setup commands and keyboard shortcuts"},
	{Name: "/exit", Description: "Exit setup mode"},
}

func (c *setupTUIController) Status() tui.StatusSnapshot {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	return tui.StatusSnapshot{
		Mode:     "setup",
		Version:  c.st.opts.Version,
		User:     "setup",
		Location: c.st.rootDir,
		Agent:    "weft-setup",
		Model:    c.st.model.Name,
		Provider: c.st.model.Provider,
		ModelID:  c.st.model.EffectiveModelID(),
		Vision:   c.st.model.Vision,
		Thinking: c.st.model.Thinking.Label(),
		Usage:    c.st.usage,
	}
}

func (c *setupTUIController) Commands() []tui.SlashCommand {
	return setupSlashCommands
}

func (c *setupTUIController) CompleteArg(string, string) []string {
	return nil
}

func (c *setupTUIController) HistoryFile() string {
	return ""
}

func (c *setupTUIController) InitialBlocks() []tui.Block {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	var info strings.Builder
	fmt.Fprintf(&info, "- **Root**: `%s`\n", c.st.rootDir)
	fmt.Fprintf(&info, "- **Model**: `%s` (`%s` / `%s`, vision=`%v`)\n",
		c.st.model.Name, c.st.model.Provider, c.st.model.EffectiveModelID(), c.st.model.Vision)
	fmt.Fprintf(&info, "- **Loaded Skill**: `%s` (built-in specification guide; workspace skills disabled)\n", c.st.setupSkill.Name)
	if c.st.bootResult != nil && c.st.bootResult.PopulatedPlaceholders && len(c.st.bootResult.CreatedFiles) > 0 {
		fmt.Fprintf(&info, "- **Initialized Placeholders**: `%s`\n", strings.Join(c.st.bootResult.CreatedFiles, "`, `"))
	}
	if c.st.savedModel != "" {
		fmt.Fprintf(&info, "- **Created Model**: `%s`", c.st.savedModel)
		if c.st.savedEnvNote != "" {
			fmt.Fprintf(&info, " (%s)", c.st.savedEnvNote)
		}
		info.WriteString("\n")
	}

	blocks := []tui.Block{
		{
			Kind:  tui.BlockSystem,
			Title: "weft Setup Workspace",
			Body:  strings.TrimSpace(info.String()),
			Done:  true,
		},
	}
	if c.st.envShadowWarning != "" {
		blocks = append(blocks, tui.Block{
			Kind:    tui.BlockNotice,
			IsError: true,
			Body:    c.st.envShadowWarning,
		})
	}

	if reg, err := config.Load(c.st.rootDir); err != nil {
		blocks = append(blocks, tui.Block{
			Kind:    tui.BlockNotice,
			IsError: true,
			Body:    fmt.Sprintf("Config check failed: %v", err),
		})
	} else {
		diags := c.st.collectDiagnostics(reg)
		if len(diags) == 0 {
			blocks = append(blocks, tui.Block{
				Kind:      tui.BlockNotice,
				IsSuccess: true,
				Body:      "Config check: OK (no issues found). Ask anything to configure your weft directory.",
			})
		} else {
			blocks = append(blocks, buildDiagBlock(c.st.rootDir, diags))
		}
	}
	return blocks
}

func buildDiagBlock(rootDir string, diags []config.Diagnostic) tui.Block {
	items := make([]tui.DiagItem, 0, len(diags))
	for _, d := range diags {
		loc := ""
		if d.File != "" {
			loc = config.RelDisplayPath(rootDir, d.File)
		}
		items = append(items, tui.DiagItem{
			Severity: d.Severity,
			Location: loc,
			Message:  d.Message,
		})
	}
	return tui.Block{
		Kind:  tui.BlockDiagnostics,
		Title: fmt.Sprintf("Config Check · %d Issue(s) Detected", len(diags)),
		Diags: items,
		Body:  "Type `/fix` to send these issues to the setup assistant for quick resolution.",
		Done:  true,
	}
}

func (c *setupTUIController) HandleCommand(_ context.Context, line string) tui.CommandResult {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()

	cmd, rest := splitSetupSlashCommand(line)

	switch cmd {
	case "/exit", "/quit", "/q":
		return tui.CommandResult{Quit: true}
	case "/help", "/h":
		var sb strings.Builder
		sb.WriteString("| Command | Description |\n| --- | --- |\n")
		for _, sc := range setupSlashCommands {
			name := sc.Name
			if sc.ArgsHint != "" {
				name += " " + sc.ArgsHint
			}
			fmt.Fprintf(&sb, "| `%s` | %s |\n", name, sc.Description)
		}
		sb.WriteString("\n**Shortcuts**: `Enter` send · `Shift+Enter` / `Ctrl+J` / `Alt+Enter` newline · `Ctrl+T` toggle thinking · `PgUp/PgDn` or mouse wheel scroll · `Ctrl+L` jump to bottom · `Esc`/`Ctrl+C` interrupt · `Ctrl+D` quit")
		return tui.CommandResult{Output: sb.String()}

	case "/fix":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		diags := c.st.collectDiagnostics(reg)
		if len(diags) == 0 {
			return tui.CommandResult{Output: "No configuration issues found — everything passes validation."}
		}
		display := fmt.Sprintf("/fix (%d issue(s))", len(diags))
		if rest != "" {
			display += " — " + rest
		}
		return tui.CommandResult{
			TriggerTurn:   buildFixPrompt(c.st.rootDir, diags, rest),
			DisplayPrompt: display,
		}

	case "/check":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		diags := c.st.collectDiagnostics(reg)
		summary := fmt.Sprintf("Discovered %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %d channel(s).",
			len(reg.Models), len(reg.Agents), len(reg.Skills), len(reg.MCPServers), len(reg.Channels))
		if len(diags) == 0 {
			return tui.CommandResult{
				Output:    summary + " Config check: OK (no errors or warnings).",
				IsSuccess: true,
			}
		}
		return tui.CommandResult{
			Output: summary,
			Blocks: []tui.Block{buildDiagBlock(c.st.rootDir, diags)},
		}

	case "/models":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		ordered := OrderedModelsForSetup(reg)
		if len(ordered) == 0 {
			return tui.CommandResult{Output: "No models in `./models/`."}
		}
		var sb strings.Builder
		sb.WriteString("| Name | Provider | Model ID | Vision | API Key |\n| --- | --- | --- | --- | --- |\n")
		for _, m := range ordered {
			name := m.Name
			if m.Default {
				name += " *"
			}
			fmt.Fprintf(&sb, "| %s | %s | %s | %v | %s |\n",
				escapeSetupMDCodeCell(name), escapeSetupMDCell(m.Provider), escapeSetupMDCodeCell(m.EffectiveModelID()), m.Vision, escapeSetupMDCodeCell(m.MaskedAPIKey()))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/agents":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		names := reg.AgentNames()
		if len(names) == 0 {
			return tui.CommandResult{Output: "No agents in `./agents/`."}
		}
		defName := reg.DefaultAgentName()
		defModel, hasDefModel := reg.ExplicitDefaultModel()
		var sb strings.Builder
		sb.WriteString("| Name | Model | Description |\n| --- | --- | --- |\n")
		for _, n := range names {
			ag := reg.Agents[n]
			name := ag.Name
			if ag.Name == defName {
				name += " *"
			}
			ms := ag.Model
			if ms == "" {
				if hasDefModel {
					ms = defModel.Name + " (default)"
				} else {
					ms = "*(missing default model)*"
				}
			}
			fmt.Fprintf(&sb, "| %s | %s | %s |\n", escapeSetupMDCodeCell(name), escapeSetupMDCell(ms), escapeSetupMDCell(ag.Description))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/skills":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		names := reg.SkillNames()
		if len(names) == 0 {
			return tui.CommandResult{Output: "No skills in `./skills/`."}
		}
		var sb strings.Builder
		sb.WriteString("| Name | Files | Description |\n| --- | --- | --- |\n")
		for _, n := range names {
			sk := reg.Skills[n]
			fmt.Fprintf(&sb, "| %s | %d | %s |\n", escapeSetupMDCodeCell(sk.Name), len(sk.Files), escapeSetupMDCell(sk.Description))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/mcp":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		names := reg.MCPServerNames()
		if len(names) == 0 {
			return tui.CommandResult{Output: "No MCP servers in `./mcp_servers/`."}
		}
		var sb strings.Builder
		sb.WriteString("| Name | Transport | Scope | Enabled | Approval | Target |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, n := range names {
			srv := reg.MCPServers[n]
			fmt.Fprintf(&sb, "| %s | `%s` | `%s` | `%v` | `%s` | %s |\n",
				escapeSetupMDCodeCell(srv.Name), srv.Transport, srv.EffectiveScope(), srv.Enabled, srv.EffectiveApproval(), escapeSetupMDCodeCell(srv.TargetSummary()))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/channels":
		reg, err := config.Load(c.st.rootDir)
		if err != nil {
			return tui.CommandResult{Output: err.Error(), IsError: true}
		}
		names := reg.ChannelNames()
		if len(names) == 0 {
			return tui.CommandResult{Output: "No channels in `./channels/`."}
		}
		defAgent := reg.DefaultAgentName()
		var sb strings.Builder
		sb.WriteString("| Name | Type | Enabled | Agent | Approval | Target |\n| --- | --- | --- | --- | --- | --- |\n")
		for _, n := range names {
			ch := reg.Channels[n]
			agLabel := ch.EffectiveAgent()
			if agLabel == "" {
				if defAgent != "" {
					agLabel = defAgent + " (default)"
				} else {
					agLabel = "(default)"
				}
			}
			fmt.Fprintf(&sb, "| %s | `%s` | `%v` | %s | `%s` | %s |\n",
				escapeSetupMDCodeCell(ch.Name), ch.Type, ch.Enabled, escapeSetupMDCodeCell(agLabel), formatSetupChannelApproval(ch), escapeSetupMDCodeCell(ch.TargetSummary()))
		}
		return tui.CommandResult{Output: sb.String()}

	case "/clear":
		c.st.history = nil
		return tui.CommandResult{
			ClearHistory: true,
			Output:       "Cleared setup conversation history.",
		}

	case "/usage":
		u := c.st.usage
		return tui.CommandResult{
			Output: fmt.Sprintf("Setup session usage: **in**=%d · **out**=%d · **thinking**=%d · **cache_read**=%d · **cache_write**=%d",
				u.InputTokens, u.OutputTokens, u.ThinkingTokens, u.CacheReadTokens, u.CacheWriteTokens),
		}

	default:
		return tui.CommandResult{Output: fmt.Sprintf("Unknown command %q (type `/help`)", cmd), IsError: true}
	}
}

func (c *setupTUIController) RunTurn(ctx context.Context, text string, obs agent.Observer, approver tools.Approver) error {
	c.st.mu.Lock()
	c.st.refreshActiveModel()
	req := agent.EphemeralTurnRequest{
		User:                 "setup",
		WorkDir:              c.st.rootDir,
		Agent:                c.st.setupAgent,
		Model:                c.st.model,
		SystemPromptOverride: c.st.systemPrompt,
		History:              append([]llm.Message(nil), c.st.history...),
		UserParts:            []llm.ContentPart{llm.TextPart(text)},
	}
	runner := &agent.Runner{
		Registry:     c.st.setupReg,
		Tools:        c.st.setupTools,
		HTTPClient:   c.st.opts.HTTPClient,
		Approver:     approver,
		ApprovalMode: c.st.opts.ApprovalMode,
		Observer:     obs,
	}
	c.st.mu.Unlock()

	res, err := runner.RunEphemeralTurn(ctx, req)
	if err != nil {
		return err
	}

	c.st.mu.Lock()
	c.st.history = res.Messages
	c.st.usage.Add(res.Usage)
	c.st.refreshActiveModel()
	c.st.mu.Unlock()
	return nil
}

func escapeSetupMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func escapeSetupMDCodeCell(s string) string {
	s = escapeSetupMDCell(s)
	if s == "" {
		return ""
	}
	maxRun, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") || strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}
