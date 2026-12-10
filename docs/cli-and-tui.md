# CLI, TUI & Setup Guide

English | [简体中文](./cli-and-tui.zh.md) · [Back to README](../README.md)

---

## 1. CLI Commands

Run all commands from a weft root directory (containing `./models`, `./agents`, `./skills`, or `./mcp_servers`).

| Command | Description |
| --- | --- |
| `weft [chat] [flags]` | Start an interactive session (full-screen TUI on TTY; line REPL when piped). |
| `weft run [flags] [prompt]` | Run a single turn (supports stdin pipe, `--image`, and `--output json`). |
| `weft setup` | Initialize and interactively configure the current directory (takes no arguments). |
| `weft check` (alias `doctor`) | Validate `./models`, `./agents`, `./skills`, `./mcp_servers`, and environment variable references. |
| `weft models [show <name>]` | List configured models (`*` marks default) or inspect one model in detail. |
| `weft agents [show <name>]` | List configured agents (`*` marks default) or inspect one agent in detail. |
| `weft skills [show <name>]` | List discovered skills or print a skill's `SKILL.md` and companion files. |
| `weft mcp [list\|show <name>\|tools <name>]` | List configured MCP servers in `./mcp_servers/`, inspect one (with secrets masked), or connect live and list discovered remote tools (`test` aliases `tools`). |
| `weft sessions [list\|show <id>\|delete <id>]` | Manage persisted sessions under `./data/users/<user>/sessions/` (`--all-users` lists across all users; `rm` aliases `delete`). |
| `weft version` / `-v` / `--version` | Print the `weft` version. |
| `weft help` / `-h` / `--help` | Print CLI usage (pass `--help` after any subcommand for subcommand-specific help). |

### Common Flags & Environment Variables

| Flag | Env Var | Description |
| --- | --- | --- |
| `-u, --user <name>` | `WEFT_USER` | User identity for workspace and session isolation (default: `cli`). Can also appear before the subcommand (e.g. `weft -u alice sessions`). |
| `-a, --agent <name>` | — | Agent name from `./agents/` (default: agent marked `default: true`). |
| `-s, --session <id\|last>` | — | Resume an existing session by ID or `last` / `latest`. |
| `--thinking <effort>` | — | Override thinking effort (`none\|minimal\|low\|medium\|high\|xhigh\|max`). |
| `--approval <mode>` | `WEFT_APPROVAL` | Mutating tool approval policy: `ask \| auto \| readonly`. |
| `--isolation <mode>` | `WEFT_ISOLATION` | Linux multi-UID OS isolation mode: `auto` (default, activates automatically as Linux UID 0) \| `strict` (fail fast if unavailable) \| `off`. (`os.OpenRoot` workspace confinement and clean bash env always remain active.) |
| — | `WEFT_BASH_ENV_PASS` | Optional comma-separated variable names or glob patterns (e.g. `GITHUB_TOKEN,JIRA_*`) explicitly passed to sandboxed `bash` commands (OS env > `./.env`; `WEFT_*` and sandbox-reserved keys are always blocked). Useful for skills requiring external service credentials. |
| `-y, --yes` | — | Auto-approve all mutating tool calls (alias for `--approval auto`). |
| `-i, --image <path>` | — | (`weft run` only) Attach a local image file (repeatable). |
| `--output <text\|json>` | — | (`weft run` only) Emit human text or NDJSON event stream (`thinking_delta`, `text_delta`, `tool_start`, `tool_result`, `subagent_start`, `subagent_end`, `usage`, `turn_end`). |
| — | `NO_COLOR` | Disables ANSI colors in non-TUI CLI outputs when non-empty. |

### Examples

```bash
# Start interactive TUI with a specific agent
weft --agent reviewer

# Resume the latest session with high thinking effort
weft -s last --thinking high

# Single-turn piped input + image + NDJSON stream
git diff | weft run -a reviewer --output json "Review these changes"
weft run -i ./mockup.png "Check spacing and alignment"

# Isolated channel user execution
weft run --user feishu_ou_123 -y "Create summary.md in my workspace"
weft sessions --all-users
```

---

## 2. Full-Screen Terminal TUI

When stdin is a TTY, both `weft` (`chat`) and `weft setup` launch a shared full-screen Bubble Tea TUI featuring:

- **Adaptive Dark/Light Theme**: Detects terminal background once at startup and styles Glamour Markdown (headings, tables, lists, blockquotes, and Chroma syntax-highlighted code blocks) without runtime OSC flicker.
- **Single-Line Status Header**: Displays mode badge (`CHAT` or orange `⚠ SETUP MODE`), active agent & bound model, capability pills (`vision`, `think:<effort>`), active user / setup indicator, and **real-time token counters** (`↑in ↓out`) that tick live across multi-turn tool calls.
- **Scrollable Conversation Viewport**: Mouse wheel & keyboard scrolling with smart bottom-sticking, scroll percentage, and a `↓ New output (End)` indicator when scrolled up during generation.
- **Collapsible Thinking & Timed Tool Cards**: Thinking blocks start collapsed with char count and elapsed time (`Ctrl+T` toggles expand/collapse); running tools and subagents show animated spinners and live durations.
- **Inline Approval Cards**: Mutating tools render an inline confirmation card with syntax-tinted `edit_file` diff previews (`-` / `+`) while still allowing `PgUp`/`PgDn` scrolling to inspect context.
- **Floating Command & Argument Autocomplete**: Typing `/` opens a scrollable 8-row popup for commands; typing `/agent `, `/thinking `, `/skill `, or `/resume ` pops up matching argument candidates.

