package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/channel/dingtalk"
	"github.com/yankeguo/weft/internal/channel/feishu"
	"github.com/yankeguo/weft/internal/channel/httpchan"
	"github.com/yankeguo/weft/internal/channel/wecom"
	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/dotenv"
	"github.com/yankeguo/weft/internal/llm"
	"github.com/yankeguo/weft/internal/mcp"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/setup"
	"github.com/yankeguo/weft/internal/tools"
	"github.com/yankeguo/weft/internal/tui"
	"github.com/yankeguo/weft/internal/ui"
)

func (a *App) cmdSetup(ctx context.Context) error {
	rootDir, err := a.resolveRootDir()
	if err != nil {
		return err
	}
	interactive := a.isInteractiveTTY()
	approvalMode := tools.ApprovalAsk
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("WEFT_APPROVAL"))); raw != "" {
		switch tools.ApprovalMode(raw) {
		case tools.ApprovalAsk, tools.ApprovalAuto, tools.ApprovalReadOnly:
			approvalMode = tools.ApprovalMode(raw)
		default:
			return fmt.Errorf("invalid WEFT_APPROVAL %q (expected ask|auto|readonly)", raw)
		}
	} else if !interactive {
		approvalMode = tools.ApprovalReadOnly
	}
	return setup.Run(ctx, setup.Options{
		RootDir:      rootDir,
		Stdin:        a.Stdin,
		Stdout:       a.Stdout,
		Stderr:       a.Stderr,
		IsTTY:        interactive,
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
		fmt.Fprintln(a.Stderr, "Usage: weft check [flags]\n\nValidate ./models, ./agents, ./skills, ./mcp_servers, ./channels, and environment variable references.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q for `weft check`", fs.Arg(0))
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
	userDir := filepath.Join(session.UsersRoot(reg.RootDir), base.User)
	userEnv, userEnvErr := session.LoadUserEnv(userDir)

	color := a.useStdoutColor()
	var styles cliPalette
	if color {
		styles = newCLIPalette(a.hasDarkBackground())
	}
	fmt.Fprintf(a.Stdout, "Root dir:    %s\n", reg.RootDir)
	fmt.Fprintf(a.Stdout, "User:        %s (workspace: %s)\n", base.User, filepath.Join(userDir, "workspace"))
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
	if userEnvErr == nil {
		summary := summarizeUserEnv(reg, nil, userEnv)
		if summary.declaredTotal > 0 || summary.extraSet > 0 {
			var detail string
			if summary.declaredTotal > 0 {
				detail = fmt.Sprintf("%d/%d declared var(s) set for %s", summary.declaredSet, summary.declaredTotal, base.User)
				if len(summary.missingRequired) > 0 {
					detail += fmt.Sprintf(" (missing required: %s; run `weft env list`)", strings.Join(summary.missingRequired, ", "))
				} else if summary.declaredSet < summary.declaredTotal {
					detail += fmt.Sprintf(" (%d optional unset)", summary.declaredTotal-summary.declaredSet)
				}
				if summary.extraSet > 0 {
					detail += fmt.Sprintf(" + %d extra", summary.extraSet)
				}
			} else {
				detail = fmt.Sprintf("%d configured var(s) for %s", summary.extraSet, base.User)
			}
			fmt.Fprintf(a.Stdout, "User env:    %s\n", detail)
		}
	}
	enabledChannels := 0
	for _, ch := range reg.Channels {
		if ch != nil && ch.Enabled {
			enabledChannels++
		}
	}
	chCountLabel := fmt.Sprintf("%d channel(s)", len(reg.Channels))
	if len(reg.Channels) > 0 && enabledChannels < len(reg.Channels) {
		chCountLabel = fmt.Sprintf("%d channel(s) (%d enabled)", len(reg.Channels), enabledChannels)
	}
	fmt.Fprintf(a.Stdout, "Discovered:  %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %s\n",
		len(reg.Models), len(reg.Agents), len(reg.Skills), len(reg.MCPServers), chCountLabel)

	diags := reg.Validate()
	if userEnvErr != nil {
		diags = append(diags, config.Diagnostic{
			Severity: "error",
			File:     session.UserEnvPath(userDir),
			Message:  fmt.Sprintf("user env file for %q is invalid: %v", base.User, userEnvErr),
		})
	}
	if len(reg.Channels) > 0 && enabledChannels == 0 {
		diags = append(diags, config.Diagnostic{
			Severity: "warning",
			Message:  fmt.Sprintf("all %d channel(s) in ./channels/ have enabled: false (`weft serve` requires at least one enabled channel or --channel <name>)", len(reg.Channels)),
		})
	}
	if listenEnv := strings.TrimSpace(os.Getenv("WEFT_LISTEN")); listenEnv != "" {
		if lerr := validateListenAddr(listenEnv); lerr != nil {
			diags = append(diags, config.Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("invalid WEFT_LISTEN %q: %v", listenEnv, lerr),
			})
		}
	}
	if isoMode == sandbox.ModeStrict && !isoStatus.UIDActive {
		diags = append(diags, config.Diagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("strict isolation requested but unavailable: %s", isoStatus.Reason),
		})
	}
	if isoStatus.LookupErr != "" {
		diags = append(diags, config.Diagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("uidmap check failed: %s", isoStatus.LookupErr),
		})
	}
	if rawApproval := strings.TrimSpace(os.Getenv("WEFT_APPROVAL")); rawApproval != "" {
		if _, aerr := (&commonFlags{Approval: rawApproval}).effectiveApproval(tools.ApprovalAsk); aerr != nil {
			diags = append(diags, config.Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("invalid WEFT_APPROVAL: %v", aerr),
			})
		}
	}
	if _, invalidPats, hasCatchAll := sandbox.ValidateBashEnvPass(reg.RootDir); len(invalidPats) > 0 || hasCatchAll {
		for _, pat := range invalidPats {
			diags = append(diags, config.Diagnostic{
				Severity: "error",
				Message:  fmt.Sprintf("%s contains invalid glob pattern %q", sandbox.EnvBashPass, pat),
			})
		}
		if hasCatchAll {
			diags = append(diags, config.Diagnostic{
				Severity: "warning",
				Message:  fmt.Sprintf("%s contains catch-all pattern \"*\"; this may expose LLM API keys to user bash commands", sandbox.EnvBashPass),
			})
		}
	}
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

