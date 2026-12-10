package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/sandbox"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

// DefaultVersion is the fallback CLI version; overridden at build time via -ldflags.
var DefaultVersion = "0.1.0"

// App wires IO streams and runtime dependencies for the weft CLI.
type App struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	HTTPClient *http.Client
	RootDir    string // Optional override for tests; empty means os.Getwd() with automatic chdir to workspace.
	Version    string
}

// NewApp returns an App connected to standard OS streams.
func NewApp() *App {
	return &App{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Version: DefaultVersion,
	}
}

type commonFlags struct {
	User      string
	Agent     string
	Session   string
	Thinking  string
	Approval  string
	Isolation string
	Yes       bool
}

func defaultCommonFlags() commonFlags {
	user := os.Getenv("WEFT_USER")
	if user == "" {
		user = session.DefaultUser
	}
	return commonFlags{
		User:      user,
		Approval:  os.Getenv("WEFT_APPROVAL"),
		Isolation: os.Getenv("WEFT_ISOLATION"),
	}
}

func (c *commonFlags) bindUser(fs *flag.FlagSet) {
	fs.StringVar(&c.User, "user", c.User, "User identity for session and workspace isolation (default: cli)")
	fs.StringVar(&c.User, "u", c.User, "Alias for --user")
}

func (c *commonFlags) bindIsolation(fs *flag.FlagSet) {
	fs.StringVar(&c.Isolation, "isolation", c.Isolation, "User isolation mode: auto | strict | off (env: WEFT_ISOLATION)")
}

func (c *commonFlags) bindBase(fs *flag.FlagSet) {
	c.bindUser(fs)
	c.bindIsolation(fs)
}

func (c *commonFlags) bindRun(fs *flag.FlagSet) {
	c.bindBase(fs)
	fs.StringVar(&c.Agent, "agent", c.Agent, "Agent name from ./agents/")
	fs.StringVar(&c.Agent, "a", c.Agent, "Alias for --agent")
	fs.StringVar(&c.Session, "session", c.Session, "Resume session by ID or 'last'")
	fs.StringVar(&c.Session, "s", c.Session, "Alias for --session")
	fs.StringVar(&c.Thinking, "thinking", c.Thinking, "Override thinking effort (none|minimal|low|medium|high|xhigh|max)")
	fs.StringVar(&c.Approval, "approval", c.Approval, "Tool approval mode: ask | auto | readonly (env: WEFT_APPROVAL)")
	fs.BoolVar(&c.Yes, "yes", c.Yes, "Auto-approve all mutating tool calls (alias for --approval auto)")
	fs.BoolVar(&c.Yes, "y", c.Yes, "Alias for --yes")
}

func (c *commonFlags) effectiveApproval(defaultMode tools.ApprovalMode) (tools.ApprovalMode, error) {
	if c.Yes {
		return tools.ApprovalAuto, nil
	}
	raw := strings.ToLower(strings.TrimSpace(c.Approval))
	if raw == "" {
		return defaultMode, nil
	}
	switch tools.ApprovalMode(raw) {
	case tools.ApprovalAsk, tools.ApprovalAuto, tools.ApprovalReadOnly:
		return tools.ApprovalMode(raw), nil
	default:
		return "", fmt.Errorf("invalid approval mode %q (expected ask|auto|readonly)", raw)
	}
}

func (c *commonFlags) effectiveIsolation() (sandbox.Mode, error) {
	return sandbox.ParseMode(c.Isolation)
}

