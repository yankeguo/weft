# CLI, TUI & Setup Guide

English | [简体中文](./cli-and-tui.zh.md) · [Back to README](../README.md)

## Contents

- [1. CLI Commands](#1-cli-commands)
  - [Common Flags & Environment Variables](#common-flags--environment-variables)
  - [Running the Multi-Channel Daemon (`weft serve`)](#running-the-multi-channel-daemon-weft-serve)
  - [Managing Per-User Environment Variables (`weft env`)](#managing-per-user-environment-variables-weft-env)
  - [Common CLI Examples](#common-cli-examples)
- [2. Full-Screen Terminal TUI](#2-full-screen-terminal-tui)
  - [Keyboard Shortcuts](#keyboard-shortcuts)
- [3. Interactive Slash Commands](#3-interactive-slash-commands)
  - [Chat Mode (`weft` / `weft chat`)](#chat-mode-weft--weft-chat)
  - [IM / Channel Mode (`weft serve`)](#im--channel-mode-weft-serve)
  - [Setup Mode (`weft setup`)](#setup-mode-weft-setup)
- [4. Guided `weft setup` Workflow](#4-guided-weft-setup-workflow)

---

## 1. CLI Commands

Run all commands from a weft root directory (containing `./models`, `./agents`, `./skills`, `./mcp_servers`, or `./channels`).

| Command | Description |
| --- | --- |
| `weft [chat] [flags]` | Start an interactive session (full-screen TUI on TTY; line REPL when piped). |
| `weft run [flags] [prompt]` | Run a single turn (supports stdin pipe, `--image`, and `--output text\|json`). |
| `weft serve [flags]` | Run configured IM/HTTP channels in `./channels/` as a multi-user daemon (`--listen`, `--channel`, `--isolation`). |
| `weft setup` | Initialize and interactively configure the current directory (takes no arguments). |
| `weft check` (alias `doctor`) | Validate `./models`, `./agents`, `./skills`, `./mcp_servers`, `./channels`, user `env.json`, and environment variables. |
| `weft models [list\|show <name>]` | List configured models (`*` marks default) or inspect one model in detail. |
| `weft agents [list\|show <name>]` | List configured agents (`*` marks default) or inspect one agent in detail. |
| `weft skills [list\|show <name>]` | List discovered skills or print a skill's `SKILL.md` and companion files. |
| `weft mcp [list\|show <name>\|tools <name>]` (aliases `mcp-servers`, `mcp_servers`) | List configured MCP servers, inspect one (with secrets masked), or connect live and list discovered remote tools (`test` / `inspect` alias `tools`; supports `-u` and `--isolation`). |
| `weft channels [list\|show <name>]` (alias `channel`) | List configured IM/HTTP channels in `./channels/` (with `dm/group` approval and resolved default agent) or inspect one (with secrets masked and fail-closed allowlist indicators). |
| `weft env [list\|status\|set\|unset]` | List, set, or remove per-user environment variables stored in `./data/users/<user>/env.json` (`delete` / `rm` alias `unset`). |
| `weft sessions [list\|show <id>\|delete <id>]` | Manage persisted sessions under `./data/users/<user>/sessions/` (`--all-users` lists across all users; `rm` aliases `delete`). |
| `weft version` / `-v` / `--version` | Print the `weft` version. |
| `weft help [subcommand]` / `-h` / `--help` | Print CLI usage or subcommand-specific help (equivalent to `weft <subcommand> --help`). |

### Common Flags & Environment Variables

Flags like `-u`/`--user`, `--isolation`, and `--stdin` may be placed either before or after subcommand action words (e.g., `weft env set -u alice TOKEN --stdin` or `weft -u alice env set TOKEN --stdin`).

| Flag | Env Var | Description |
| --- | --- | --- |
| `-u, --user <name>` | `WEFT_USER` | User identity for workspace, `env.json`, and session isolation (default: `cli`). Also accepted before the subcommand (e.g. `weft -u alice sessions`). |
| `-a, --agent <name>` | — | Agent name from `./agents/` (default: agent marked `default: true`). |
| `-s, --session <id\|last>` | — | Resume an existing session by ID or `last` / `latest`. |
| `--thinking <effort>` | — | Override thinking effort (`none\|minimal\|low\|medium\|high\|xhigh\|max`). |
| `--approval <mode>` | `WEFT_APPROVAL` | Mutating tool approval policy: `ask \| auto \| readonly`. |
| `--isolation <mode>` | `WEFT_ISOLATION` | Linux multi-UID OS isolation mode: `auto` (default, activates automatically as Linux UID 0) \| `strict` (fail fast if unavailable) \| `off`. Also accepted before the subcommand. (`os.OpenRoot` workspace confinement and clean bash env always remain active.) |
| `--listen <addr>` | `WEFT_LISTEN` | (`weft serve` only) HTTP listen address for webhook, HTTP/SSE channels, and `GET /healthz` (defaults to `:8080` when HTTP routes exist; setting it explicitly also exposes `/healthz` for WebSocket-only daemons). |
| `--channel <name>` | — | (`weft serve` only, repeatable, deduplicated) Run only the specified channel(s) from `./channels/`. Can explicitly start channels marked `enabled: false`. |
| `--stdin` | — | (`weft env set` only) Read variable value from stdin to avoid shell history exposure. |
| — | `WEFT_BASH_ENV_PASS` | Optional comma-separated variable names or glob patterns (e.g. `GITHUB_TOKEN,JIRA_*`) explicitly passed to sandboxed `bash` commands (OS env > `./.env`; `WEFT_*`, sandbox-reserved keys, and loader/shell injection vars remain blocked). |
| `-y, --yes` | — | Auto-approve all mutating tool calls (alias for `--approval auto`). |
| `--no-tui` | — | (`weft` / `weft chat` only) Force plain line-oriented REPL even when attached to a TTY. |
| `-i, --image <path>` | — | (`weft run` only, repeatable) Attach a local image file. |
| `--output <text\|json>` | — | (`weft run` only) Emit human text or NDJSON event stream (`session`, `thinking_delta`, `text_delta`, `tool_start`, `tool_result`, `subagent_start`, `subagent_end`, `usage`, `turn_end`, `error`). |
| — | `NO_COLOR` | Disables ANSI colors in non-TUI CLI outputs when non-empty (also respects `TERM=dumb`). |

### Running the Multi-Channel Daemon (`weft serve`)

`weft serve` starts all enabled channels in `./channels/` (or only those named via repeatable `--channel <name>`) inside a single multi-user daemon:

```bash
# Validate configs and credentials first
weft check

# Start all enabled channels (auto-opens HTTP listener on :8080 if any HTTP/webhook channel is active)
weft serve

# Expose /healthz on :8080 even for pure WebSocket channels (Feishu WS / WeCom AI Bot)
weft serve --listen :8080

# Partition channels across instances (or explicitly run a channel with enabled: false)
weft serve --channel feishu-eng --channel wecom-ops --isolation strict
```

Operational notes:
- **Startup summary & warnings**: At startup, `weft serve` validates configuration (refusing to start on errors), prints any non-fatal warnings from `weft check`, and logs the active isolation mode, HTTP listener (`/healthz`), and each channel's type, resolved `agent/model`, `dm/group` approval policy, and target summary.
- **Persistent state & self-healing**: Each channel stores bounded runtime state under `./data/channels/<channel-name>/` (`0700 root:root`): `threads.json` (up to 10,000 bindings), `dedup.json` (15m TTL, up to 4,096 IDs), and `approvals.json` (up to 10,000 sessions). If any state JSON file is corrupted on disk, `weft serve` quarantines it to `<file>.corrupt-<timestamp>` with a startup warning and recovers cleanly instead of crashing.
- **Graceful shutdown**: On `SIGINT` (`Ctrl+C`) or `SIGTERM`, `weft serve` stops accepting new work, drains active turns cleanly (with a 10-second HTTP server shutdown timeout), closes channel drivers, and terminates MCP subprocesses. Press `Ctrl+C` a second time to force immediate exit if a turn is stuck.
- **Configuration changes**: `weft serve` does **not** hot-reload files on disk; restart the process or container after editing `./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, or `./channels/`.
- **Single-connection IM caveat**: WeCom AI Bot allows only one active WebSocket connection per `bot_id`. Avoid running duplicate replicas serving the same `bot_id`, or partition channels with `--channel`.

### Managing Per-User Environment Variables (`weft env`)

`weft env` manages per-user variables in `./data/users/<user>/env.json` (`0600 root:root`) used by skills and MCP servers declaring `user_env:` (see [Configuration: `user_env`](./configuration.md#5-per-user-environment-variables-user_env)):

```bash
# Inspect declared user_env specs, hints, and current masked status
weft env list
weft env status -u alice

# Set a secret securely via hidden TTY prompt (recommended — never touches shell history)
weft env set GITHUB_PAT
weft env set -u alice UPLOAD_TOKEN

# Pipe a secret via stdin / --stdin (great for scripts, password managers, or CI)
printf '%s' "$MY_TOKEN" | weft env set UPLOAD_TOKEN --stdin
op read "op://Private/GitHub/pat" | weft env set -u alice GITHUB_PAT

# Set inline (KEY VALUE or KEY=VALUE; useful for non-secret preferences)
weft env set UPLOAD_REGION ap-east-1
weft env set UPLOAD_REGION=us-east-1

# Remove a variable (aliases: delete, rm)
weft env unset UPLOAD_TOKEN
weft env rm -u alice GITHUB_PAT
```

Security & UX details:
- **Hidden prompt & stdin**: Omitting `VALUE` on a TTY opens a hidden password prompt (no echo); when stdin is piped or `--stdin` is passed, the value is read from stdin without entering shell history.
- **Typo guard**: If a key is not declared in any skill or MCP server's `user_env`, `weft env set` still saves it (for user `bash` commands) and prints a non-fatal notice to `stderr` so typos are caught immediately.
- **No secret reflection**: Invalid key errors never echo the raw input (preventing accidental terminal leaks if a secret was pasted in the key position).
- **Live pickup by running daemons**: Changes written by `weft env set` / `unset` are picked up automatically on the user's next turn in `weft serve` or `weft chat` (MCP connections refresh automatically via environment fingerprint).

### Common CLI Examples

```bash
# Start interactive TUI with a specific agent
weft --agent reviewer

# Resume the latest session with high thinking effort
weft -s last --thinking high

# Single-turn piped input + image + NDJSON stream
git diff | weft run -a reviewer --output json "Review these changes"
weft run -i ./mockup.png "Check spacing and alignment"

# Isolated channel user execution and inspection
weft run --user feishu_ou_123 -y "Create summary.md in my workspace"
weft mcp tools github -u alice
weft channels show feishu
weft sessions --all-users
```

---

## 2. Full-Screen Terminal TUI

When stdin and stdout are an interactive TTY (and `--no-tui` is not set), both `weft` (`chat`) and `weft setup` launch a shared full-screen Bubble Tea TUI featuring:

- **Adaptive Dark/Light Theme**: Infers initial dark/light polarity from the environment (`COLORFGBG`) and reacts automatically to terminal background updates, adapting Glamour Markdown (headings, tables, lists, blockquotes, Chroma code blocks) and input field colors cleanly with flicker-free cached streaming.
- **Single-Line Status Header**: Displays mode badge (`CHAT` or orange `⚠ SETUP MODE`), active agent & bound model, capability pills (`vision`, `think:<effort>`), active user / setup indicator, and **real-time token counters** (`↑in ↓out`) that tick live across multi-turn tool calls, progressively trimming on narrow terminals without wrapping.
- **Scrollable Conversation Viewport**: Mouse wheel & keyboard scrolling with smart bottom-sticking, scroll percentage, and a `↓ New output (End)` indicator when scrolled up during generation.
- **Collapsible Thinking & Timed Tool Cards**: Thinking blocks start collapsed with char count and elapsed time (`Ctrl+T` toggles expand/collapse); running tools and subagents show animated spinners and live durations.
- **Inline Approval Cards**: Mutating tools render an inline confirmation card with balanced, syntax-tinted `edit_file` diff previews (`-` / `+`), expandable details (`e`), high-contrast danger styling for `bash` (requiring explicit `y` instead of bare `Enter`), and `↑`/`↓`/`PgUp`/`PgDn` scrolling to inspect context.
- **Floating Command & Argument Autocomplete**: Typing `/` opens a scrollable 8-row popup for commands; typing `/agent `, `/thinking `, `/skill `, `/set ` (declared and already-set `user_env` keys), `/unset ` (currently set keys), `/resume `, or `/image ` pops up matching argument candidates. Selecting a `/set` key with `Tab` or `Enter` inserts a trailing space so you can type the value immediately instead of submitting a bare `/set KEY`.
- **Secret History Redaction**: Any `/set` command (regardless of space or tab separator) is skipped from `./data/users/<user>/.history` and its TUI system block header is redacted to `/set` so secret values never remain on disk or in visible block titles.

### Keyboard Shortcuts

| Key | Action |
| --- | --- |
| `Enter` | Send message (or execute/fill selected popup completion; inserts trailing space on `/set <KEY>`) |
| `Shift+Enter` / `Ctrl+J` / `Alt+Enter` | Insert newline in multi-line input (auto-grows up to 6 visible lines; unlimited total lines) |
| `Tab` | Complete highlighted slash command or argument |
| `↑` / `↓` | Navigate autocomplete popup, browse prompt history (from first/last line of input), or scroll viewport while busy / in approval |
| `Ctrl+T` | Expand / collapse thinking blocks |
| `PgUp` / `PgDn` / Mouse Wheel | Scroll conversation viewport (also works while an approval card is open) |
| `Ctrl+U` | Scroll half-page up when input is empty (or delete to start of line while editing) |
| `Home` / `End` | Jump to top / bottom of conversation (when input is empty) |
| `Ctrl+L` | Jump to bottom and redraw |
| `Esc` / `Ctrl+C` | Interrupt active turn, close popup, clear draft input, or press `Ctrl+C` twice to quit |
| `Ctrl+D` | Quit when idle with empty input (or half-page down while busy / in approval) |

**Inside an inline approval card**: `y` allow once (`Enter` also confirms non-`bash` tools; `bash` requires explicit `y`) · `a` always allow tool for this session · `n` / `Esc` deny · `e` expand/collapse detail · `↑`/`↓`/`PgUp`/`PgDn`/`Ctrl+U`/`Ctrl+D` scroll context.

---

## 3. Interactive Slash Commands

### Chat Mode (`weft` / `weft chat`)

| Command | Description |
| --- | --- |
| `/agent [name]` | Show active agent and bound model details, or switch to another agent. |
| `/thinking [effort]` | Inspect or dynamically override thinking effort (`none\|minimal\|low\|medium\|high\|xhigh\|max`). |
| `/skills` | List skills permitted for the active agent. |
| `/skill <name> [prompt]` | Load a skill into the turn and optionally send a prompt immediately. |
| `/tools` | List built-in and connected MCP tools permitted for the active agent. |
| `/mcp` | List configured MCP servers and their live status (`connected (N tools)`, `idle`, `disabled`, `unbound`, `tools off`, `disconnected`, or `missing user_env: <keys>`). |
| `/env` | List declared `user_env` variables (with hints and `SET`/`NOT SET` status) and configured per-user variables (masked; `secret: false` shown in plaintext). |
| `/set <KEY> [VALUE]` | Save a per-user environment variable (supports `/set KEY VALUE`, `/set KEY=VALUE`, and in `--no-tui` TTY mode omitting `VALUE` for a hidden prompt); never logged to `session.jsonl` or `.history`, and refreshes cached MCP connections. |
| `/unset <KEY>` | Remove a saved per-user environment variable and refresh cached MCP connections for the current user. |
| `/image <path> [prompt] \| clear` | Attach a local image (sends immediately if prompt is provided, else queues for next message), or `clear` queued attachments. |
| `/reload` | Hot-reload `./models`, `./agents`, `./skills`, `./mcp_servers`, `./channels`, and `./.env` from the startup weft root. |
| `/user` | Show root dir, active user, workspace, session directory, and asset count. |
| `/whoami` (`/id`) | Show the current user ID (plus channel/external ID if recorded in `user.yaml`). |
| `/sessions` | List saved sessions for the current user. |
| `/resume <id\|last>` | Load and switch to an existing session (restoring history and bound agent, closing previous session-scoped MCP connections). |
| `/new` / `/clear` | Clear pending images, close session-scoped MCP connections, and start a fresh session. |
| `/usage` | Show cumulative token usage (`in`, `out`, `thinking`, `cache_read`, `cache_write`). |
| `/prompt` | Inspect the full assembled system prompt (including active MCP instructions and `UnavailableMCP` `user_env` setup guidance). |
| `/help` (`/h`) | Show commands and keyboard shortcuts. |
| `/exit` (`/quit`, `/q`) | Exit `weft`. |

### IM / Channel Mode (`weft serve`)

Inside Feishu, WeCom, DingTalk, and HTTP channels, users can send the following slash commands directly in chat (intercepted before entering the LLM so secrets never reach `session.jsonl` or the model):

| Command | Description |
| --- | --- |
| `/new` (`/reset`, `/clear`) | Start a fresh session for the current thread, close session-scoped MCP servers, and clear sticky session tool approvals. |
| `/stop` (`/cancel`) | Immediately cancel an active turn on the current thread (bypassing the per-thread turn lock) and clear any pending approval cards. |
| `/env` | List declared `user_env` specs (with hints and status) and configured variables for the current workspace (masked). |
| `/set <KEY> <VALUE>` (or `/set <KEY>=<VALUE>`) | Save an environment variable to `./data/users/<user>/env.json` and immediately refresh cached MCP connections. |
| `/unset <KEY>` | Remove a saved environment variable and refresh cached MCP connections. |
| `/agent` | Display the bound agent and model for this channel (read-only; channels are 1:1 bound to a single agent). |
| `/status` | Display channel name/type, user principal, active session ID and message count, bound agent/model, effective approval policy, and token usage. |
| `/whoami` (`/id`) | Display your sender user ID (e.g. Feishu `open_id`, WeCom `userid`, DingTalk `userId`, or HTTP `user`), workspace user, channel, and chat ID for configuring `approval_users`, `allow_users`, and `allow_chats`. |
| `/help` | Show available channel slash commands. |

> **Warning — Group Chats & `/set`**: A group chat maps to a shared workspace (`<channel>_chat_<chat_id>`). Never send personal tokens with `/set` in a group chat (both visible in chat history and stored in the shared group workspace); always configure personal credentials in a **direct message** with the bot, or recall the message immediately if sent by mistake.

### Setup Mode (`weft setup`)

| Command | Description |
| --- | --- |
| `/fix [note]` | Inject all current `weft check` diagnostics (plus optional note) into the conversation so the setup assistant can inspect and fix them. |
| `/check` | Re-validate `./models`, `./agents`, `./skills`, `./mcp_servers`, `./channels`, and env references (renders a structured diagnostics card). |
| `/models` | List configured models in `./models/` (default models pinned first). |
| `/agents` | List configured agents in `./agents/`. |
| `/skills` | List configured skills in `./skills/`. |
| `/mcp` | List configured MCP servers in `./mcp_servers/`. |
| `/channels` | List configured channels in `./channels/`. |
| `/clear` | Clear current in-memory setup conversation history. |
| `/usage` | Show cumulative token usage for this setup session. |
| `/help` (`/h`) | Show setup commands and keyboard shortcuts. |
| `/exit` (`/quit`, `/q`) | Exit setup mode. |

---

## 4. Guided `weft setup` Workflow

Running `weft setup` inside an empty or existing weft directory executes four steps:

1. **Bootstrap**: Ensures all five directories—`./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, and `./channels/`—exist. If all five are empty, writes minimal starter files: `.gitignore`, `.dockerignore` (ignoring `.git`, `.gitignore`, `.env`, `data/`, etc.), a multi-stage `Dockerfile` (copying all 5 config directories, with commented `WEFT_ISOLATION=strict`, `WEFT_BASH_ENV_PASS`, and `WEFT_LISTEN=:8080` / `CMD ["serve"]` stanzas), and `./agents/default.md` (keeping `./models/`, `./skills/`, `./mcp_servers/`, and `./channels/` empty). Existing files are never overwritten.
2. **Unified Model Selector & `models.dev` Wizard**:
   - Displays all existing models with `default: true` models pinned first (marking any models with unset API key variables), plus `+ Configure a new model (models.dev wizard)` at the bottom.
   - Choosing the wizard fetches the live `models.dev` catalog (automatically falling back to the build-time embedded snapshot if live fetch fails, or to Custom/Manual endpoints if no snapshot was embedded), lets you filter providers and models, tune parameters (`protocol`, `url`, `default`, `vision`, `thinking`), and review the generated file before saving. On the final API key step, if a matching provider environment variable from `models.dev` is already configured in the OS environment or `./.env`, the wizard confirms it is ready (showing its source and masked value) and focuses Save directly without asking you to re-enter the key (pressing `r` lets you optionally overwrite an existing `./.env` entry); otherwise it prompts for an optional API key written strictly to `./.env` with mode `0600` (never into `.md`).
   - Official container builds embed a fresh gzipped `models.dev` snapshot at build time via `go generate ./internal/modelsdev` (the snapshot file is gitignored and never committed).
3. **Pre-Session Diagnostics**: Automatically validates the weft root and renders a warning/error card on entry if any issues exist.
4. **Isolated Setup TUI**: Launches with a distinct orange outer frame and `⚠ SETUP MODE` banner directly in the weft root directory, loading **only** the embedded `weft-setup-guide` specification skill and the `search_models_dev` catalog lookup tool (workspace skills and `delegate_agent` are disabled, and no `./data/users/` sessions are created).

---

See also: [Architecture & Design](./architecture.md) · [Configuration Reference](./configuration.md)
