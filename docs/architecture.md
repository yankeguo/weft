# Architecture & Design

English | [简体中文](./architecture.zh.md) · [Back to README](../README.md)

`weft` is designed around a small set of strict operational contracts so that agent configurations remain version-controllable, inspectable, and straightforward to deploy inside containers.

---

## 1. Single-Root Contract & Containerization

`weft` always starts from a **weft root directory** containing `./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, or `./channels/`.

```text
<weft-root>/                      # Startup directory (e.g. WORKDIR /weft)
├── .env                          # Optional local secrets (never committed to git)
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
    │       ├── dedup.json        # Recent processed message IDs
    │       └── approvals.json    # Sticky session tool approvals
    └── users/
        ├── cli/
        │   ├── workspace/        # Process cwd automatically switches here at startup
        │   └── sessions/
        │       └── <session-id>/
        │           ├── session.jsonl
        │           └── assets/
        └── <user>/               # Identical layout for external / channel users
            ├── workspace/
            └── sessions/...
```

### Startup Working Directory Behavior

- During normal CLI/TUI execution (`weft`, `weft chat`, `weft run`), `weft` loads configuration from the startup root, resolves `./data/users/<user>/workspace/`, and calls `os.Chdir` into that workspace directory so file tools and shell commands operate inside the user's sandboxed workspace by default.
- The original startup root directory is retained in memory, so `/reload` always re-reads `./models/`, `./agents/`, `./skills/`, `./mcp_servers/`, and `./.env` from the weft root even after changing into the workspace (and cleanly resets cached MCP connections).
- In `weft setup` mode, `weft` operates directly on the weft root directory so the setup assistant can inspect and edit configuration files in place without creating `./data/users/` sessions.
- In `weft serve` daemon mode, `weft` serves multiple users and multiple channels (including multiple instances of the same channel type, e.g. `feishu-1` → `agent1`, `feishu-2` → `agent2`, `wecom-1` → `agent3`) concurrently without changing the process working directory; every turn runs with its own per-user/per-group `sandbox.FS` (`os.OpenRoot`), `UserIsolation`, hot MCP pool, and per-channel persistent state under `data/channels/<channel-name>/` (`threads.json`, `dedup.json`, `approvals.json`).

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

VOLUME ["/weft/data"]
ENTRYPOINT ["/usr/local/bin/weft"]
```

Inject API keys via container environment variables at runtime (process environment variables always override `./.env`).

### Built-in PID 1 Zombie Reaper & Signal Forwarder

When `weft` runs as the container's main process (`PID 1` on Linux, e.g. `ENTRYPOINT ["/usr/local/bin/weft"]`), it automatically acts as a lightweight built-in init supervisor (no external `tini` or `dumb-init` required):

- Re-executes itself as a supervised child PID so Go's `os/exec.Cmd.Wait` never races with PID 1 zombie reaping.
- Continuously reaps all orphaned zombie processes reparented to PID 1 via `SIGCHLD` + non-blocking `wait4(-1, WNOHANG)`.
- Forwards container signals (`SIGTERM`, `SIGINT`, `SIGHUP`, `SIGQUIT`, `SIGUSR1`, `SIGUSR2`, `SIGWINCH`) cleanly to the child process, hands over the controlling TTY foreground process group for interactive `docker run -it` sessions (avoiding duplicate `Ctrl+C`), and exits with the child's exact POSIX exit status.

---

## 2. Secret Isolation

- Configuration files support `${VAR}`, `${VAR:-default}`, and `${VAR-default}` interpolation (with `$$` escaping a literal `$`).
- Lookup order is **OS environment variables first**, falling back to `./.env` in the weft root.
- `./.env` is parsed strictly into an in-memory map for config expansion—it is **never** merged into `os.Environ()`.
- Sandboxed `bash` tool subprocesses run with a strict **allowlist environment** (`PATH`, per-user `HOME`/`TMPDIR`, locale/proxy/toolchain variables)—API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, etc.), `.env` values, and `WEFT_*` control variables are never inherited by default. When skills require external service credentials in `bash`, operators can explicitly allowlist variable names or glob patterns via `WEFT_BASH_ENV_PASS` (e.g. `WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*`, resolved from OS env with fallback to `./.env`; `WEFT_*`, reserved sandbox variables, and loader/shell injection variables such as `LD_*`, `DYLD_*`, `ENV`, `BASH_ENV`, `IFS`, `CDPATH`, `GCONV_PATH` are always blocked).
- `weft check` and `weft setup` warn when model or MCP files appear to contain hardcoded secrets (`sk-`, `AIza`, `xai-`, `gsk_`, `ghp_`, `github_pat_`, `glpat-`, `xoxb-`, `Bearer `, etc.) or reference unset environment variables, and validate `WEFT_BASH_ENV_PASS` / `WEFT_APPROVAL` / `--isolation strict` readiness.