func (a *App) cmdModels(_ commonFlags, args []string) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft models [list | show <name>]\n\nList configured models in ./models/ or inspect a single model.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("models "+action, fs.Args()[1:], nil, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}

	switch action {
	case "list":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft models list`", posArgs[0])
		}
	case "show":
		if len(posArgs) != 1 {
			return errors.New("usage: weft models show <name>")
		}
		name := posArgs[0]
		m, ok := reg.Models[name]
		if !ok {
			return fmt.Errorf("model %q not found", name)
		}
		a.printModelDetail(m)
		return nil
	default:
		return fmt.Errorf("unknown models action %q (expected list|show <name>)", action)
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
	fmt.Fprintf(a.Stdout, "URL:            %s\n", config.RedactURL(m.EffectiveURL()))
	fmt.Fprintf(a.Stdout, "Model ID:       %s\n", m.EffectiveModelID())
	fmt.Fprintf(a.Stdout, "API Key:        %s\n", m.MaskedAPIKey())
	fmt.Fprintf(a.Stdout, "Capabilities:   vision=%v tools=%v streaming=%v\n", m.Vision, m.Tools, m.Streaming)
	fmt.Fprintf(a.Stdout, "Limits:         context_window=%d max_tokens=%d timeout=%s\n", m.ContextWindow, m.MaxTokens, m.EffectiveTimeout())
	fmt.Fprintf(a.Stdout, "Thinking:       enabled=%v effort=%q budget_tokens=%d include_thoughts=%v\n",
		m.Thinking.Enabled, m.Thinking.Effort, m.Thinking.BudgetTokens, m.Thinking.ShouldIncludeThoughts())
	if m.Temperature != nil || m.TopP != nil || len(m.Stop) > 0 {
		var sampling []string
		if m.Temperature != nil {
			sampling = append(sampling, fmt.Sprintf("temperature=%g", *m.Temperature))
		}
		if m.TopP != nil {
			sampling = append(sampling, fmt.Sprintf("top_p=%g", *m.TopP))
		}
		if len(m.Stop) > 0 {
			sampling = append(sampling, fmt.Sprintf("stop=%v", m.Stop))
		}
		fmt.Fprintf(a.Stdout, "Sampling:       %s\n", strings.Join(sampling, " "))
	}
	if len(m.Headers) > 0 {
		keys := make([]string, 0, len(m.Headers))
		for k := range m.Headers {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintln(a.Stdout, "Headers:")
		for _, k := range keys {
			fmt.Fprintf(a.Stdout, "  %s: %s\n", k, maskSensitiveKV(k, m.RawHeaders[k], m.Headers[k], m.MissingEnvVars))
		}
	}
	if len(m.MissingEnvVars) > 0 {
		fmt.Fprintf(a.Stdout, "Missing Env:    %s\n", strings.Join(m.MissingEnvVars, ", "))
	}
	if m.SystemPrompt != "" {
		fmt.Fprintf(a.Stdout, "\nModel Prompt Addendum:\n%s\n", m.SystemPrompt)
	}
}

func (a *App) cmdAgents(_ commonFlags, args []string) error {
	fs := flag.NewFlagSet("agents", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft agents [list | show <name>]\n\nList configured agents in ./agents/ or inspect a single agent.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("agents "+action, fs.Args()[1:], nil, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	switch action {
	case "list":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft agents list`", posArgs[0])
		}
	case "show":
		if len(posArgs) != 1 {
			return errors.New("usage: weft agents show <name>")
		}
		ag, ok := reg.Agents[posArgs[0]]
		if !ok {
			return fmt.Errorf("agent %q not found", posArgs[0])
		}
		modelDisplay := ag.Model
		if modelDisplay == "" {
			if def := reg.DefaultModelName(); def != "" {
				modelDisplay = def + " (inherits default)"
			} else {
				modelDisplay = "(inherits default)"
			}
		}
		fmt.Fprintf(a.Stdout, "Name:        %s\n", ag.Name)
		fmt.Fprintf(a.Stdout, "Default:     %v\n", ag.Default)
		fmt.Fprintf(a.Stdout, "Source:      %s\n", ag.SourcePath)
		fmt.Fprintf(a.Stdout, "Description: %s\n", ag.Description)
		fmt.Fprintf(a.Stdout, "Model:       %s\n", modelDisplay)
		if ag.Thinking != nil && ag.Thinking.Explicit {
			fmt.Fprintf(a.Stdout, "Thinking:    %s\n", ag.Thinking.Label())
		}
		if ag.Temperature != nil {
			fmt.Fprintf(a.Stdout, "Temperature: %g\n", *ag.Temperature)
		}
		fmt.Fprintf(a.Stdout, "Max Turns:   %d\n", ag.EffectiveMaxTurns())
		fmt.Fprintf(a.Stdout, "Tools:       %v (disallowed: %v)\n", ag.Tools, ag.DisallowedTools)
		fmt.Fprintf(a.Stdout, "Skills:      %v\n", ag.Skills)
		fmt.Fprintf(a.Stdout, "MCP Servers: %s\n", formatMCPServersField(ag.MCPServers))
		fmt.Fprintf(a.Stdout, "Subagents:   %v\n", ag.Subagents)
		if len(ag.ApprovalUsers) > 0 {
			fmt.Fprintf(a.Stdout, "Approvers:   %v\n", ag.ApprovalUsers)
		} else if len(ag.RawApprovalUsers) > 0 {
			fmt.Fprintf(a.Stdout, "Approvers:   (unresolved — fail-closed: %v)\n", ag.RawApprovalUsers)
		}
		if ag.SystemPrompt != "" {
			fmt.Fprintf(a.Stdout, "\nPrompt:\n%s\n", ag.SystemPrompt)
		}
		return nil
	default:
		return fmt.Errorf("unknown agents action %q (expected list|show <name>)", action)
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

func (a *App) cmdSkills(_ commonFlags, args []string) error {
	fs := flag.NewFlagSet("skills", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft skills [list | show <name>]\n\nList configured skills in ./skills/ or inspect a single skill.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("skills "+action, fs.Args()[1:], nil, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	switch action {
	case "list":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft skills list`", posArgs[0])
		}
	case "show":
		if len(posArgs) != 1 {
			return errors.New("usage: weft skills show <name>")
		}
		sk, ok := reg.Skills[posArgs[0]]
		if !ok {
			return fmt.Errorf("skill %q not found", posArgs[0])
		}
		fmt.Fprintf(a.Stdout, "Name:        %s\n", sk.Name)
		fmt.Fprintf(a.Stdout, "Description: %s\n", sk.Description)
		fmt.Fprintf(a.Stdout, "Directory:   %s\n", sk.BaseDir)
		if len(sk.Files) > 0 {
			fmt.Fprintf(a.Stdout, "Files:       %s\n", strings.Join(sk.Files, ", "))
		}
		if len(sk.UserEnv) > 0 {
			fmt.Fprintln(a.Stdout, "User Env:")
			for _, spec := range sk.UserEnv {
				attrs := formatUserEnvSpecAttrs(spec)
				if spec.Hint != "" {
					fmt.Fprintf(a.Stdout, "  %s (%s): %s\n", spec.Name, attrs, spec.Hint)
				} else {
					fmt.Fprintf(a.Stdout, "  %s (%s)\n", spec.Name, attrs)
				}
			}
		}
		fmt.Fprintf(a.Stdout, "\n%s\n", sk.Body)
		return nil
	default:
		return fmt.Errorf("unknown skills action %q (expected list|show <name>)", action)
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

func (a *App) cmdMCP(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft mcp [flags] [list | show <name> | tools <name>]\n\nList configured MCP servers in ./mcp_servers/, inspect a server definition, or connect and list its remote tools.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("mcp "+action, fs.Args()[1:], base.bindBase, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}

	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}

	switch action {
	case "list":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft mcp list`", posArgs[0])
		}
		names := reg.MCPServerNames()
		if len(names) == 0 {
			fmt.Fprintln(a.Stdout, "No MCP servers found in ./mcp_servers/. Add ./mcp_servers/<name>.md to configure one.")
			return nil
		}
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			srv := reg.MCPServers[n]
			rows = append(rows, []string{
				srv.Name,
				srv.Transport,
				srv.EffectiveScope(),
				fmt.Sprintf("%v", srv.Enabled),
				srv.EffectiveApproval(),
				srv.TargetSummary(),
				config.RelDisplayPath(reg.RootDir, srv.SourcePath),
			})
		}
		a.renderCLITable([]string{"NAME", "TRANSPORT", "SCOPE", "ENABLED", "APPROVAL", "TARGET", "SOURCE"}, rows)
		return nil

	case "show":
		if len(posArgs) != 1 {
			return errors.New("usage: weft mcp show <name>")
		}
		srv, ok := reg.MCPServers[posArgs[0]]
		if !ok {
			return fmt.Errorf("mcp server %q not found", posArgs[0])
		}
		a.printMCPServerDetail(srv)
		return nil

	case "tools", "test", "inspect":
		if len(posArgs) != 1 {
			return fmt.Errorf("usage: weft mcp %s <name>", action)
		}
		srv, ok := reg.MCPServers[posArgs[0]]
		if !ok {
			return fmt.Errorf("mcp server %q not found", posArgs[0])
		}
		if !srv.Enabled {
			fmt.Fprintf(a.Stderr, "Note: MCP server %q has enabled: false; connecting for inspection only.\n", srv.Name)
		}
		var (
			iso     *sandbox.UserIsolation
			workDir string
		)
		uctx, err := session.ResolveUserContext(reg.RootDir, base.User)
		if err != nil {
			return err
		}
		userEnv, err := session.LoadUserEnv(uctx.UserDir)
		if err != nil {
			return err
		}
		if srv.Transport == config.MCPTransportStdio {
			isoMode, err := base.effectiveIsolation()
			if err != nil {
				return err
			}
			iso, err = sandbox.PrepareUser(reg.RootDir, uctx, isoMode)
			if err != nil {
				return err
			}
			workDir = uctx.WorkspaceDir
		}

		runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stopSig()

		client, err := mcp.ConnectOne(runCtx, srv, mcp.ConnectOptions{
			HTTPClient:      a.HTTPClient,
			Isolation:       iso,
			WorkDir:         workDir,
			ClientName:      "weft",
			ClientVer:       a.version(),
			UserEnv:         userEnv,
			SystemEnvLookup: reg.EnvLookup(),
		})
		if err != nil {
			return err
		}
		defer client.Close()

		initRes := client.InitResult()
		fmt.Fprintf(a.Stdout, "Server:       %s (%s)\n", srv.Name, srv.Transport)
		if initRes.ServerInfo.Name != "" {
			fmt.Fprintf(a.Stdout, "Server Info:  %s %s\n", initRes.ServerInfo.Name, initRes.ServerInfo.Version)
		}
		if initRes.ProtocolVersion != "" {
			fmt.Fprintf(a.Stdout, "Protocol:     %s\n", initRes.ProtocolVersion)
		}
		if initRes.Instructions != "" {
			fmt.Fprintf(a.Stdout, "Instructions: %s\n", initRes.Instructions)
		}

		toolSpecs := client.Tools()
		if len(toolSpecs) == 0 {
			fmt.Fprintln(a.Stdout, "No tools exposed by this MCP server (after applying tool filters).")
			return nil
		}
		rows := make([][]string, 0, len(toolSpecs))
		for _, spec := range toolSpecs {
			rt := mcp.NewRemoteTool(client, spec)
			desc := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(spec.Description), "\r\n", " "), "\n", " ")
			desc = strings.ReplaceAll(desc, "\r", " ")
			desc = truncateRunes(desc, 80)
			rows = append(rows, []string{
				rt.Name(),
				spec.Name,
				fmt.Sprintf("%v", rt.Mutating()),
				desc,
			})
		}
		fmt.Fprintln(a.Stdout)
		a.renderCLITable([]string{"EXPOSED NAME", "REMOTE NAME", "MUTATING", "DESCRIPTION"}, rows)
		return nil

	default:
		return fmt.Errorf("unknown mcp action %q (expected list|show|tools)", action)
	}
}

