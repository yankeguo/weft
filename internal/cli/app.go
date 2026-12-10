package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/yankeguo/weft/internal/config"
	"github.com/yankeguo/weft/internal/session"
	"github.com/yankeguo/weft/internal/tools"
)

const DefaultVersion = "0.1.0"

// App wires IO streams and runtime dependencies for the weft CLI.
type App struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	HTTPClient *http.Client
	HomeDir    string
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
	ConfigDir string
	DataDir   string
	User      string
	WorkDir   string
	Model     string
	Agent     string
	Session   string
	Thinking  string
	Approval  string
	Yes       bool
}

func defaultCommonFlags() commonFlags {
	user := os.Getenv("WEFT_USER")
	if user == "" {
		user = session.DefaultUser
	}
	return commonFlags{
		ConfigDir: os.Getenv("WEFT_DIR"),
		DataDir:   os.Getenv("WEFT_DATA_DIR"),
		User:      user,
	}
}

func (c *commonFlags) bindBase(fs *flag.FlagSet) {
	fs.StringVar(&c.ConfigDir, "dir", c.ConfigDir, "Configuration root directory (default: layered ~/.weft < ./.weft < .)")
	fs.StringVar(&c.ConfigDir, "d", c.ConfigDir, "Alias for --dir")
	fs.StringVar(&c.DataDir, "data-dir", c.DataDir, "Runtime data root directory for ./users/")
	fs.StringVar(&c.User, "user", c.User, "User identity for session and workspace isolation (default: cli)")
	fs.StringVar(&c.User, "u", c.User, "Alias for --user")
	fs.StringVar(&c.WorkDir, "workdir", c.WorkDir, "Explicit working directory override")
	fs.StringVar(&c.WorkDir, "w", c.WorkDir, "Alias for --workdir")
}

func (c *commonFlags) bindRun(fs *flag.FlagSet) {
	c.bindBase(fs)
	fs.StringVar(&c.Model, "model", c.Model, "Model name from ./models/")
	fs.StringVar(&c.Model, "m", c.Model, "Alias for --model")
	fs.StringVar(&c.Agent, "agent", c.Agent, "Agent name from ./agents/")
	fs.StringVar(&c.Agent, "a", c.Agent, "Alias for --agent")
	fs.StringVar(&c.Session, "session", c.Session, "Resume session by ID or 'last'")
	fs.StringVar(&c.Session, "s", c.Session, "Alias for --session")
	fs.StringVar(&c.Thinking, "thinking", c.Thinking, "Override thinking effort (none|minimal|low|medium|high|xhigh|max)")
	fs.StringVar(&c.Approval, "approval", c.Approval, "Tool approval mode: ask | auto | readonly")
	fs.BoolVar(&c.Yes, "yes", c.Yes, "Auto-approve all mutating tool calls (alias for --approval auto)")
	fs.BoolVar(&c.Yes, "y", c.Yes, "Alias for --yes")
}

func (c *commonFlags) effectiveApproval(ws config.WorkspaceConfig, defaultMode tools.ApprovalMode) (tools.ApprovalMode, error) {
	if c.Yes {
		return tools.ApprovalAuto, nil
	}
	raw := strings.ToLower(strings.TrimSpace(c.Approval))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(ws.Approval))
	}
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

func (a *App) loadConfig(c commonFlags) (*config.Registry, error) {
	return config.Load(config.LoadOptions{
		ConfigDir: c.ConfigDir,
		DataDir:   c.DataDir,
		WorkDir:   c.WorkDir,
		HomeDir:   a.HomeDir,
	})
}

func (a *App) resolveUserContext(reg *config.Registry, c commonFlags) (*session.UserContext, error) {
	cwd := reg.WorkDir
	return session.ResolveUserContext(reg.DataDir, c.User, c.WorkDir, cwd)
}

// Run dispatches CLI arguments to the appropriate subcommand.
func (a *App) Run(ctx context.Context, args []string) error {
	base := defaultCommonFlags()

	// Allow leading global flags before a subcommand (e.g. `weft --dir ./cfg models`).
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
		if arg == "--version" {
			fmt.Fprintf(a.Stdout, "weft %s\n", a.version())
			return nil
		}
		consumed, ok := consumeLeadingFlag(&base, args[cmdIdx:])
		if !ok {
			// Belongs to default `chat` subcommand.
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
		a.printUsage()
		return nil
	case "version":
		fmt.Fprintf(a.Stdout, "weft %s\n", a.version())
		return nil
	case "init":
		return a.cmdInit(base, rest)
	case "check", "doctor":
		return a.cmdCheck(base, rest)
	case "models":
		return a.cmdModels(base, rest)
	case "agents":
		return a.cmdAgents(base, rest)
	case "skills":
		return a.cmdSkills(base, rest)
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

	setVal := func(dst *string) (int, bool) {
		if hasEq {
			*dst = val
			return 1, true
		}
		if len(args) < 2 {
			return 0, false
		}
		*dst = args[1]
		return 2, true
	}

	switch key {
	case "--dir", "-d":
		return setVal(&base.ConfigDir)
	case "--data-dir":
		return setVal(&base.DataDir)
	case "--user", "-u":
		return setVal(&base.User)
	case "--workdir", "-w":
		return setVal(&base.WorkDir)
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

Usage:
  weft [chat] [flags]            Start an interactive terminal session
  weft run [flags] [prompt]      Run a single turn (supports stdin pipe & --image)
  weft init [dir]                Scaffold starter models/, agents/, skills/, SYSTEM.md
  weft check [flags]             Validate all filesystem configs and env variables
  weft models [show <name>]      List or inspect models in ./models/
  weft agents [show <name>]      List or inspect agents in ./agents/
  weft skills [show <name>]      List or inspect skills in ./skills/
  weft sessions [list|show|delete]  Manage persisted sessions under ./users/<user>/sessions/

Common Flags:
  -d, --dir <path>         Configuration root directory (env: WEFT_DIR)
      --data-dir <path>    Runtime data directory for ./users/ (env: WEFT_DATA_DIR)
  -u, --user <name>        User identity for session/workspace isolation (default: cli, env: WEFT_USER)
  -w, --workdir <path>     Working directory override (default: cwd for cli, users/<user>/workspace for others)
  -m, --model <name>       Model name from ./models/
  -a, --agent <name>       Agent name from ./agents/
  -s, --session <id|last>  Resume an existing session
      --thinking <effort>  Override thinking effort (none|minimal|low|medium|high|xhigh|max)
      --approval <mode>    Tool approval policy: ask | auto | readonly
  -y, --yes                Auto-approve all mutating tool calls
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