---

## 3. Multi-User Isolation & Session Storage

Every user principal (defaulting to `cli`, switchable via `--user <id>` or `WEFT_USER`) gets an isolated directory tree under `./data/users/<user>/`:

- `workspace/` — User working directory (`0700`) created automatically on first run.
- `home/` — Per-user `HOME` directory (`0700`, created only when Linux multi-UID isolation is active) for caches/dotfiles (`.cache`, `.config`, `.gitconfig`) without cluttering `workspace/`.
- `tmp/` — Per-user `TMPDIR` (`0700`, created only when Linux multi-UID isolation is active).
- When UID isolation is inactive (e.g. macOS, non-root Linux, or `--isolation off`), host `HOME`, `TMPDIR`, and `XDG_*` variables are preserved unchanged while secret scrubbing and `os.OpenRoot` workspace confinement remain active.
- `user.yaml` — Optional per-user metadata (`0600`, root-owned).
- `sessions/<session-id>/` — Self-contained session directory (`0700`, root-owned):
  - `session.jsonl` — Append-only event log (`0600`, `meta`, `message`, `agent_switch`, `usage`).
  - `assets/` — Binary image attachments stored by `sha256[:16]` + extension with per-session deduplication (up to 20 MiB per asset).

### Single-Container Kernel-Enforced User Isolation

`weft` provides strong multi-user isolation inside a **single standard container** (no `docker.sock`, no `--privileged`, no sidecar daemon):

1. **Go `os.OpenRoot` Filesystem Confinement (always active)**:
   - Built-in file tools (`read_file`, `write_file`, `edit_file`, `glob`, `grep`) and `bash`'s `workdir` operate strictly through Go's `os.OpenRoot` handles (`openat2(RESOLVE_BENEATH)` on Linux).
   - Writes are confined to the active user's `workspace/`; reads extend only to `workspace/` and the active agent's permitted `./skills/<name>/` directories (read-only). Both `..` traversal and symlink escapes pointing to other users' workspaces or `.env` are rejected by the OS kernel.
2. **Linux Multi-UID OS Isolation (`--isolation auto | strict | off`, env `WEFT_ISOLATION`)**:
   - Automatically activates in `auto` mode when running on Linux as UID 0 (default in Docker containers); set `WEFT_ISOLATION=strict` to fail fast if UID isolation cannot be enforced.
   - Assigns each user a persistent, collision-free Linux UID/GID (`20000..60000`, stored in `data/users/.uidmap.json` with `flock` synchronization).
   - Hardens directory permissions: `.env` (`0600`), `models/` & `agents/` & `mcp_servers/` & `channels/` & `data/channels/` & `sessions/` (`0700 root:root`), `data/` & `data/users/` & `skills/` (`0711 root:root` — traverse-only, no directory listing), `data/users/<user>/` (`0710 root:<user-gid>` — blocks cross-user traversal even if a user runs `chmod 777` inside their workspace), and `workspace/`/`home/`/`tmp/` (`0700 <uid>:<gid>`).
   - Spawns `bash` and `stdio` MCP servers via `syscall.Credential` under the user's non-root UID/GID with cleared supplementary groups (zero Linux capabilities), `umask 0077`, and a scrubbed allowlist environment (with `stdio` MCP servers receiving only their configured `env:` overrides on top). Files created via `write_file`/`edit_file` are `f.Chown`ed on the open descriptor to `<uid>:<gid>` so user `bash` processes own them cleanly.

### Key Storage Guarantees