### Keyboard Shortcuts

| Key | Action |
| --- | --- |
| `Enter` | Send message (or execute/fill selected popup completion) |
| `Ctrl+J` / `Alt+Enter` | Insert newline in multi-line input (auto-grows up to 6 lines) |
| `Tab` | Complete highlighted slash command or argument |
| `↑` / `↓` | Navigate autocomplete popup, browse prompt history, or scroll viewport while busy |
| `Ctrl+T` | Expand / collapse thinking blocks |
| `PgUp` / `PgDn` / `Ctrl+U` / Mouse Wheel | Scroll conversation viewport (also works while an approval card is open) |
| `Home` / `End` | Jump to top / bottom of conversation (when input is empty) |
| `Ctrl+L` | Jump to bottom and redraw |
| `Esc` / `Ctrl+C` | Interrupt active turn, close popup, clear draft input, or press `Ctrl+C` twice to quit |
| `Ctrl+D` | Quit when idle with empty input (otherwise half-page down) |

**Inside an inline approval card**: `y` / `Enter` allow once · `a` always allow tool for this session · `n` / `Esc` deny · `PgUp`/`PgDn` scroll context.

---

## 3. Interactive Slash Commands

### Chat Mode (`weft` / `weft chat`)

| Command | Description |
| --- | --- |
| `/agent [name]` | Show active agent and bound model details, or switch to another agent. |
| `/thinking [effort]` | Inspect or dynamically override thinking effort (`none\|minimal\|low\|medium\|high\|xhigh\|max`). |
| `/skills` | List skills permitted for the active agent. |
| `/skill <name> [prompt]` | Load a skill into the turn and optionally send a prompt immediately. |
| `/mcp` | List configured MCP servers and their active status for the current agent. |
| `/image <path> [prompt]` | Attach a local image (sends immediately if prompt is provided, else queues for next message). |
| `/reload` | Hot-reload `./models`, `./agents`, `./skills`, `./mcp_servers`, and `./.env` from the startup weft root. |
| `/user` | Show root dir, active user, workspace, session directory, and asset count. |
| `/sessions` | List saved sessions for the current user. |
| `/resume <id\|last>` | Load and switch to an existing session (restoring history and bound agent). |
| `/new` / `/clear` | Clear pending images and start a fresh session. |
| `/usage` | Show cumulative token usage (`in`, `out`, `thinking`, `cache_read`, `cache_write`). |
| `/prompt` | Inspect the full assembled system prompt. |
| `/help` | Show commands and keyboard shortcuts. |
| `/exit` (`/quit`, `/q`) | Exit `weft`. |

### Setup Mode (`weft setup`)

| Command | Description |
| --- | --- |
| `/fix [note]` | Inject all current `weft check` diagnostics (plus optional note) into the conversation so the setup assistant can inspect and fix them. |
| `/check` | Re-validate `./models`, `./agents`, `./skills`, `./mcp_servers`, and env references (renders a structured diagnostics card). |
| `/models` | List configured models in `./models/` (default models pinned first). |
| `/agents` | List configured agents in `./agents/`. |
| `/skills` | List configured skills in `./skills/`. |
| `/mcp` | List configured MCP servers in `./mcp_servers/`. |
| `/clear` | Clear current in-memory setup conversation history. |
| `/usage` | Show cumulative token usage for this setup session. |
| `/help` | Show setup commands and keyboard shortcuts. |
| `/exit` (`/quit`, `/q`) | Exit setup mode. |

---

## 4. Guided `weft setup` Workflow

Running `weft setup` inside an empty or existing weft directory executes four steps:

1. **Bootstrap**: Ensures `./models/`, `./agents/`, `./skills/`, and `./mcp_servers/` exist. If all four are empty, writes minimal starter files: `.gitignore`, `.dockerignore` (ignoring `.git`, `.gitignore`, `.env`, `data/`, etc.), a multi-stage `Dockerfile` example, and `./agents/default.md` (keeping `./models/`, `./skills/`, and `./mcp_servers/` empty). Existing files are never overwritten.
2. **Unified Model Selector & `models.dev` Wizard**:
   - Displays all existing models with `default: true` models pinned first (marking any models with unset API key variables), plus `+ Configure a new model (models.dev wizard)` at the bottom.
   - Choosing the wizard fetches the live `models.dev` catalog (automatically falling back to the build-time embedded snapshot if live fetch fails, or to Custom/Manual endpoints if no snapshot was embedded), lets you filter providers and models, tune parameters (`protocol`, `url`, `default`, `vision`, `thinking`), enter an optional API key (written strictly to `./.env` with mode `0600`, never into `.md`), and preview the generated file before saving.
   - Official container builds embed a fresh gzipped `models.dev` snapshot at build time via `go generate ./internal/modelsdev` (the snapshot file is gitignored and never committed).
3. **Pre-Session Diagnostics**: Automatically validates the weft root and renders a warning/error card on entry if any issues exist.
4. **Isolated Setup TUI**: Launches with a distinct orange outer frame and `⚠ SETUP MODE` banner directly in the weft root directory, loading **only** the embedded `weft-setup-guide` specification skill and the `search_models_dev` catalog lookup tool (workspace skills and `delegate_agent` are disabled, and no `./data/users/` sessions are created).

---

See also: [Architecture & Design](./architecture.md) · [Configuration Reference](./configuration.md)
