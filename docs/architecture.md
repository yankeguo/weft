# Architecture & Design

English | [简体中文](./architecture.zh.md) · [Back to README](../README.md)

`weft` is designed around a small set of strict operational contracts so that agent configurations remain version-controllable, inspectable, and straightforward to deploy inside containers.

## Contents

- [1. Single-Root Contract and Containerization](#1-single-root-contract-and-containerization)
- [2. Secret Isolation and Per-User Environment Variables](#2-secret-isolation-and-per-user-environment-variables)
- [3. Multi-User Isolation and Session Storage](#3-multi-user-isolation-and-session-storage)
- [4. Prompt Assembly and Strong Model Binding](#4-prompt-assembly-and-strong-model-binding)
- [5. Multi-Protocol LLM Layer](#5-multi-protocol-llm-layer)
- [6. Tools and Approval Policy](#6-tools-and-approval-policy)

---

## 1. Single-Root Contract and Containerization

`weft` always starts from a **weft root directory** containing at least one of `./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, or `./channels/`.

```text
<weft-root>/                      # Startup directory (e.g. WORKDIR /weft)
├── .env                          # Optional local secrets (0600, never committed to git)
├── models/                       # Model definitions (default: true marks default model)
│   ├── claude-sonnet.md
│   └── openai/gpt-5.md
├── agents/                       # Agent definitions (default: true marks default agent)
│   ├── default.md
│   └── reviewer.md
├── skills/                       # Standard Agent Skills (progressive disclosure)
│   └── code-review/
│       └── SKILL.md
├── mcp_servers/                  # MCP server definitions (stdio, sse, streamable-http)
│   └── github.md
├── channels/                     # IM & HTTP channel definitions (1 channel = 1 bound agent)
│   ├── feishu-1.md
│   ├── feishu-2.md
│   └── wecom-1.md
└── data/                         # All runtime persistent state (single Docker VOLUME)
    ├── channels/                 # Per-channel persistent state (0700 root:root)
    │   └── <channel-name>/
    │       ├── threads.json      # Thread-to-session bindings
    │       ├── dedup.json        # Recent processed message IDs (15m TTL, max 4096)
    │       └── approvals.json    # Sticky session tool approvals
    └── users/
        ├── .uidmap.json          # Persistent Linux UID/GID assignments (0600 root:root)
        ├── cli/
        │   ├── env.json          # Per-user env vars (0600 root:root, flock-synchronized)
        │   ├── user.yaml         # Optional per-user metadata (0600 root:root)
        │   ├── .history          # TUI prompt history (0600 root:root; /set omitted)
        │   ├── home/             # Per-user HOME (created when Linux UID isolation is active)
        │   ├── tmp/              # Per-user TMPDIR (created when Linux UID isolation is active)
        │   ├── workspace/        # Process cwd automatically switches here in CLI/TUI mode
        │   └── sessions/
        │       └── <session-id>/
        │           ├── session.jsonl
        │           └── assets/
        └── <user>/               # Identical layout for external / channel users
            ├── env.json
            ├── workspace/
            └── sessions/...
```

### Startup Working Directory Behavior

- During normal CLI/TUI execution (`weft`, `weft chat`, `weft run`), `weft` loads configuration from the startup root, resolves `./data/users/<user>/workspace/`, and calls `os.Chdir` into that workspace directory so file tools and shell commands operate inside the user's sandboxed workspace by default.
- The original startup root directory is retained in memory, so `/reload` always re-reads `./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, `./channels/`, and `./.env` from the weft root even after changing into the workspace (and cleanly resets cached MCP connections).
- In `weft setup` mode, `weft` operates directly on the weft root directory so the setup assistant can inspect and edit configuration files in place without creating `./data/users/` sessions.
- In `weft serve` daemon mode, `weft` serves multiple users and multiple channels (including multiple instances of the same channel type, e.g. `feishu-1` → `agent1`, `feishu-2` → `agent2`, `wecom-1` → `agent3`) concurrently without changing the process working directory; every turn runs with its own per-user/per-group `sandbox.FS` (`os.OpenRoot`), `UserIsolation`, hot MCP pool, and per-channel persistent state under `data/channels/<channel-name>/` (`threads.json`, `dedup.json`, `approvals.json`). If a channel state JSON file is corrupted on disk, `weft serve` automatically quarantines it to `<file>.corrupt-<timestamp>`, logs a warning, and recovers cleanly instead of crashing.

### Container Packaging

Official multi-arch images (`linux/amd64`, `linux/arm64`) are published to GHCR, Docker Hub, and Quay.io:

- `ghcr.io/yankeguo/weft`, `docker.io/yankeguo/weft`, `quay.io/yankeguo/weft`
- `:latest` — built from `main`
- `:<version>` — built from git tags with any leading `v` trimmed (e.g. `v0.2.0` → `0.2.0`)

Because all configuration lives directly in the root and all mutable runtime data is confined to `./data/`, you can package your agent in two ways:

1. **Direct lightweight image** (minimal Alpine footprint):

```dockerfile
FROM ghcr.io/yankeguo/weft:latest
WORKDIR /weft
COPY models/ ./models/
COPY agents/ ./agents/
COPY skills/ ./skills/
COPY mcp_servers/ ./mcp_servers/
COPY channels/ ./channels/
VOLUME ["/weft/data"]
```

2. **Multi-stage fat image** (recommended when the agent's `bash` tool needs Python, Node, Git, or domain CLIs): copy the static `CGO_ENABLED=0` binary `/usr/local/bin/weft` into any fat base image and set `ENTRYPOINT ["/usr/local/bin/weft"]` so `weft` runs as the container's main process:

```dockerfile
FROM ghcr.io/yankeguo/weft:latest AS weft
FROM python:3.15-slim

RUN apt-get update && apt-get install -y --no-install-recommends git curl jq \
 && rm -rf /var/lib/apt/lists/*

COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft

WORKDIR /weft
COPY models/ ./models/
COPY agents/ ./agents/
COPY skills/ ./skills/
COPY mcp_servers/ ./mcp_servers/
COPY channels/ ./channels/

VOLUME ["/weft/data"]

# For `weft serve` daemon deployments (enables HTTP/webhook routes and GET /healthz):
# ENV WEFT_LISTEN=:8080
# EXPOSE 8080
# CMD ["serve"]

ENTRYPOINT ["/usr/local/bin/weft"]
```

Inject API keys and channel credentials via container environment variables at runtime (process environment variables always override `./.env`).

### Built-in PID 1 Zombie Reaper and Signal Forwarder

When `weft` runs as the container's main process (`PID 1` on Linux, e.g. `ENTRYPOINT ["/usr/local/bin/weft"]`), it automatically acts as a lightweight built-in init supervisor (no external `tini` or `dumb-init` required):

- Re-executes itself as a supervised child PID so Go's `os/exec.Cmd.Wait` never races with PID 1 zombie reaping.
- Continuously reaps all orphaned zombie processes reparented to PID 1 via `SIGCHLD` + non-blocking `wait4(-1, WNOHANG)`.
- Forwards container signals (`SIGTERM`, `SIGINT`, `SIGHUP`, `SIGQUIT`, `SIGUSR1`, `SIGUSR2`, `SIGWINCH`) cleanly to the child process, hands over the controlling TTY foreground process group for interactive `docker run -it` sessions (avoiding duplicate `Ctrl+C`), and exits with the child's exact POSIX exit status.

---

## 2. Secret Isolation and Per-User Environment Variables

### Operator Secrets and `.env` Isolation

- Configuration files support `${VAR}`, `${VAR:-default}`, and `${VAR-default}` interpolation (with `$$` escaping a literal `$`).
- System lookup order is **OS environment variables first**, falling back to `./.env` in the weft root.
- `./.env` is parsed strictly into an in-memory map for config expansion—it is **never** merged into `os.Environ()`.
- Sandboxed `bash` tool subprocesses run with a strict **allowlist environment** (`PATH`, per-user `HOME`/`TMPDIR`/`XDG_*`, plus safe locale/proxy/toolchain variables)—API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, etc.), `.env` values, and `WEFT_*` control variables are never inherited by default. When skills require shared external service credentials in `bash`, operators can explicitly allowlist variable names or glob patterns via `WEFT_BASH_ENV_PASS` (e.g. `WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*`, resolved from OS env with fallback to `./.env`).
- `weft check` and setup `/check` warn when model or MCP files appear to contain hardcoded secrets (`sk-`, `AIza`, `xai-`, `gsk_`, `ghp_`, `gho_`, `github_pat_`, `glpat-`, `xoxb-`, `xoxp-`, `Bearer `, `Basic `), when `./channels/*.md` secret fields (`app_secret`, `encrypt_key`, `verify_token`, `secret`, `auth_token`) contain literal values without `${...}`, or when `${VAR}` references are unset. `weft check` additionally validates `env.json`, `WEFT_LISTEN`, disabled-only channels, `WEFT_APPROVAL`, and `--isolation strict` readiness, while setup `/check` validates all root config directories plus `WEFT_BASH_ENV_PASS`.

### Per-User Environment (`user_env`) Security and Precedence Model

When multiple users share a `weft` instance (e.g. over Feishu, WeCom, HTTP, or `weft --user`), skills and MCP servers can declare per-user credentials via `user_env` (see [Configuration Reference](./configuration.md#5-per-user-environment-variables-user_env) for YAML schemas and [CLI, TUI & Setup Guide](./cli-and-tui.md#managing-per-user-environment-variables-weft-env) for CLI/chat commands):

- **Private Storage & Concurrency**: Values are stored per user in `./data/users/<user>/env.json` (`0600 root:root`), written atomically through `os.OpenRoot` confinement with both an in-process mutex and a cross-process `flock` (`.env.lock`). Limits: 1 MiB file size, 64 KiB per value, 256 keys per user, non-empty and NUL-free values. Under Linux multi-UID isolation, `env.json` is root-owned inside `0710 root:<user-gid>` so neither the user's `bash` commands nor any other user can read or tamper with it directly.
- **Strict Cross-Surface Scoping**:
  - **`bash` tool (`filterBashUserEnv`)**: Injects per-user variables declared by the active agent's permitted skills plus any undeclared extra variables set by that user. Keys declared **only** in MCP servers or disallowed skills are excluded so shell commands never see MCP-only or unauthorized-skill secrets. User variables cannot override sandbox-reserved keys or host default pass-through variables (`LANG`, `HTTP_PROXY`, `SSL_CERT_FILE`, etc.).
  - **MCP servers (`BuildMCPEnv` & `ResolveForUser`)**: Template expansion (`command`, `workdir`, `url`, `args`, `env`, `headers`) consults `env.json` **strictly for keys declared in that server's `user_env:`**. For `stdio` servers, `BuildMCPEnv` passes only the safe sandbox base environment plus that server's resolved `env:` and declared `user_env:`—never `WEFT_BASH_ENV_PASS` and never unrelated keys from `env.json`.
- **Precedence**:

| Execution Surface | Precedence (Highest → Lowest) |
| --- | --- |
| `bash` subprocess | Sandbox-reserved & host safe base vars → Per-user `env.json` (permitted skills + extra keys) → `WEFT_BASH_ENV_PASS` (OS env → `./.env`) |
| MCP server (`stdio`, `sse`, `streamable-http`) | Per-user `env.json` (declared `user_env:` keys only) → OS env → `./.env` (plus safe sandbox base vars for `stdio`) |

- **Key Policy & Blocklist**: Variable names must match POSIX `[A-Za-z_][A-Za-z0-9_]*` (≤ 128 chars). Reserved sandbox keys (`PATH`, `HOME`, `PWD`, `SHELL`, `USER`, `LOGNAME`, `TMPDIR`, `TEMP`, `TMP`, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_RUNTIME_DIR`, `XDG_STATE_HOME`), `WEFT_*` control variables, dynamic loader variables (`LD_*`, `DYLD_*`, `GLIBC_TUNABLES`), and shell/interpreter injection variables (`ENV`, `BASH_ENV`, `IFS`, `CDPATH`, `GCONV_PATH`, `SHELLOPTS`, `BASHOPTS`, `PS4`, `PROMPT_COMMAND`, `ZDOTDIR`, `BASH_FUNC_*`, `PYTHONSTARTUP`, `NODE_OPTIONS`, `PERL5OPT`, `RUBYOPT`, `JAVA_TOOL_OPTIONS`, `_JAVA_OPTIONS`, `JDK_JAVA_OPTIONS`, `HOSTALIASES`, `LOCPATH`, `NLSPATH`) are always rejected.
- **Masking & Secret Hygiene**:
  - Unified rune-aware masking: values ≤ 8 runes render as `****`; 9–15 runes render as `first2…last2`; ≥ 16 runes render as `first4…last4`. Setting `secret: false` shows the value unmasked only in `/env` and `weft env list` (storage remains `0600`, and `/set` confirmations always mask).
  - `/set` is intercepted before reaching the LLM: never written to `session.jsonl`, never saved to TUI `.history` (for any whitespace separator), and TUI system block titles redact the command to `/set`. Invalid key errors never echo the raw input token.
  - **Group chats**: IM group chats map to a shared group principal (`<channel>_chat_<chat_id>`), so `/set` in a group applies to the shared group workspace and immediately warns users to recall their message and run `/set` in a DM for personal credentials.

---

## 3. Multi-User Isolation and Session Storage

Every user principal (defaulting to `cli`, switchable via `--user <id>` or `WEFT_USER`) gets an isolated directory tree under `./data/users/<user>/`:

- `workspace/` — User working directory (`0700`) created automatically on first run (inbound channel files are staged under `workspace/inbox/`).
- `home/` — Per-user `HOME` directory (`0700`, created only when Linux multi-UID isolation is active) for caches/dotfiles (`.cache`, `.config`, `.gitconfig`) without cluttering `workspace/`.
- `tmp/` — Per-user `TMPDIR` (`0700`, created only when Linux multi-UID isolation is active).
- When UID isolation is inactive (e.g. macOS, non-root Linux, or `--isolation off`), host `HOME`, `TMPDIR`, and `XDG_*` variables are preserved unchanged while secret scrubbing and `os.OpenRoot` workspace confinement remain active.
- `env.json` — Per-user environment variables (`0600`, root-owned, synchronized via `.env.lock`).
- `user.yaml` — Optional per-user metadata (`0600`, root-owned).
- `.history` — TUI prompt input history (`0600`, root-owned; `/set` commands are never persisted).
- `sessions/<session-id>/` — Self-contained session directory (`0700`, root-owned):
  - `session.jsonl` — Append-only event log (`0600`, `meta`, `message`, `agent_switch`, `usage`).
  - `assets/` — Binary image attachments stored by `sha256[:16]` + extension with per-session deduplication (up to 20 MiB per asset).

### Single-Container Kernel-Enforced User Isolation

`weft` provides strong multi-user isolation inside a **single standard container** (no `docker.sock`, no `--privileged`, no sidecar daemon):

1. **Go `os.OpenRoot` Filesystem Confinement (always active)**:
   - Built-in file tools (`read_file`, `write_file`, `edit_file`, `glob`, `grep`), channel file delivery (`channel__send_file`, `channel__send_image`), and `bash`'s `workdir` operate strictly through Go's `os.OpenRoot` handles (`openat2(RESOLVE_BENEATH)` on Linux).
   - Writes are confined to the active user's `workspace/`; reads extend only to `workspace/` and the active agent's permitted `./skills/<name>/` directories (read-only; channel file senders restrict reads strictly to `workspace/`). Both `..` traversal and symlink escapes pointing to other users' workspaces or `.env` are rejected by the OS kernel.
2. **Linux Multi-UID OS Isolation (`--isolation auto | strict | off`, env `WEFT_ISOLATION`)**:
   - Automatically activates in `auto` mode when running on Linux as UID 0 (default in Docker containers); set `WEFT_ISOLATION=strict` to fail fast if UID isolation cannot be enforced.
   - Assigns each user a persistent, collision-free Linux UID/GID (`20000..60000`, stored in `data/users/.uidmap.json` with `flock` synchronization).
   - Hardens directory and file permissions on startup (`HardenRoot` also sweeps pre-existing `data/users/*` directories so migrated or host-mounted user trees are never world-accessible before first access):
     - Root secrets & configs: `.env` (`0600`), `models/` & `agents/` & `mcp_servers/` & `channels/` & `data/channels/` (`0700 root:root`).
     - Traversal-only parents: weft root, `data/`, `data/users/`, and `skills/` (`0711 root:root` — traverse-only, no directory listing); `data/users/.uidmap.json` & `.uidmap.lock` & `.prepare-*.lock` (`0600 root:root`).
     - Per-user root: `data/users/<user>/` (`0710 root:<user-gid>` — blocks cross-user traversal even if a user runs `chmod 777` inside their workspace), `env.json` & `.env.lock` & `user.yaml` & `.user.lock` & `.history` (`0600 root:root`), `sessions/` (`0700 root:root`), and `workspace/`/`home/`/`tmp/` (`0700 <uid>:<gid>`).
   - Spawns `bash` and `stdio` MCP servers via `syscall.Credential` under the user's non-root UID/GID with cleared supplementary groups (zero Linux capabilities) and `umask 0077` (for `bash`). `bash` runs with the allowlisted base env + `WEFT_BASH_ENV_PASS` + scoped per-user skill env; `stdio` MCP servers run with the clean base env + only their configured `env:` and declared `user_env:` (never inheriting `WEFT_BASH_ENV_PASS` or unrelated user keys). Files created via `write_file`/`edit_file` are `f.Chown`ed on the open descriptor to `<uid>:<gid>` so user `bash` processes own them cleanly.

### Key Storage Guarantees

- **No inline Base64 in JSONL**: Image parts are written to `assets/` before appending to `session.jsonl`; the log records only portable relative `asset_path` metadata.
- **Lazy hydration**: Resuming or listing sessions never loads binary image bytes from disk. Images are hydrated into memory only right before sending messages to a `vision: true` model.
- **Lightweight listing**: `weft sessions` and `/sessions` scan session metadata and counts without deserializing full message bodies.
- **Atomic cleanup**: Deleting a session (`weft sessions delete <id>`) removes the entire session directory along with its `assets/`.
- **Interrupt-safe history**: If a turn is cancelled mid-tool-loop, `weft` persists synthetic error `tool_result` entries for unfinished tool calls so the conversation remains valid for subsequent API calls across all providers (preventing HTTP 400 history corruption).

---

## 4. Prompt Assembly and Strong Model Binding

Each agent in `./agents/<name>.md` is **strictly bound** to its configured `model:` (or the model marked `default: true` when omitted). Runtime model switching independent of an agent is intentionally disallowed to keep behavior deterministic per role.

System prompts are assembled in deterministic order:

1. `<runtime_context>` — Active user, working directory, OS/arch, current date, active agent, and bound model capabilities.
2. Agent Markdown body (`./agents/<name>.md`).
3. Optional model Markdown addendum (`./models/<name>.md` body, if non-empty).
4. `<available_skills>` — Progressive-disclosure summary (`name`, `description`, file path, and declared `user_env` names) of skills permitted by the agent (when `model.tools` and `load_skill` are enabled). Full instructions and `[SET]`/`[NOT SET]` status are loaded on demand via `load_skill`.
5. `<available_agents>` — Summary of subagents permitted by the agent's `subagents:` field (when `model.tools` and `delegate_agent` are enabled), callable via `delegate_agent`.
6. `<mcp_servers>` — For active MCP servers (when `model.tools` is enabled): sanitized `./mcp_servers/<name>.md` Markdown guidance and server-advertised `initialize` instructions (bounded to 8 KiB); for servers deferred due to missing required `user_env` (`UnavailableMCP`), setup hints instructing the user to run `/set` in a DM or `weft env set`; for servers whose connection failed (`FailedMCP`), a concise auth-redacted error notice so the agent can inform the user instead of calling broken tools or aborting the entire turn.
7. `<approval_workflow>` — When the agent configures `approval_users` and `request_approval` is allowed, concise guidance instructing the agent to request explicit approver sign-off before executing sensitive operations.
8. `<channel_context>` — When running inside a channel (`weft serve`), stable channel capabilities, formatting rules, exposed `channel__*` tools, and the Markdown body of `./channels/<name>.md` (per-message sender/quote/attachment metadata is attached to the user message to preserve prefix prompt caching).

---

## 5. Multi-Protocol LLM Layer

`weft` implements native HTTP + SSE clients directly on Go's standard library (zero external LLM SDK dependencies), with a streaming SSE reader (`bufio.Reader`, capped at 32 MiB per event) and pre-stream exponential backoff retries on transient HTTP statuses (`429`, `500`, `502`, `503`, `504`, `529`, honoring `Retry-After`).

| Protocol (`provider`) | Endpoint | Notes |
| --- | --- | --- |
| `openai` | `<url>/chat/completions` | OpenAI Chat Completions; compatible with DeepSeek, OpenRouter, Groq, xAI, Mistral, Ollama, vLLM, and proxies. Uses `max_completion_tokens` for `api.openai.com` (and omits `temperature`/`top_p` on official reasoning models) and `max_tokens` elsewhere. |
| `openai-responses` | `<url>/responses` | OpenAI Responses API with `instructions`, `reasoning` (`effort` + `summary: auto`), and function calls; omits `temperature`/`top_p` on official reasoning models. |
| `anthropic` | `<url>/v1/messages` | Anthropic Messages API; preserves `thinking.signature` and `redacted_thinking` across turns; supports both `budget_tokens` and adaptive `output_config.effort`; omits `temperature`/`top_p` when thinking is enabled. |
| `gemini` | `<url>/models/<model>:streamGenerateContent?alt=sse` | Google Gemini API; preserves `thinkingConfig` (`thinkingBudget` / `thinkingLevel`) and `thoughtSignature` across multi-turn tool calls; resolves local `$ref`/`$defs`, flattens nullable `anyOf`/`oneOf`, and strips unsupported JSON Schema keys (`$schema`, `additionalProperties`, etc.). |

### Multimodal Vision Protection

- Explicit user image attachments fail fast when the active agent's bound model has `vision: false`.
- `read_file` returns a friendly tool error instead of raw bytes if a non-vision model tries to read an image.
- Historical images in a resumed session are automatically downgraded to descriptive text placeholders when sent to a `vision: false` model.

---

## 6. Tools and Approval Policy

### Built-In Workspace Tools

| Tool | Mutating | Description |
| --- | --- | --- |
| `read_file` | No | Reads text files (1-based `offset`/`limit`, UTF-8 safe line truncation), directory listings, or images (`png`/`jpeg`/`webp`/`gif` when `vision: true`). |
| `glob` | No | Recursive file search supporting `*` and `**` wildcards (skips `.git` and `node_modules` by default). |
| `grep` | No | Regular-expression search across text files (skips binary files, supports `glob` filter and `ignore_case`). |
| `write_file` | **Yes** | Atomically creates or overwrites a text file via temp-file + rename, creating parent directories automatically. |
| `edit_file` | **Yes** | Exact text replacement requiring a unique match by default (`replace_all: true` optional), written atomically preserving permissions. |
| `bash` | **Yes** | Runs `/bin/sh -c` in an isolated process group (`Setpgid: true`), kills the entire process group on timeout/cancel, and captures output in a constant-memory, UTF-8 aligned head+tail buffer (32 KiB max). |
| `load_skill` | No | Loads full `SKILL.md` instructions, companion file listing, and `[SET]`/`[NOT SET]` status for declared `user_env` variables. |
| `delegate_agent` | No | Delegates a focused subtask to a permitted subagent in an isolated loop (guarded by max recursion depth `3`). |
| `request_approval` | No | *(Exposed only when agent configures `approval_users`)* Sends a separate interactive approval card directly to each configured approver (`approval_users`) and waits for an authorized one-shot Approve/Deny decision before sensitive operations. |

### Dynamic Channel Tools (`weft serve`)

When serving IM or HTTP channels, `weft` registers only the `channel__*` tools actually supported by the active channel driver (subject to the bound agent's `tools` / `disallowed_tools` filters). All channel tools are non-mutating, and file/image senders read strictly inside the user's `workspace/` via `sandbox.FS` (never `./skills/` or outside workspace; 20 MiB cap):

| Tool | Exposed On | Description |
| --- | --- | --- |
| `channel__send_file` | Feishu, WeCom, DingTalk, HTTP | Sends a workspace file to the active chat (or emits `file_delivered` with `path` on HTTP). |
| `channel__send_image` | Feishu, WeCom, DingTalk, HTTP | Sends a workspace image (`PNG`/`JPEG`/`WebP`/`GIF`) to the active chat. |
| `channel__read_history` | Feishu | Fetches recent messages (default 20, max 50) from the active thread or chat. |
| `channel__react` | Feishu | Adds an emoji reaction (e.g. `THUMBSUP`, `OK`, `DONE`) to a message. |
| `channel__feishu_send_card` | Feishu | Sends a structured Card JSON 2.0 card with colored header and Markdown body. |
| `channel__feishu_list_members` | Feishu (groups only) | Lists group chat members (`open_id` and display name, default 50, max 100). |
| `channel__wecom_send_card` | WeCom | Sends a WeCom `text_notice` `template_card` with optional emphasis metric, key-value fields, and link. |
| `channel__dingtalk_send_card` | DingTalk | Sends a structured DingTalk Markdown card or single-button `sampleActionCard`. |

### Approval Policy

Mutating tools (`write_file`, `edit_file`, `bash`, plus mutating MCP tools per each server's `approval` policy) are governed by approval mode:

- **CLI / TUI (`--approval` / `WEFT_APPROVAL`)**:
  - `ask` (default on interactive TTY) — Prompts interactively (`y` allow once, `a` always allow tool for session, `n` deny).
  - `auto` (or `-y` / `--yes`) — Auto-approves mutating tools without prompting.
  - `readonly` (default when stdin is not a TTY: piped `weft chat`, non-TTY `weft run`, non-TTY `weft setup`) — Denies all mutating tools while keeping read-only tools enabled.
- **Multi-Channel Daemon (`weft serve`, configured per channel via `approval` / `dm_approval` / `group_approval`)**:
  - `ask` (default) uses an asynchronous `ApprovalBroker`: Feishu sends a Card JSON 2.0 interactive button card, WeCom sends a `button_interaction` `template_card`, DingTalk sends an interactive Stream card (when `approval_card_template_id` is configured) or a zero-template Markdown prompt resolved via chat reply (`y`/`a`/`n` or `/approve`/`/deny`), and HTTP SSE emits an `approval_required` event resolved via `POST <prefix>/runs/{run_id}/approvals/{approval_id}`.
  - Three decisions are supported: **once** (`once`), **always for this session** (`session`, persisted in `./data/channels/<name>/approvals.json` and cleared on `/new`), or **deny** (`deny`).
  - Unresolved prompts expire after `approval_timeout` (default `5m`) or cancel immediately on `/stop` / `DELETE /runs/{run_id}`—automatically patching Feishu/DingTalk cards, posting timeout/cancel notices in WeCom/DingTalk, or emitting `approval_timeout` / `approval_canceled` SSE events on HTTP.
  - DM approvals always require `operator == requester`; group approvals default to requester-only unless `approval_users` is configured.
- **Agent-Initiated Sensitive-Operation Approvals (`approval_users` + `request_approval`)**:
  - Independent of the channel's `approval` mode (`ask` / `auto` / `readonly`), any agent (or delegated subagent) that configures `approval_users` in `./agents/<name>.md` exposes `request_approval(title, reason, details?)`.
  - Calling `request_approval` delivers a separate one-shot interactive card directly to each configured approver (Feishu DM Card 2.0, WeCom DM `template_card`, DingTalk DM card/Markdown prompt, or HTTP SSE `approval_required` with `kind: "agent"`), strictly validates that the responding operator is in `agent.approval_users` (never sticky, never wildcard), updates sibling cards upon resolution/timeout/cancellation, and returns `APPROVED` or `DENIED` to the agent.

---

See also: [Configuration Reference](./configuration.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