- **No inline Base64 in JSONL**: Image parts are written to `assets/` before appending to `session.jsonl`; the log records only portable relative `asset_path` metadata.
- **Lazy hydration**: Resuming or listing sessions never loads binary image bytes from disk. Images are hydrated into memory only right before sending messages to a `vision: true` model.
- **Lightweight listing**: `weft sessions` and `/sessions` scan session metadata and counts without deserializing full message bodies.
- **Atomic cleanup**: Deleting a session (`weft sessions delete <id>`) removes the entire session directory along with its `assets/`.
- **Interrupt-safe history**: If a turn is cancelled mid-tool-loop, `weft` persists synthetic error `tool_result` entries for unfinished tool calls so the conversation remains valid for subsequent API calls across all providers.

---

## 4. Prompt Assembly & Strong Model Binding

Each agent in `./agents/<name>.md` is **strictly bound** to its configured `model:` (or the model marked `default: true` when omitted). Runtime model switching independent of an agent is intentionally disallowed to keep behavior deterministic per role.

System prompts are assembled in deterministic order:

1. `<runtime_context>` — Active user, working directory, OS/arch, current date, active agent, and bound model capabilities.
2. Agent Markdown body (`./agents/<name>.md`).
3. Optional model Markdown addendum (`./models/<name>.md` body, if non-empty).
4. `<available_skills>` — Progressive-disclosure summary (`name`, `description`, path) of skills permitted by the agent (when `model.tools` and `load_skill` are enabled). Full instructions are loaded on demand via `load_skill`.
5. `<available_agents>` — Summary of subagents permitted by the agent's `subagents:` field (when `model.tools` and `delegate_agent` are enabled), callable via `delegate_agent`.
6. `<mcp_servers>` — Usage guidance from `./mcp_servers/<name>.md` Markdown bodies and server-advertised `initialize` instructions for active MCP servers (when `model.tools` is enabled).
7. `<channel_context>` — When running inside a channel (`weft serve`), stable channel capabilities, formatting rules, exposed `channel__*` tools, and the Markdown body of `./channels/<name>.md` (per-message sender/quote/attachment metadata is attached to the user message to preserve prefix prompt caching).

---

## 5. Multi-Protocol LLM Layer

`weft` implements native HTTP + SSE clients directly on Go's standard library (zero external LLM SDK dependencies), with a streaming SSE reader (`bufio.Reader`, capped at 32 MiB per event) and pre-stream exponential backoff retries on transient HTTP statuses (`429`, `500`, `502`, `503`, `504`, `529`, honoring `Retry-After`).

| Protocol | Endpoint | Notes |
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

## 6. Built-In Tools & Approval Policy

| Tool | Mutating | Description |
| --- | --- | --- |
| `read_file` | No | Reads text files (1-based `offset`/`limit`, UTF-8 safe line truncation), directory listings, or images (`png`/`jpeg`/`webp`/`gif` when `vision: true`). |
| `glob` | No | Recursive file search supporting `*` and `**` wildcards (skips `.git` and `node_modules` by default). |
| `grep` | No | Regular-expression search across text files (skips binary files, supports `glob` filter and `ignore_case`). |
| `write_file` | **Yes** | Atomically creates or overwrites a text file via temp-file + rename, creating parent directories automatically. |
| `edit_file` | **Yes** | Exact text replacement requiring a unique match by default (`replace_all: true` optional), written atomically preserving permissions. |
| `bash` | **Yes** | Runs `/bin/sh -c` in an isolated process group (`Setpgid: true`), kills the entire process group on timeout/cancel, and captures output in a constant-memory head+tail buffer (32 KiB max). |
| `load_skill` | No | Loads full `SKILL.md` instructions and companion file listing for a permitted skill. |
| `delegate_agent` | No | Delegates a focused subtask to a permitted subagent in an isolated loop (guarded by max recursion depth `3`). |

Mutating tools (`write_file`, `edit_file`, `bash`, plus mutating MCP tools per each server's `approval` policy) are governed by `--approval` / `WEFT_APPROVAL`:

- `ask` (default on TTY) — Prompts interactively (`y` allow once, `a` always allow tool for session, `n` deny).
- `auto` (or `-y` / `--yes`) — Auto-approves mutating tools without prompting.
- `readonly` (default for non-TTY `weft run` / `weft setup`) — Denies all mutating tools while keeping read-only tools enabled.

---

See also: [Configuration Reference](./configuration.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