func (a *App) resolveRootDir() (string, error) {
	if strings.TrimSpace(a.RootDir) != "" {
		return filepath.Abs(a.RootDir)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	return filepath.Abs(cwd)
}

func (a *App) loadRootConfig() (*config.Registry, error) {
	rootDir, err := a.resolveRootDir()
	if err != nil {
		return nil, err
	}
	if !config.IsWeftRoot(rootDir) {
		return nil, fmt.Errorf("current directory %s is not a weft root (expected ./models, ./agents, ./skills, ./mcp_servers, or ./channels); run from your weft root directory or run `weft setup`", rootDir)
	}
	return config.Load(rootDir)
}

func (a *App) enterUserWorkspace(uctx *session.UserContext) error {
	// In real CLI execution (RootDir not injected by tests), chdir into ./data/users/<user>/workspace.
	if strings.TrimSpace(a.RootDir) == "" {
		if err := os.Chdir(uctx.WorkspaceDir); err != nil {
			return fmt.Errorf("chdir to workspace %s: %w", uctx.WorkspaceDir, err)
		}
	}
	return nil
}

// Run dispatches CLI arguments to the appropriate subcommand.
func (a *App) Run(ctx context.Context, args []string) error {
	base := defaultCommonFlags()

	// Allow leading --user / -u flag before subcommand (e.g. `weft --user alice sessions`).
	cmdIdx := 0
	for cmdIdx < len(args) {
		arg := args[cmdIdx]
		if !strings.HasPrefix(arg, "-") {
			break
		}
		if arg == "-h" || arg == "--help" {
			a.printUsage()
			return nil
		}
		if arg == "--version" || arg == "-v" {
			fmt.Fprintf(a.Stdout, "weft %s\n", a.version())
			return nil
		}
		consumed, ok := consumeLeadingFlag(&base, args[cmdIdx:])
		if !ok {
			break
		}
		cmdIdx += consumed
	}

	if cmdIdx >= len(args) {
		return a.cmdChat(ctx, base, nil)
	}

	sub := args[cmdIdx]
	rest := args[cmdIdx+1:]

	switch sub {
	case "help":
		if len(rest) > 0 {
			target := strings.TrimSpace(rest[0])
			if target != "" && target != "help" && target != "-h" && target != "--help" {
				if target == "version" {
					fmt.Fprintln(a.Stdout, "Usage: weft version\n\nPrint the weft CLI version.")
					return nil
				}
				return a.Run(ctx, []string{target, "--help"})
			}
		}
		a.printUsage()
		return nil
	case "version":
		fmt.Fprintf(a.Stdout, "weft %s\n", a.version())
		return nil
	case "setup":
		if cmdIdx > 0 || len(rest) > 0 {
			if len(rest) == 1 && (rest[0] == "-h" || rest[0] == "--help") {
				fmt.Fprintln(a.Stdout, "Usage: weft setup\n\nInitializes and interactively configures the weft root in the current working directory. Takes no arguments.")
				return nil
			}
			return errors.New("`weft setup` does not accept command-line arguments; run it directly in your target weft directory")
		}
		return a.cmdSetup(ctx)
	case "check", "doctor":
		return a.cmdCheck(base, rest)
	case "models":
		return a.cmdModels(base, rest)
	case "agents":
		return a.cmdAgents(base, rest)
	case "skills":
		return a.cmdSkills(base, rest)
	case "mcp", "mcp-servers", "mcp_servers":
		return a.cmdMCP(ctx, base, rest)
	case "channels", "channel":
		return a.cmdChannels(base, rest)
	case "env":
		return a.cmdEnv(base, rest)
	case "serve":
		return a.cmdServe(ctx, base, rest)
	case "sessions":
		return a.cmdSessions(base, rest)
	case "run":
		return a.cmdRun(ctx, base, rest)
	case "chat":
		return a.cmdChat(ctx, base, rest)
	default:
		if strings.HasPrefix(sub, "-") {
			return a.cmdChat(ctx, base, args[cmdIdx:])
		}
		return fmt.Errorf("unknown command %q (run `weft help` for usage)", sub)
	}
}

func consumeLeadingFlag(base *commonFlags, args []string) (int, bool) {
	arg := args[0]
	key, val, hasEq := strings.Cut(arg, "=")
	switch key {
	case "--user", "-u":
		if hasEq {
			base.User = val
			return 1, true
		}
		if len(args) < 2 {
			return 0, false
		}
		base.User = args[1]
		return 2, true
	case "--isolation":
		if hasEq {
			base.Isolation = val
			return 1, true
		}
		if len(args) < 2 {
			return 0, false
		}
		base.Isolation = args[1]
		return 2, true
	default:
		return 0, false
	}
}

func (a *App) version() string {
	if a.Version != "" {
		return a.Version
	}
	return DefaultVersion
}

func (a *App) printUsage() {
	fmt.Fprintf(a.Stdout, `weft %s — filesystem-configured AI agent in Go

Must be invoked from a weft root directory containing ./models, ./agents, ./skills, ./mcp_servers, or ./channels.
At startup, working directory automatically switches to ./data/users/<user>/workspace/.

Usage:
  weft [chat] [flags]                  Start an interactive terminal session
  weft run [flags] [prompt]            Run a single turn (stdin pipe, --image, --output text|json)
  weft serve [flags]                   Run configured IM/HTTP channels in ./channels/ (--listen, --channel)
  weft setup                           Initialize & interactively configure the current weft directory
  weft check [flags]                   Validate all filesystem configs, channels, and env variables
  weft models [list|show <name>]       List or inspect models in ./models/
  weft agents [list|show <name>]       List or inspect agents in ./agents/
  weft skills [list|show <name>]       List or inspect skills in ./skills/
  weft mcp [list|show|tools]           List, inspect, or test MCP servers in ./mcp_servers/
  weft channels [list|show <name>]     List or inspect configured channels in ./channels/
  weft env [list|status|set|unset]     Manage per-user env vars (supports hidden prompt & --stdin)
  weft sessions [list|show|delete]     Manage persisted sessions (--all-users)

Common Flags:
  -u, --user <name>         User identity for session/workspace isolation (default: cli, env: WEFT_USER)
  -a, --agent <name>        Agent name from ./agents/ (default: agent with default: true)
  -s, --session <id|last>   Resume an existing session
      --thinking <effort>   Override thinking effort (none|minimal|low|medium|high|xhigh|max)
      --approval <mode>     Tool approval policy: ask | auto | readonly (env: WEFT_APPROVAL)
      --isolation <mode>    User isolation mode: auto | strict | off (env: WEFT_ISOLATION)
      --no-tui              Force plain line-mode REPL instead of full-screen TUI (chat only)
  -y, --yes                 Auto-approve all mutating tool calls

Environment Variables:
  WEFT_USER                 Default user identity (default: cli)
  WEFT_APPROVAL             Default tool approval policy (ask | auto | readonly)
  WEFT_ISOLATION            Linux multi-UID isolation mode (auto | strict | off)
  WEFT_LISTEN               Default HTTP listen address for 'weft serve' (default: :8080)
  WEFT_BASH_ENV_PASS        Comma-separated env var names or glob patterns (e.g. GITHUB_TOKEN,JIRA_*)
                            explicitly passed to user bash commands (OS env > ./.env)
`, a.version())
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return err
	}
	return nil
}