func (a *App) printMCPServerDetail(srv *config.MCPServerConfig) {
	fmt.Fprintf(a.Stdout, "Name:        %s\n", srv.Name)
	fmt.Fprintf(a.Stdout, "Enabled:     %v\n", srv.Enabled)
	fmt.Fprintf(a.Stdout, "Transport:   %s\n", srv.Transport)
	fmt.Fprintf(a.Stdout, "Source:      %s\n", srv.SourcePath)
	if srv.Description != "" {
		fmt.Fprintf(a.Stdout, "Description: %s\n", srv.Description)
	}
	fmt.Fprintf(a.Stdout, "Approval:    %s\n", srv.EffectiveApproval())
	fmt.Fprintf(a.Stdout, "Scope:       %s\n", srv.EffectiveScope())
	fmt.Fprintf(a.Stdout, "Timeout:     %s\n", srv.EffectiveTimeout())
	switch srv.Transport {
	case config.MCPTransportStdio:
		cmdDisplay := redactTemplateDefaults(srv.DisplayCommand())
		if srv.HasUserEnvPlaceholder(srv.RawCommand) {
			cmdDisplay += " (per-user)"
		}
		fmt.Fprintf(a.Stdout, "Command:     %s\n", cmdDisplay)
		if args := srv.DisplayArgs(); len(args) > 0 {
			safeArgs := make([]string, len(args))
			for i, arg := range args {
				safeArgs[i] = redactTemplateDefaults(arg)
			}
			fmt.Fprintf(a.Stdout, "Args:        %v\n", safeArgs)
		}
		if srv.RawWorkDir != "" && srv.HasUserEnvPlaceholder(srv.RawWorkDir) {
			fmt.Fprintf(a.Stdout, "WorkDir:     %s (per-user)\n", redactTemplateDefaults(srv.RawWorkDir))
		} else if srv.WorkDir != "" {
			fmt.Fprintf(a.Stdout, "WorkDir:     %s\n", srv.WorkDir)
		} else if srv.RawWorkDir != "" {
			fmt.Fprintf(a.Stdout, "WorkDir:     %s\n", redactTemplateDefaults(srv.RawWorkDir))
		}
		if len(srv.Env) > 0 {
			keys := make([]string, 0, len(srv.Env))
			for k := range srv.Env {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			fmt.Fprintln(a.Stdout, "Env:")
			for _, k := range keys {
				fmt.Fprintf(a.Stdout, "  %s = %s\n", k, maskMCPKV(srv, k, srv.RawEnv[k], srv.Env[k]))
			}
		}
	default:
		fmt.Fprintf(a.Stdout, "URL:         %s\n", redactTemplateDefaults(srv.DisplayURL()))
		if len(srv.Headers) > 0 {
			keys := make([]string, 0, len(srv.Headers))
			for k := range srv.Headers {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			fmt.Fprintln(a.Stdout, "Headers:")
			for _, k := range keys {
				fmt.Fprintf(a.Stdout, "  %s: %s\n", k, maskMCPKV(srv, k, srv.RawHeaders[k], srv.Headers[k]))
			}
		}
	}
	if len(srv.UserEnv) > 0 {
		fmt.Fprintln(a.Stdout, "User Env:")
		for _, spec := range srv.UserEnv {
			attrs := formatUserEnvSpecAttrs(spec)
			if spec.Hint != "" {
				fmt.Fprintf(a.Stdout, "  %s (%s): %s\n", spec.Name, attrs, spec.Hint)
			} else {
				fmt.Fprintf(a.Stdout, "  %s (%s)\n", spec.Name, attrs)
			}
		}
	}
	if len(srv.Tools) > 0 || len(srv.DisallowedTools) > 0 {
		fmt.Fprintf(a.Stdout, "Tools:       %v (disallowed: %v)\n", srv.Tools, srv.DisallowedTools)
	}
	if len(srv.MissingEnvVars) > 0 {
		fmt.Fprintf(a.Stdout, "Missing Env: %s\n", strings.Join(srv.MissingEnvVars, ", "))
	}
	if srv.Instructions != "" {
		fmt.Fprintf(a.Stdout, "\nInstructions:\n%s\n", srv.Instructions)
	}
}

func maskMCPKV(srv *config.MCPServerConfig, key, raw, expanded string) string {
	if srv != nil && srv.HasUserEnvPlaceholder(raw) {
		return redactTemplateDefaults(raw) + " (per-user)"
	}
	var missing []string
	if srv != nil {
		missing = srv.MissingEnvVars
	}
	return maskSensitiveKV(key, raw, expanded, missing)
}

func (a *App) cmdEnv(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindUser(fs)
	var fromStdin bool
	fs.BoolVar(&fromStdin, "stdin", false, "Read variable value from stdin (for `set`, avoids shell history exposure)")
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft env [flags] [list | status | set <KEY> [VALUE] | unset <KEY>]\n\nList, save, or remove per-user environment variables stored in ./data/users/<user>/env.json.\nFor `set`, omit VALUE on a TTY for a hidden prompt, or pipe via stdin / pass --stdin.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = strings.ToLower(fs.Arg(0))
		rem := fs.Args()[1:]
		var (
			helped bool
			err    error
		)
		if action == "set" {
			posArgs, helped, err = a.parseEnvSetArgs(rem, &base, &fromStdin, fs.Usage)
		} else {
			posArgs, helped, err = a.parseActionArgs("env "+action, rem, func(subFS *flag.FlagSet) {
				base.bindUser(subFS)
				subFS.BoolVar(&fromStdin, "stdin", fromStdin, "Read variable value from stdin (for `set`)")
			}, fs.Usage)
		}
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}

	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	if strings.TrimSpace(base.User) == "" {
		base.User = session.DefaultUser
	}
	if err := session.ValidateUser(base.User); err != nil {
		return err
	}
	userDir := filepath.Join(session.UsersRoot(reg.RootDir), base.User)

	switch action {
	case "list", "status":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft env %s`", posArgs[0], action)
		}
		userEnv, err := session.LoadUserEnv(userDir)
		if err != nil {
			return err
		}
		a.renderUserEnvTable(reg, nil, userEnv, base.User, true)
		return nil

	case "set":
		if len(posArgs) == 0 {
			return errors.New("usage: weft env set <KEY> [VALUE] (or --stdin)")
		}
		var key, val string
		switch {
		case fromStdin:
			if len(posArgs) > 1 || strings.ContainsRune(posArgs[0], '=') {
				return errors.New("cannot specify both a value argument and --stdin (usage: weft env set <KEY> --stdin)")
			}
			key = strings.TrimSpace(posArgs[0])
			if err := validateCLIUserEnvKey(key); err != nil {
				return err
			}
			val, err = readSecretFromStdin(a.Stdin)
			if err != nil {
				return err
			}
		case len(posArgs) == 1 && !strings.ContainsRune(posArgs[0], '='):
			key = strings.TrimSpace(posArgs[0])
			if err := validateCLIUserEnvKey(key); err != nil {
				return err
			}
			if a.isStdinTTY() {
				val, err = a.readSecretInteractive(fmt.Sprintf("Enter value for %s (user %s, input hidden): ", key, base.User))
				if err != nil {
					return err
				}
			} else {
				val, err = readSecretFromStdin(a.Stdin)
				if err != nil {
					return err
				}
				if val == "" {
					return fmt.Errorf("usage: weft env set %s <VALUE> (or pipe value via stdin / run interactively to enter securely)", key)
				}
			}
		case len(posArgs) == 1:
			rawKey, rawVal, _ := strings.Cut(posArgs[0], "=")
			key = strings.TrimSpace(rawKey)
			val = strings.TrimSpace(rawVal)
			if err := validateCLIUserEnvKey(key); err != nil {
				return err
			}
		default:
			key = strings.TrimSpace(posArgs[0])
			val = strings.Join(posArgs[1:], " ")
			if err := validateCLIUserEnvKey(key); err != nil {
				return err
			}
		}

		if err := session.SetUserEnv(userDir, key, val); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Saved user environment variable %s (%s) for user %s\n", key, session.MaskEnvValue(val), base.User)
		declared := agent.CollectDeclaredUserEnv(reg, nil)
		isDeclared := false
		for _, item := range declared {
			if item.Spec.Name == key {
				isDeclared = true
				break
			}
		}
		if !isDeclared {
			fmt.Fprintf(a.Stderr, "Note: %s is not declared in any skill or MCP server user_env (it will still be passed to user bash commands).\n", key)
		}
		return nil

	case "unset", "delete", "rm":
		if len(posArgs) != 1 {
			return errors.New("usage: weft env unset <KEY>")
		}
		key := posArgs[0]
		existed, err := session.UnsetUserEnv(userDir, key)
		if err != nil {
			return err
		}
		if !existed {
			fmt.Fprintf(a.Stdout, "User environment variable %s is not set for user %s.\n", key, base.User)
			return nil
		}
		fmt.Fprintf(a.Stdout, "Removed user environment variable %s for user %s.\n", key, base.User)
		return nil

	default:
		return fmt.Errorf("unknown env action %q (expected list|status|set|unset)", action)
	}
}

func validateCLIUserEnvKey(key string) error {
	if err := dotenv.ValidateUserEnvKey(key); err != nil {
		// Never echo raw key input because a user may have mistyped a secret
		// in the key position (e.g. `sk.secret123` or `sk-secret123=val`).
		if dotenv.IsReservedOrBlockedEnvKey(key) {
			return errors.New("environment variable name is reserved or blocked by weft sandbox policy")
		}
		return errors.New("invalid environment variable name: must match [A-Za-z_][A-Za-z0-9_]* (<= 128 chars); usage: weft env set <KEY> [VALUE]")
	}
	return nil
}

func (a *App) cmdChannels(_ commonFlags, args []string) error {
	fs := flag.NewFlagSet("channels", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft channels [list | show <name>]\n\nList configured channels in ./channels/ or inspect a single channel definition.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("channels "+action, fs.Args()[1:], nil, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}

	switch action {
	case "list":
		if len(posArgs) > 0 {
			return fmt.Errorf("unexpected argument %q for `weft channels list`", posArgs[0])
		}
		names := reg.ChannelNames()
		if len(names) == 0 {
			fmt.Fprintln(a.Stdout, "No channels found in ./channels/. Add ./channels/<name>.md to configure one.")
			return nil
		}
		defAgent := reg.DefaultAgentName()
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			ch := reg.Channels[n]
			agentLabel := ch.EffectiveAgent()
			if agentLabel == "" {
				if defAgent != "" {
					agentLabel = defAgent + " (default)"
				} else {
					agentLabel = "(default)"
				}
			}
			rows = append(rows, []string{
				ch.Name,
				ch.Type,
				fmt.Sprintf("%v", ch.Enabled),
				agentLabel,
				formatChannelApproval(ch),
				ch.TargetSummary(),
				config.RelDisplayPath(reg.RootDir, ch.SourcePath),
			})
		}
		a.renderCLITable([]string{"NAME", "TYPE", "ENABLED", "AGENT", "APPROVAL", "TARGET", "SOURCE"}, rows)
		return nil

	case "show":
		if len(posArgs) != 1 {
			return errors.New("usage: weft channels show <name>")
		}
		ch, ok := reg.Channels[posArgs[0]]
		if !ok {
			return fmt.Errorf("channel %q not found", posArgs[0])
		}
		a.printChannelDetail(reg, ch)
		return nil

	default:
		return fmt.Errorf("unknown channels action %q (expected list|show <name>)", action)
	}
}

func formatChannelApproval(ch *config.ChannelConfig) string {
	dm := ch.EffectiveApproval(false)
	grp := ch.EffectiveApproval(true)
	if dm == grp {
		return dm
	}
	return dm + "/" + grp
}

func (a *App) printChannelDetail(reg *config.Registry, ch *config.ChannelConfig) {
	rootDir := reg.RootDir
	agentDisplay := ch.EffectiveAgent()
	if agentDisplay == "" {
		if def := reg.DefaultAgentName(); def != "" {
			agentDisplay = def + " (inherits default)"
		} else {
			agentDisplay = "(inherits default)"
		}
	}
	fmt.Fprintf(a.Stdout, "Name:          %s\n", ch.Name)
	fmt.Fprintf(a.Stdout, "Enabled:       %v\n", ch.Enabled)
	fmt.Fprintf(a.Stdout, "Type:          %s\n", ch.Type)
	fmt.Fprintf(a.Stdout, "Source:        %s\n", ch.SourcePath)
	if stateDir, err := channel.ChannelStateDir(rootDir, ch.Name); err == nil {
		fmt.Fprintf(a.Stdout, "State Dir:     %s\n", config.RelDisplayPath(rootDir, stateDir))
	}
	if ch.Description != "" {
		fmt.Fprintf(a.Stdout, "Description:   %s\n", ch.Description)
	}
	fmt.Fprintf(a.Stdout, "Agent:         %s\n", agentDisplay)
	fmt.Fprintf(a.Stdout, "Approval:      dm=%s group=%s (timeout=%s)\n", ch.EffectiveApproval(false), ch.EffectiveApproval(true), ch.EffectiveApprovalTimeout())
	fmt.Fprintf(a.Stdout, "Group Policy:  %s (session_scope=%s)\n", ch.EffectiveGroupPolicy(), ch.EffectiveSessionScope())
	fmt.Fprintf(a.Stdout, "Streaming:     %v\n", ch.Streaming)
	if len(ch.AllowUsers) > 0 {
		fmt.Fprintf(a.Stdout, "Allow Users:   %v\n", ch.AllowUsers)
	} else if len(ch.RawAllowUsers) > 0 {
		fmt.Fprintln(a.Stdout, "Allow Users:   (unresolved — failing closed)")
	}
	if len(ch.AllowChats) > 0 {
		fmt.Fprintf(a.Stdout, "Allow Chats:   %v\n", ch.AllowChats)
	} else if len(ch.RawAllowChats) > 0 {
		fmt.Fprintln(a.Stdout, "Allow Chats:   (unresolved — failing closed)")
	}
	if len(ch.ApprovalUsers) > 0 {
		fmt.Fprintf(a.Stdout, "Approvers:     %v\n", ch.ApprovalUsers)
	} else if len(ch.RawApprovalUsers) > 0 {
		fmt.Fprintln(a.Stdout, "Approvers:     (unresolved — failing closed)")
	}
	switch ch.Type {
	case config.ChannelTypeFeishu:
		fmt.Fprintf(a.Stdout, "Mode:          %s (domain=%s)\n", ch.EffectiveMode(), config.RedactURL(ch.EffectiveFeishuBaseURL()))
		fmt.Fprintf(a.Stdout, "App ID:        %s\n", maskSensitiveKV("app_id", ch.RawAppID, ch.AppID, ch.MissingEnvVars))
		fmt.Fprintf(a.Stdout, "App Secret:    %s\n", maskSensitiveKV("app_secret", ch.RawAppSecret, ch.AppSecret, ch.MissingEnvVars))
		if ch.EffectiveMode() == config.ChannelModeWebhook {
			fmt.Fprintf(a.Stdout, "Webhook Path:  %s\n", ch.EffectiveWebhookPath())
			fmt.Fprintf(a.Stdout, "Verify Token:  %s\n", maskSensitiveKV("verify_token", ch.RawVerifyToken, ch.VerifyToken, ch.MissingEnvVars))
			fmt.Fprintf(a.Stdout, "Encrypt Key:   %s\n", maskSensitiveKV("encrypt_key", ch.RawEncryptKey, ch.EncryptKey, ch.MissingEnvVars))
		} else {
			if ch.RawVerifyToken != "" || ch.VerifyToken != "" {
				fmt.Fprintf(a.Stdout, "Verify Token:  %s\n", maskSensitiveKV("verify_token", ch.RawVerifyToken, ch.VerifyToken, ch.MissingEnvVars))
			}
			if ch.RawEncryptKey != "" || ch.EncryptKey != "" {
				fmt.Fprintf(a.Stdout, "Encrypt Key:   %s\n", maskSensitiveKV("encrypt_key", ch.RawEncryptKey, ch.EncryptKey, ch.MissingEnvVars))
			}
		}
	case config.ChannelTypeWeCom:
		fmt.Fprintf(a.Stdout, "WS URL:        %s\n", config.RedactURL(ch.EffectiveWeComWSURL()))
		fmt.Fprintf(a.Stdout, "Bot ID:        %s\n", maskSensitiveKV("bot_id", ch.RawBotID, ch.BotID, ch.MissingEnvVars))
		fmt.Fprintf(a.Stdout, "Secret:        %s\n", maskSensitiveKV("secret", ch.RawSecret, ch.Secret, ch.MissingEnvVars))
		if ch.WelcomeMessage != "" {
			fmt.Fprintf(a.Stdout, "Welcome Msg:   %s\n", ch.WelcomeMessage)
		}
	case config.ChannelTypeDingTalk:
		fmt.Fprintf(a.Stdout, "API URL:       %s\n", config.RedactURL(ch.EffectiveDingTalkAPIURL()))
		if strings.TrimSpace(ch.OAPIURL) != "" {
			fmt.Fprintf(a.Stdout, "OAPI URL:      %s\n", config.RedactURL(ch.EffectiveDingTalkOAPIURL()))
		}
		fmt.Fprintf(a.Stdout, "Client ID:     %s\n", maskSensitiveKV("client_id", ch.RawClientID, ch.ClientID, ch.MissingEnvVars))
		fmt.Fprintf(a.Stdout, "Client Secret: %s\n", maskSensitiveKV("client_secret", ch.RawClientSecret, ch.ClientSecret, ch.MissingEnvVars))
		if strings.TrimSpace(ch.RobotCode) != "" {
			fmt.Fprintf(a.Stdout, "Robot Code:    %s\n", ch.RobotCode)
		}
		if strings.TrimSpace(ch.CardTemplateID) != "" {
			fmt.Fprintf(a.Stdout, "AI Card Tpl:   %s (key=%s)\n", ch.CardTemplateID, ch.EffectiveDingTalkCardTemplateKey())
		}
		if strings.TrimSpace(ch.ApprovalCardTemplateID) != "" {
			fmt.Fprintf(a.Stdout, "Approval Tpl:  %s\n", ch.ApprovalCardTemplateID)
		}
	case config.ChannelTypeHTTP:
		fmt.Fprintf(a.Stdout, "Path Prefix:   %s\n", ch.EffectivePathPrefix())
		if ch.RawAuthToken != "" || ch.AuthToken != "" {
			fmt.Fprintf(a.Stdout, "Auth Token:    %s\n", maskSensitiveKV("auth_token", ch.RawAuthToken, ch.AuthToken, ch.MissingEnvVars))
		} else {
			fmt.Fprintln(a.Stdout, "Auth Token:    (none — unauthenticated)")
		}
	}
	if len(ch.MissingEnvVars) > 0 {
		fmt.Fprintf(a.Stdout, "Missing Env:   %s\n", strings.Join(ch.MissingEnvVars, ", "))
	}
	if ch.Instructions != "" {
		fmt.Fprintf(a.Stdout, "\nChannel Guidelines:\n%s\n", ch.Instructions)
	}
}

func (a *App) cmdServe(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindIsolation(fs)

	listenAddr := strings.TrimSpace(os.Getenv("WEFT_LISTEN"))
	var onlyChannels stringSliceFlag
	fs.StringVar(&listenAddr, "listen", listenAddr, "HTTP listen address for webhook/HTTP channels (env: WEFT_LISTEN, default :8080 when HTTP routes exist)")
	fs.Var(&onlyChannels, "channel", "Run only the named channel from ./channels/ (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft serve [flags]\n\nRun configured IM and HTTP channels from ./channels/ as a multi-user daemon.")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q for `weft serve` (use --channel <name> to select channels)", fs.Arg(0))
	}
	listenAddr = strings.TrimSpace(listenAddr)
	if listenAddr != "" {
		if err := validateListenAddr(listenAddr); err != nil {
			return fmt.Errorf("invalid --listen address %q: %w", listenAddr, err)
		}
	}

	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	diags := reg.Validate()
	if config.HasErrors(diags) {
		var msgs []string
		for _, d := range diags {
			if d.Severity == "error" {
				msgs = append(msgs, d.RelativeString(reg.RootDir))
			}
		}
		return fmt.Errorf("configuration has %d error(s) (run `weft check` for details):\n  %s", len(msgs), strings.Join(msgs, "\n  "))
	}

	isoMode, err := base.effectiveIsolation()
	if err != nil {
		return err
	}

	var selected []*config.ChannelConfig
	if len(onlyChannels) > 0 {
		seen := make(map[string]bool, len(onlyChannels))
		for _, rawName := range onlyChannels {
			name := strings.TrimSpace(rawName)
			if seen[name] {
				continue
			}
			ch, ok := reg.Channels[name]
			if !ok {
				avail := reg.ChannelNames()
				if len(avail) == 0 {
					return fmt.Errorf("channel %q not found (no channels configured in ./channels/)", name)
				}
				return fmt.Errorf("channel %q not found in ./channels/ (available: %s)", name, strings.Join(avail, ", "))
			}
			seen[name] = true
			selected = append(selected, ch)
		}
	} else {
		for _, name := range reg.ChannelNames() {
			ch := reg.Channels[name]
			if ch != nil && ch.Enabled {
				selected = append(selected, ch)
			}
		}
	}
	if len(selected) == 0 {
		return errors.New("no enabled channels found in ./channels/; add ./channels/<name>.md or pass --channel <name>")
	}

	logOut := &lockedWriter{w: a.Stderr}
	for _, d := range diags {
		if d.Severity != "error" {
			fmt.Fprintf(logOut, "warning: %s\n", d.RelativeString(reg.RootDir))
		}
	}
	if len(onlyChannels) > 0 {
		for _, ch := range selected {
			if !ch.Enabled {
				fmt.Fprintf(logOut, "Note: channel %q has enabled: false; starting because --channel was specified.\n", ch.Name)
			}
		}
	}

	var (
		drivers     []channel.Driver
		httpDrivers []*httpchan.Driver
		needsHTTP   = listenAddr != ""
	)
	for _, ch := range selected {
		switch ch.Type {
		case config.ChannelTypeFeishu:
			drivers = append(drivers, feishu.New(ch, a.HTTPClient))
			if ch.EffectiveMode() == config.ChannelModeWebhook {
				needsHTTP = true
			}
		case config.ChannelTypeWeCom:
			drivers = append(drivers, wecom.New(ch, a.HTTPClient))
		case config.ChannelTypeDingTalk:
			drivers = append(drivers, dingtalk.New(ch, a.HTTPClient))
		case config.ChannelTypeHTTP:
			hd := httpchan.New(ch)
			drivers = append(drivers, hd)
			httpDrivers = append(httpDrivers, hd)
			needsHTTP = true
		default:
			return fmt.Errorf("unsupported channel type %q for channel %q", ch.Type, ch.Name)
		}
	}

	rt, err := channel.NewRuntime(channel.RuntimeOptions{
		Registry:      reg,
		Drivers:       drivers,
		HTTPClient:    a.HTTPClient,
		IsolationMode: isoMode,
		ListenAddr:    listenAddr,
		Version:       a.version(),
		Log:           logOut,
	})
	if err != nil {
		return err
	}
	for _, hd := range httpDrivers {
		hd.AttachRuntime(rt)
	}

	isoStatus := sandbox.InspectStatus(reg.RootDir, session.DefaultUser, isoMode)
	fmt.Fprintf(logOut, "weft %s serving %d channel(s) from %s\n", a.version(), len(drivers), reg.RootDir)
	fmt.Fprintf(logOut, "  isolation: %s\n", formatIsolationStatus(isoStatus))
	if needsHTTP {
		effectiveListen := listenAddr
		if effectiveListen == "" {
			effectiveListen = ":8080"
		}
		fmt.Fprintf(logOut, "  http:      %s (healthz=/healthz)\n", effectiveListen)
	}
	for _, ch := range selected {
		agentLabel := ch.EffectiveAgent()
		modelLabel := ""
		if ag, aerr := reg.ResolveAgent(agentLabel); aerr == nil && ag != nil {
			agentLabel = ag.Name
			if m, merr := reg.ResolveModel(ag); merr == nil && m != nil {
				modelLabel = m.Name
			}
		}
		if agentLabel == "" {
			agentLabel = "default"
		}
		if modelLabel != "" {
			agentLabel += "/" + modelLabel
		}
		fmt.Fprintf(logOut, "  channel:   %s (type=%s, agent=%s, approval=dm:%s/group:%s, target=%s)\n",
			ch.Name, ch.Type, agentLabel, ch.EffectiveApproval(false), ch.EffectiveApproval(true), ch.TargetSummary())
	}

	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-runCtx.Done():
			// Release signal interception immediately so a second Ctrl+C / SIGTERM
			// terminates the process if shutdown draining is wedged.
			stopSig()
			if ctx.Err() == nil {
				fmt.Fprintln(logOut, "weft: received shutdown signal, draining active turns (press Ctrl+C again to force exit)...")
			}
		case <-done:
		}
	}()

	return rt.Start(runCtx)
}

func formatMCPServersField(list []string) string {
	if list == nil {
		return "(all enabled)"
	}
	if len(list) == 0 {
		return "(none)"
	}
	return fmt.Sprintf("%v", list)
}

func maskSensitiveKV(key, raw, expanded string, missingVars []string) string {
	if strings.TrimSpace(raw) == "" && strings.TrimSpace(expanded) == "" {
		return "(not set)"
	}
	if strings.Contains(raw, "${") {
		safeRaw := redactTemplateDefaults(raw)
		unresolved := expanded == ""
		for _, mv := range missingVars {
			if strings.Contains(raw, "${"+mv+"}") || strings.Contains(raw, "${"+mv+":") || strings.Contains(raw, "${"+mv+"-") {
				unresolved = true
				break
			}
		}
		if unresolved {
			return safeRaw + " (unresolved)"
		}
		return safeRaw + " (resolved)"
	}
	if strings.TrimSpace(expanded) == "" {
		return "(not set)"
	}
	lowKey := strings.ToLower(key)
	for _, needle := range []string{"token", "secret", "key", "password", "passwd", "auth", "cookie", "credential", "bearer", "private", "cert"} {
		if strings.Contains(lowKey, needle) {
			return "****"
		}
	}
	trimmed := strings.TrimSpace(raw)
	for _, prefix := range []string{"sk-", "AIza", "xai-", "gsk_", "ghp_", "gho_", "github_pat_", "glpat-", "xoxb-", "xoxp-", "Bearer ", "Basic "} {
		if strings.HasPrefix(trimmed, prefix) {
			return "****"
		}
	}
	return expanded
}

// redactTemplateDefaults masks inline fallback values inside ${VAR:-default} / ${VAR-default}
// expressions and masks any hardcoded secret tokens embedded outside placeholders.
func redactTemplateDefaults(raw string) string {
	if raw == "" {
		return ""
	}
	var out strings.Builder
	var literal strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] != '$' {
			out.WriteByte(raw[i])
			literal.WriteByte(raw[i])
			i++
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '$' {
			out.WriteString("$$")
			literal.WriteByte('$')
			i += 2
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '{' {
			end := strings.IndexByte(raw[i+2:], '}')
			if end != -1 {
				expr := raw[i+2 : i+2+end]
				if idx := strings.IndexByte(expr, '-'); idx >= 0 {
					prefixEnd := idx + 1
					if expr[prefixEnd:] != "" {
						out.WriteString("${" + expr[:prefixEnd] + "****}")
					} else {
						out.WriteString("${" + expr + "}")
					}
				} else {
					out.WriteString("${" + expr + "}")
				}
				i += 2 + end + 1
				continue
			}
		}
		if i+1 < len(raw) && isASCIIIdentStart(raw[i+1]) {
			j := i + 2
			for j < len(raw) && isASCIIIdentPart(raw[j]) {
				j++
			}
			out.WriteString(raw[i:j])
			i = j
			continue
		}
		out.WriteByte(raw[i])
		literal.WriteByte(raw[i])
		i++
	}

	lit := strings.TrimSpace(literal.String())
	for _, prefix := range []string{"sk-", "AIza", "xai-", "gsk_", "ghp_", "gho_", "github_pat_", "glpat-", "xoxb-", "xoxp-"} {
		if strings.Contains(lit, prefix) {
			return "****"
		}
	}
	for _, scheme := range []string{"Bearer ", "Basic "} {
		if strings.HasPrefix(lit, scheme) && strings.TrimSpace(strings.TrimPrefix(lit, scheme)) != "" {
			return "****"
		}
	}
	return out.String()
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

func isASCIIIdentPart(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return len(p), nil
	}
	return l.w.Write(p)
}

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("expected host:port (e.g. :8080 or 127.0.0.1:8080): %w", err)
	}
	if strings.TrimSpace(port) == "" {
		return errors.New("port must not be empty (e.g. :8080)")
	}
	_ = host
	return nil
}

func formatUserEnvSpecAttrs(spec config.UserEnvSpec) string {
	req := "required"
	if !spec.Required {
		req = "optional"
	}
	if !spec.Secret {
		return req + ", non-secret"
	}
	return req
}

type userEnvSummary struct {
	declaredTotal   int
	declaredSet     int
	extraSet        int
	missingRequired []string
}

func resolveUserEnvEntryStatus(
	item agent.DeclaredUserEnv,
	userEnv map[string]string,
	bashPass map[string]string,
	sysLookup func(string) (string, bool),
) (status, valueCol string, isSet bool) {
	if val, ok := userEnv[item.Spec.Name]; ok && val != "" {
		preview := session.MaskEnvValue(val)
		if !item.Spec.Secret {
			preview = singleLineClean(val)
		}
		return "SET (user)", preview, true
	}

	hasSkillSrc, hasMCPSrc := false, false
	for _, s := range item.Sources {
		if strings.HasPrefix(s, "skill:") {
			hasSkillSrc = true
		} else if strings.HasPrefix(s, "mcp:") {
			hasMCPSrc = true
		}
	}
	inBashPass := bashPass != nil && bashPass[item.Spec.Name] != ""
	inSysEnv := false
	if sysLookup != nil {
		if sv, ok := sysLookup(item.Spec.Name); ok && sv != "" {
			inSysEnv = true
		}
	}

	switch {
	case hasSkillSrc && hasMCPSrc && inBashPass && inSysEnv:
		return "SET (env fallback)", "(from env)", true
	case hasSkillSrc && !hasMCPSrc && inBashPass:
		return "SET (env fallback)", "(from env)", true
	case hasMCPSrc && !hasSkillSrc && inSysEnv:
		return "SET (env fallback)", "(from env)", true
	case hasSkillSrc && hasMCPSrc && inSysEnv && !inBashPass:
		return "SET (MCP fallback)", "(unset for bash)", false
	default:
		req := "required"
		if !item.Spec.Required {
			req = "optional"
		}
		return "NOT SET (" + req + ")", "-", false
	}
}

func summarizeUserEnv(reg *config.Registry, ag *config.AgentConfig, userEnv map[string]string) userEnvSummary {
	declared := agent.CollectDeclaredUserEnv(reg, ag)
	declaredSet := make(map[string]bool, len(declared))
	var (
		sysLookup func(string) (string, bool)
		bashPass  map[string]string
	)
	if reg != nil {
		sysLookup = reg.EnvLookup()
		if reg.RootDir != "" {
			_, _, bashPass = sandbox.ResolveBashEnvPass(reg.RootDir)
		}
	}
	var sum userEnvSummary
	sum.declaredTotal = len(declared)
	for _, item := range declared {
		declaredSet[item.Spec.Name] = true
		_, _, isSet := resolveUserEnvEntryStatus(item, userEnv, bashPass, sysLookup)
		if isSet {
			sum.declaredSet++
		} else if item.Spec.Required {
			sum.missingRequired = append(sum.missingRequired, item.Spec.Name)
		}
	}
	for k, v := range userEnv {
		if !declaredSet[k] && v != "" {
			sum.extraSet++
		}
	}
	return sum
}

func (a *App) renderUserEnvTable(reg *config.Registry, ag *config.AgentConfig, userEnv map[string]string, user string, isCLI bool) {
	declared := agent.CollectDeclaredUserEnv(reg, ag)
	declaredSet := make(map[string]bool, len(declared))
	var (
		sysLookup func(string) (string, bool)
		bashPass  map[string]string
	)
	if reg != nil {
		sysLookup = reg.EnvLookup()
		if reg.RootDir != "" {
			_, _, bashPass = sandbox.ResolveBashEnvPass(reg.RootDir)
		}
	}

	if isCLI && reg != nil {
		userDir := filepath.Join(session.UsersRoot(reg.RootDir), user)
		fmt.Fprintf(a.Stdout, "User: %s (%s)\n", user, config.RelDisplayPath(reg.RootDir, session.UserEnvPath(userDir)))
	} else {
		fmt.Fprintf(a.Stdout, "User: %s\n", user)
	}

	var rows [][]string
	for _, item := range declared {
		declaredSet[item.Spec.Name] = true
		status, valCol, _ := resolveUserEnvEntryStatus(item, userEnv, bashPass, sysLookup)
		hint := singleLineClean(item.Spec.Hint)
		if hint == "" {
			hint = "-"
		}
		rows = append(rows, []string{
			item.Spec.Name,
			status,
			valCol,
			strings.Join(item.Sources, ", "),
			hint,
		})
	}

	var extraKeys []string
	for k, v := range userEnv {
		if !declaredSet[k] && v != "" {
			extraKeys = append(extraKeys, k)
		}
	}
	slices.Sort(extraKeys)
	for _, k := range extraKeys {
		rows = append(rows, []string{
			k,
			"SET (user)",
			session.MaskEnvValue(userEnv[k]),
			"(undeclared)",
			"-",
		})
	}

	if len(rows) == 0 {
		fmt.Fprintf(a.Stdout, "No user environment variables declared or configured for %s.\n", user)
	} else {
		a.renderCLITable([]string{"NAME", "STATUS", "VALUE", "SOURCES", "HINT"}, rows)
	}
	if isCLI {
		fmt.Fprintln(a.Stdout, "\nTip: run `weft env set <KEY>` (hidden prompt / stdin) to save, or `weft env unset <KEY>` to remove.")
	} else {
		fmt.Fprintln(a.Stdout, "\nTip: run `/set <KEY> <VALUE>` to save, or `/unset <KEY>` to remove.")
	}
}

func singleLineClean(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func (a *App) parseActionArgs(name string, rem []string, bind func(*flag.FlagSet), usage func()) ([]string, bool, error) {
	var posArgs []string
	for len(rem) > 0 {
		subFS := flag.NewFlagSet(name, flag.ContinueOnError)
		subFS.SetOutput(a.Stderr)
		if bind != nil {
			bind(subFS)
		}
		if err := subFS.Parse(rem); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				if usage != nil {
					usage()
				}
				return nil, true, nil
			}
			return nil, false, err
		}
		if subFS.NArg() == 0 {
			break
		}
		posArgs = append(posArgs, subFS.Arg(0))
		rem = subFS.Args()[1:]
	}
	return posArgs, false, nil
}

// parseEnvSetArgs parses flags interspersed with `weft env set` positional arguments while
// preserving values that start with '-' once <KEY> has been seen (unless matching known flags).
func (a *App) parseEnvSetArgs(rem []string, base *commonFlags, fromStdin *bool, usage func()) ([]string, bool, error) {
	var posArgs []string
	verbatim := false
	for i := 0; i < len(rem); i++ {
		tok := rem[i]
		if verbatim {
			posArgs = append(posArgs, tok)
			continue
		}
		if tok == "--" {
			verbatim = true
			continue
		}
		if tok == "-h" || tok == "--help" {
			if usage != nil {
				usage()
			}
			return nil, true, nil
		}
		if tok == "--stdin" {
			*fromStdin = true
			continue
		}
		if strings.HasPrefix(tok, "--stdin=") {
			v := strings.ToLower(strings.TrimPrefix(tok, "--stdin="))
			switch v {
			case "true", "1":
				*fromStdin = true
			case "false", "0":
				*fromStdin = false
			default:
				return nil, false, fmt.Errorf("invalid boolean value %q for --stdin", v)
			}
			continue
		}
		if tok == "-u" || tok == "--user" {
			if i+1 >= len(rem) {
				return nil, false, fmt.Errorf("flag needs an argument: %s", tok)
			}
			base.User = rem[i+1]
			i++
			continue
		}
		if strings.HasPrefix(tok, "-u=") {
			base.User = strings.TrimPrefix(tok, "-u=")
			continue
		}
		if strings.HasPrefix(tok, "--user=") {
			base.User = strings.TrimPrefix(tok, "--user=")
			continue
		}
		if len(posArgs) == 0 && strings.HasPrefix(tok, "-") && tok != "-" {
			return nil, false, fmt.Errorf("flag provided but not defined: %s", tok)
		}
		posArgs = append(posArgs, tok)
	}
	return posArgs, false, nil
}

const maxStdinSecretBytes = 64*1024 + 4

func readSecretFromStdin(r io.Reader) (string, error) {
	if r == nil {
		return "", nil
	}
	b, err := io.ReadAll(io.LimitReader(r, maxStdinSecretBytes))
	if err != nil {
		return "", fmt.Errorf("read secret from stdin: %w", err)
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

func (a *App) readSecretInteractive(prompt string) (string, error) {
	f, ok := a.Stdin.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return readSecretFromStdin(a.Stdin)
	}
	out := a.Stderr
	if out == nil {
		out = a.Stdout
	}
	fmt.Fprint(out, prompt)
	b, err := term.ReadPassword(int(f.Fd()))
	fmt.Fprintln(out)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

func truncateRunes(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return string(runes[:maxChars-3]) + "..."
}

func formatRelativeTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		return t.Local().Format("2006-01-02")
	}
}

func (a *App) cmdSessions(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindUser(fs)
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
	action := "list"
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		var helped bool
		var err error
		posArgs, helped, err = a.parseActionArgs("sessions "+action, fs.Args()[1:], func(subFS *flag.FlagSet) {
			base.bindUser(subFS)
			subFS.BoolVar(&allUsers, "all-users", allUsers, "List sessions across all users")
		}, fs.Usage)
		if err != nil {
			return err
		}
		if helped {
			return nil
		}
	}
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	store := session.NewStore(reg.RootDir)

	switch action {
	case "list":
		users := []string{base.User}
		if allUsers {
			users, err = store.ListUsers()
			if err != nil {
				return err
			}
		}
		var allSums []session.Summary
		for _, u := range users {
			sums, err := store.List(u)
			if err != nil {
				return err
			}
			allSums = append(allSums, sums...)
		}
		if len(allSums) == 0 {
			fmt.Fprintf(a.Stdout, "No sessions found under %s.\n", session.UsersRoot(reg.RootDir))
			return nil
		}
		slices.SortFunc(allSums, func(a, b session.Summary) int {
			at := a.Meta.UpdatedAt
			if at.IsZero() {
				at = a.Meta.CreatedAt
			}
			bt := b.Meta.UpdatedAt
			if bt.IsZero() {
				bt = b.Meta.CreatedAt
			}
			if bt.After(at) {
				return 1
			}
			if at.After(bt) {
				return -1
			}
			return strings.Compare(b.Meta.ID, a.Meta.ID)
		})
		rows := make([][]string, 0, len(allSums))
		for _, s := range allSums {
			ts := s.Meta.UpdatedAt
			if ts.IsZero() {
				ts = s.Meta.CreatedAt
			}
			rows = append(rows, []string{
				s.Meta.User,
				s.Meta.ID,
				s.Meta.Model,
				s.Meta.Agent,
				fmt.Sprintf("%d", s.MessageCount),
				fmt.Sprintf("%d", s.AssetCount),
				formatRelativeTime(ts),
				s.Meta.Title,
			})
		}
		a.renderCLITable([]string{"USER", "SESSION ID", "MODEL", "AGENT", "MSGS", "ASSETS", "UPDATED", "TITLE"}, rows)
		return nil
	case "show":
		if len(posArgs) < 1 {
			return errors.New("usage: weft sessions show <session-id>")
		}
		sess, err := store.Load(base.User, posArgs[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Session:  %s (user=%s)\n", sess.Meta.ID, sess.Meta.User)
		fmt.Fprintf(a.Stdout, "Dir:      %s\n", sess.Dir)
		fmt.Fprintf(a.Stdout, "WorkDir:  %s\n", sess.Meta.WorkDir)
		fmt.Fprintf(a.Stdout, "Agent:    %s\n", sess.Meta.Agent)
		fmt.Fprintf(a.Stdout, "Model:    %s\n", sess.Meta.Model)
		if !sess.Meta.UpdatedAt.IsZero() {
			fmt.Fprintf(a.Stdout, "Updated:  %s (%s)\n", sess.Meta.UpdatedAt.Local().Format(time.RFC3339), formatRelativeTime(sess.Meta.UpdatedAt))
		}
		fmt.Fprintf(a.Stdout, "Messages: %d, Assets: %d\n", len(sess.Messages), sess.AssetCount())
		fmt.Fprintf(a.Stdout, "Usage:    in=%d out=%d thinking=%d cache_read=%d\n",
			sess.Usage.InputTokens, sess.Usage.OutputTokens, sess.Usage.ThinkingTokens, sess.Usage.CacheReadTokens)
		for i, m := range sess.Messages {
			fmt.Fprintf(a.Stdout, "\n[%d] %s:\n", i+1, m.Role)
			for _, p := range m.Parts {
				switch p.Type {
				case llm.PartThinking:
					if strings.TrimSpace(p.Thinking) != "" {
						fmt.Fprintf(a.Stdout, "[thinking: %d chars]\n", len([]rune(strings.TrimSpace(p.Thinking))))
					}
				case llm.PartText:
					fmt.Fprintln(a.Stdout, p.Text)
				case llm.PartImage:
					fmt.Fprintf(a.Stdout, "[image: %s (%s, %s)]\n", p.OrigName, p.MIMEType, p.AssetPath)
				case llm.PartToolCall:
					fmt.Fprintf(a.Stdout, "[tool_call: %s %s]\n", p.ToolName, truncateRunes(string(p.ToolArguments), 140))
				case llm.PartToolResult:
					fmt.Fprintf(a.Stdout, "[tool_result: %s err=%v] %s\n", p.ToolName, p.IsError, tools.SummarizeParts(p.ToolResult, 140))
				}
			}
		}
		return nil
	case "delete", "rm":
		if len(posArgs) < 1 {
			return errors.New("usage: weft sessions delete <session-id>")
		}
		if err := store.Delete(base.User, posArgs[0]); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Deleted session %s/%s (including assets).\n", base.User, posArgs[0])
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
	if base.Session != "" && base.Agent == "" && sess.Meta.Agent != "" {
		if restored, rerr := reg.ResolveAgent(sess.Meta.Agent); rerr == nil {
			if m, merr := reg.ResolveModel(restored); merr == nil {
				ag = restored
				model = m
			}
		}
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

	var (
		obs     agent.Observer
		jsonObs *ui.JSONRenderer
		termObs *ui.TerminalRenderer
	)
	switch strings.ToLower(strings.TrimSpace(outputFmt)) {
	case "json":
		jsonObs = ui.NewJSONRenderer(a.Stdout)
		obs = jsonObs
	case "text", "":
		termObs = ui.NewTerminalRenderer(a.Stdout, a.Stderr, true)
		obs = termObs
	default:
		return fmt.Errorf("invalid --output %q (expected text|json)", outputFmt)
	}

	var approver tools.Approver = tools.StaticApprover{Allow: false}
	var interactivePrompt tools.Approver
	if a.isStdinTTY() {
		termApprover := ui.NewTerminalApprover(a.Stdin, a.Stderr)
		interactivePrompt = termApprover
		if approvalMode == tools.ApprovalAsk {
			approver = termApprover
		}
	}

	mcpMgr := mcp.NewManager(a.HTTPClient, a.version())
	defer mcpMgr.Close()

	runner := &agent.Runner{
		Registry:              reg,
		Store:                 store,
		Tools:                 tools.DefaultRegistry(),
		HTTPClient:            a.HTTPClient,
		Approver:              approver,
		UserApprovalRequester: &cliUserApprovalRequester{currentUser: uctx.User, prompt: interactivePrompt},
		ApprovalMode:          approvalMode,
		Observer:              obs,
		Isolation:             iso,
		MCPManager:            mcpMgr,
	}

	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	if jsonObs != nil {
		jsonObs.EmitSession(uctx.User, sess.Meta.ID, ag.Name, model.Name)
	}

	_, err = runner.RunTurn(runCtx, agent.TurnRequest{
		Session:          sess,
		UserContext:      uctx,
		Agent:            ag,
		Model:            model,
		ThinkingOverride: thinkingOverride,
		UserParts:        parts,
	})
	if err != nil {
		if termObs != nil {
			termObs.Reset()
		}
		if jsonObs != nil {
			jsonObs.EmitError(err)
		}
	}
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
	if os.Getenv("NO_COLOR") != "" || strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	f, ok := a.Stdout.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func (a *App) hasDarkBackground() bool {
	return tui.DetectDarkBackgroundFromEnv()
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

func (a *App) isStdoutTTY() bool {
	f, ok := a.Stdout.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

func (a *App) isInteractiveTTY() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	return a.isStdinTTY() && a.isStdoutTTY()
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
