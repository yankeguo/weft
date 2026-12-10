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
	"slices"
	"strings"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/yankeguo/weft/internal/agent"
	"github.com/yankeguo/weft/internal/channel"
	"github.com/yankeguo/weft/internal/channel/feishu"
	"github.com/yankeguo/weft/internal/channel/httpchan"
	"github.com/yankeguo/weft/internal/channel/wecom"
	"github.com/yankeguo/weft/internal/config"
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
	fmt.Fprintf(a.Stdout, "Discovered:  %d model(s), %d agent(s), %d skill(s), %d mcp server(s), %d channel(s)\n",
		len(reg.Models), len(reg.Agents), len(reg.Skills), len(reg.MCPServers), len(reg.Channels))

	diags := reg.Validate()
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

	if fs.NArg() > 0 {
		switch fs.Arg(0) {
		case "list":
			// fall through to listing
		case "show":
			if fs.NArg() < 2 {
				return errors.New("usage: weft models show <name>")
			}
			name := fs.Arg(1)
			m, ok := reg.Models[name]
			if !ok {
				return fmt.Errorf("model %q not found", name)
			}
			a.printModelDetail(m)
			return nil
		default:
			return fmt.Errorf("unknown models action %q (expected list|show <name>)", fs.Arg(0))
		}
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
	if fs.NArg() > 0 {
		switch fs.Arg(0) {
		case "list":
			// fall through
		case "show":
			if fs.NArg() < 2 {
				return errors.New("usage: weft agents show <name>")
			}
			ag, ok := reg.Agents[fs.Arg(1)]
			if !ok {
				return fmt.Errorf("agent %q not found", fs.Arg(1))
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
			if ag.SystemPrompt != "" {
				fmt.Fprintf(a.Stdout, "\nPrompt:\n%s\n", ag.SystemPrompt)
			}
			return nil
		default:
			return fmt.Errorf("unknown agents action %q (expected list|show <name>)", fs.Arg(0))
		}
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
	if fs.NArg() > 0 {
		switch fs.Arg(0) {
		case "list":
			// fall through
		case "show":
			if fs.NArg() < 2 {
				return errors.New("usage: weft skills show <name>")
			}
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
			if len(sk.UserEnv) > 0 {
				fmt.Fprintln(a.Stdout, "User Env:")
				for _, spec := range sk.UserEnv {
					req := "required"
					if !spec.Required {
						req = "optional"
					}
					if spec.Hint != "" {
						fmt.Fprintf(a.Stdout, "  %s (%s): %s\n", spec.Name, req, spec.Hint)
					} else {
						fmt.Fprintf(a.Stdout, "  %s (%s)\n", spec.Name, req)
					}
				}
			}
			fmt.Fprintf(a.Stdout, "\n%s\n", sk.Body)
			return nil
		default:
			return fmt.Errorf("unknown skills action %q (expected list|show <name>)", fs.Arg(0))
		}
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
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}

	action := "list"
	if fs.NArg() > 0 {
		action = fs.Arg(0)
	}

	switch action {
	case "list":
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
		if fs.NArg() < 2 {
			return errors.New("usage: weft mcp show <name>")
		}
		srv, ok := reg.MCPServers[fs.Arg(1)]
		if !ok {
			return fmt.Errorf("mcp server %q not found", fs.Arg(1))
		}
		a.printMCPServerDetail(srv)
		return nil

	case "tools", "test", "inspect":
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: weft mcp %s <name>", action)
		}
		srv, ok := reg.MCPServers[fs.Arg(1)]
		if !ok {
			return fmt.Errorf("mcp server %q not found", fs.Arg(1))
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
		fmt.Fprintf(a.Stdout, "Command:     %s\n", srv.Command)
		if args := srv.DisplayArgs(); len(args) > 0 {
			fmt.Fprintf(a.Stdout, "Args:        %v\n", args)
		}
		if srv.WorkDir != "" {
			fmt.Fprintf(a.Stdout, "WorkDir:     %s\n", srv.WorkDir)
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
		fmt.Fprintf(a.Stdout, "URL:         %s\n", srv.DisplayURL())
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
			req := "required"
			if !spec.Required {
				req = "optional"
			}
			if spec.Hint != "" {
				fmt.Fprintf(a.Stdout, "  %s (%s): %s\n", spec.Name, req, spec.Hint)
			} else {
				fmt.Fprintf(a.Stdout, "  %s (%s)\n", spec.Name, req)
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
		return raw + " (per-user)"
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
	base.bindBase(fs)
	fs.Usage = func() {
		fmt.Fprintln(a.Stderr, "Usage: weft env [flags] [list | set <KEY> <VALUE> | unset <KEY>]\n\nList, save, or remove per-user environment variables stored in ./data/users/<user>/env.json.")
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

	action := "list"
	if fs.NArg() > 0 {
		action = strings.ToLower(fs.Arg(0))
	}
	switch action {
	case "list":
		userEnv, err := session.LoadUserEnv(uctx.UserDir)
		if err != nil {
			return err
		}
		fmt.Fprintln(a.Stdout, agent.FormatUserEnvReport(reg, nil, userEnv, uctx.User))
		return nil

	case "set":
		if fs.NArg() < 2 {
			return errors.New("usage: weft env set <KEY> <VALUE>")
		}
		var key, val string
		if fs.NArg() == 2 {
			key, val, err = session.ParseSetArgs(fs.Arg(1))
			if err != nil {
				return err
			}
		} else {
			key = fs.Arg(1)
			val = strings.Join(fs.Args()[2:], " ")
		}
		if err := session.SetUserEnv(uctx.UserDir, key, val); err != nil {
			return err
		}
		fmt.Fprintf(a.Stdout, "Saved user environment variable %s (%s) for user %s\n", key, session.MaskEnvValue(val), uctx.User)
		return nil

	case "unset", "delete", "rm":
		if fs.NArg() < 2 {
			return errors.New("usage: weft env unset <KEY>")
		}
		key := fs.Arg(1)
		existed, err := session.UnsetUserEnv(uctx.UserDir, key)
		if err != nil {
			return err
		}
		if !existed {
			fmt.Fprintf(a.Stdout, "User environment variable %s is not set for user %s.\n", key, uctx.User)
			return nil
		}
		fmt.Fprintf(a.Stdout, "Removed user environment variable %s for user %s.\n", key, uctx.User)
		return nil

	default:
		return fmt.Errorf("unknown env action %q (expected list|set|unset)", action)
	}
}

func (a *App) cmdChannels(base commonFlags, args []string) error {
	fs := flag.NewFlagSet("channels", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)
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
	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}

	action := "list"
	if fs.NArg() > 0 {
		action = fs.Arg(0)
	}
	switch action {
	case "list":
		names := reg.ChannelNames()
		if len(names) == 0 {
			fmt.Fprintln(a.Stdout, "No channels found in ./channels/. Add ./channels/<name>.md to configure one.")
			return nil
		}
		rows := make([][]string, 0, len(names))
		for _, n := range names {
			ch := reg.Channels[n]
			agentLabel := ch.EffectiveAgent()
			if agentLabel == "" {
				agentLabel = "(default)"
			}
			rows = append(rows, []string{
				ch.Name,
				ch.Type,
				fmt.Sprintf("%v", ch.Enabled),
				agentLabel,
				ch.EffectiveApproval(false),
				ch.TargetSummary(),
				config.RelDisplayPath(reg.RootDir, ch.SourcePath),
			})
		}
		a.renderCLITable([]string{"NAME", "TYPE", "ENABLED", "AGENT", "APPROVAL", "TARGET", "SOURCE"}, rows)
		return nil

	case "show":
		if fs.NArg() < 2 {
			return errors.New("usage: weft channels show <name>")
		}
		ch, ok := reg.Channels[fs.Arg(1)]
		if !ok {
			return fmt.Errorf("channel %q not found", fs.Arg(1))
		}
		a.printChannelDetail(reg.RootDir, ch)
		return nil

	default:
		return fmt.Errorf("unknown channels action %q (expected list|show <name>)", action)
	}
}

func (a *App) printChannelDetail(rootDir string, ch *config.ChannelConfig) {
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
	fmt.Fprintf(a.Stdout, "Agent:         %s\n", emptyOrDefault(ch.EffectiveAgent(), "(default)"))
	fmt.Fprintf(a.Stdout, "Approval:      dm=%s group=%s (timeout=%s)\n", ch.EffectiveApproval(false), ch.EffectiveApproval(true), ch.EffectiveApprovalTimeout())
	fmt.Fprintf(a.Stdout, "Group Policy:  %s (session_scope=%s)\n", ch.EffectiveGroupPolicy(), ch.EffectiveSessionScope())
	fmt.Fprintf(a.Stdout, "Streaming:     %v\n", ch.Streaming)
	if len(ch.AllowUsers) > 0 {
		fmt.Fprintf(a.Stdout, "Allow Users:   %v\n", ch.AllowUsers)
	}
	if len(ch.AllowChats) > 0 {
		fmt.Fprintf(a.Stdout, "Allow Chats:   %v\n", ch.AllowChats)
	}
	if len(ch.ApprovalUsers) > 0 {
		fmt.Fprintf(a.Stdout, "Approvers:     %v\n", ch.ApprovalUsers)
	}
	switch ch.Type {
	case config.ChannelTypeFeishu:
		fmt.Fprintf(a.Stdout, "Mode:          %s (domain=%s)\n", ch.EffectiveMode(), ch.EffectiveFeishuBaseURL())
		fmt.Fprintf(a.Stdout, "App ID:        %s\n", maskSensitiveKV("app_id", ch.RawAppID, ch.AppID, ch.MissingEnvVars))
		fmt.Fprintf(a.Stdout, "App Secret:    %s\n", maskSensitiveKV("app_secret", ch.RawAppSecret, ch.AppSecret, ch.MissingEnvVars))
		if ch.EffectiveMode() == config.ChannelModeWebhook {
			fmt.Fprintf(a.Stdout, "Webhook Path:  %s\n", ch.EffectiveWebhookPath())
		}
	case config.ChannelTypeWeCom:
		fmt.Fprintf(a.Stdout, "WS URL:        %s\n", ch.EffectiveWeComWSURL())
		fmt.Fprintf(a.Stdout, "Bot ID:        %s\n", maskSensitiveKV("bot_id", ch.RawBotID, ch.BotID, ch.MissingEnvVars))
		fmt.Fprintf(a.Stdout, "Secret:        %s\n", maskSensitiveKV("secret", ch.RawSecret, ch.Secret, ch.MissingEnvVars))
		if ch.WelcomeMessage != "" {
			fmt.Fprintf(a.Stdout, "Welcome Msg:   %s\n", ch.WelcomeMessage)
		}
	case config.ChannelTypeHTTP:
		fmt.Fprintf(a.Stdout, "Path Prefix:   %s\n", ch.EffectivePathPrefix())
		if ch.RawAuthToken != "" || ch.AuthToken != "" {
			fmt.Fprintf(a.Stdout, "Auth Token:    %s\n", maskSensitiveKV("auth_token", ch.RawAuthToken, ch.AuthToken, ch.MissingEnvVars))
		}
	}
	if len(ch.MissingEnvVars) > 0 {
		fmt.Fprintf(a.Stdout, "Missing Env:   %s\n", strings.Join(ch.MissingEnvVars, ", "))
	}
	if ch.Instructions != "" {
		fmt.Fprintf(a.Stdout, "\nChannel Guidelines:\n%s\n", ch.Instructions)
	}
}

func emptyOrDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func (a *App) cmdServe(ctx context.Context, base commonFlags, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	base.bindBase(fs)

	listenAddr := os.Getenv("WEFT_LISTEN")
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

	reg, err := a.loadRootConfig()
	if err != nil {
		return err
	}
	if diags := reg.Validate(); config.HasErrors(diags) {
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
		for _, name := range onlyChannels {
			ch, ok := reg.Channels[name]
			if !ok {
				return fmt.Errorf("channel %q not found in ./channels/ (available: %s)", name, strings.Join(reg.ChannelNames(), ", "))
			}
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

	var (
		drivers     []channel.Driver
		httpDrivers []*httpchan.Driver
	)
	for _, ch := range selected {
		switch ch.Type {
		case config.ChannelTypeFeishu:
			drivers = append(drivers, feishu.New(ch, a.HTTPClient))
		case config.ChannelTypeWeCom:
			drivers = append(drivers, wecom.New(ch, a.HTTPClient))
		case config.ChannelTypeHTTP:
			hd := httpchan.New(ch)
			drivers = append(drivers, hd)
			httpDrivers = append(httpDrivers, hd)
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
		Log:           a.Stderr,
	})
	if err != nil {
		return err
	}
	for _, hd := range httpDrivers {
		hd.AttachRuntime(rt)
	}

	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	fmt.Fprintf(a.Stderr, "weft %s serving %d channel(s) from %s (isolation=%s)\n", a.version(), len(drivers), reg.RootDir, isoMode)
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
	if strings.Contains(raw, "${") {
		unresolved := expanded == ""
		for _, mv := range missingVars {
			if strings.Contains(raw, "${"+mv+"}") || strings.Contains(raw, "${"+mv+":") || strings.Contains(raw, "${"+mv+"-") {
				unresolved = true
				break
			}
		}
		if unresolved {
			return raw + " (unresolved)"
		}
		return raw + " (resolved)"
	}
	lowKey := strings.ToLower(key)
	for _, needle := range []string{"token", "secret", "key", "password", "passwd", "auth", "cookie", "credential"} {
		if strings.Contains(lowKey, needle) {
			return "****"
		}
	}
	trimmed := strings.TrimSpace(raw)
	for _, prefix := range []string{"sk-", "AIza", "xai-", "gsk_", "ghp_", "gho_", "github_pat_", "xoxb-", "xoxp-", "Bearer ", "Basic "} {
		if strings.HasPrefix(trimmed, prefix) {
			return "****"
		}
	}
	return expanded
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
	var posArgs []string
	if fs.NArg() > 0 {
		action = fs.Arg(0)
		// Allow flags after the action word too (e.g. `weft sessions list --all-users`,
		// `weft sessions show <id> -u alice`).
		subFS := flag.NewFlagSet("sessions "+action, flag.ContinueOnError)
		subFS.SetOutput(a.Stderr)
		base.bindBase(subFS)
		subFS.BoolVar(&allUsers, "all-users", allUsers, "List sessions across all users")
		rem := fs.Args()[1:]
		for len(rem) > 0 {
			if err := subFS.Parse(rem); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					fs.Usage()
					return nil
				}
				return err
			}
			if subFS.NArg() == 0 {
				break
			}
			posArgs = append(posArgs, subFS.Arg(0))
			rem = subFS.Args()[1:]
		}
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
	if approvalMode == tools.ApprovalAsk && a.isStdinTTY() {
		approver = ui.NewTerminalApprover(a.Stdin, a.Stderr)
	}

	mcpMgr := mcp.NewManager(a.HTTPClient, a.version())
	defer mcpMgr.Close()

	runner := &agent.Runner{
		Registry:     reg,
		Store:        store,
		Tools:        tools.DefaultRegistry(),
		HTTPClient:   a.HTTPClient,
		Approver:     approver,
		ApprovalMode: approvalMode,
		Observer:     obs,
		Isolation:    iso,
		MCPManager:   mcpMgr,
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
