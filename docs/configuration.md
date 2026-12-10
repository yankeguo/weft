# Configuration Reference

English | [简体中文](./configuration.zh.md) · [Back to README](../README.md)

All `weft` configuration lives in plain Markdown files with YAML front matter under the weft root directory, plus an optional `./.env` file for local secrets.

---

## 1. Models (`./models/<name>.md`)

The relative file path under `./models/` without the `.md` extension becomes the model name. Nested subdirectories are supported (e.g., `./models/openai/gpt-5.md` registers model name `openai/gpt-5`).

### Example

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com   # Optional; defaults to the provider's standard URL
model: claude-sonnet-4-6         # Upstream model ID (defaults to filename if omitted)
api_key: ${ANTHROPIC_API_KEY}    # Supports ${VAR} and ${VAR:-default}; omit for local unauthenticated models
headers: {}                      # Optional extra HTTP headers (supports ${VAR} expansion)
timeout: 5m                      # Go duration string (default: 5m)
default: true                    # Marks this model as the fallback default for agents without model:
vision: true                     # Image input support (default: false)
tools: true                      # Function/tool calling support (default: true)
streaming: true                  # SSE streaming support (default: true)
context_window: 200000           # Context window metadata
max_tokens: 16384                # Max output tokens per call
thinking:                        # Accepts scalar shorthand (`thinking: high`) or mapping
  enabled: true
  effort: medium                 # none | minimal | low | medium | high | xhigh | max
  budget_tokens: 0               # Optional explicit thinking budget (Anthropic / Gemini 2.5)
  include_thoughts: true         # Stream reasoning text to UI (default: true)
temperature: 0.7                 # Optional (omitted on Anthropic with thinking and official OpenAI reasoning models)
top_p: 0.95                      # Optional
stop: []                         # Optional stop sequences
extra_body: {}                   # Arbitrary top-level JSON fields merged into upstream requests
---
(Optional) Markdown body appended to the System Prompt whenever this model is active.
```

### Field Notes

- **Aliases**: `protocol` is accepted as an alias for `provider`; `base_url` for `url`; `images` for `vision`; `reasoning_effort` as a shorthand when `thinking` is unset. Capability fields may also be grouped under `capabilities: { vision, images, tools, streaming, thinking }`, with top-level keys taking precedence.
- **Default provider URLs** (used when `url` is omitted):
  - `openai`, `openai-responses`: `https://api.openai.com/v1`
  - `anthropic`: `https://api.anthropic.com`
  - `gemini`: `https://generativelanguage.googleapis.com/v1beta`
- **`thinking` shorthand**:
  - `thinking: false` / `none` / `off` → disabled
  - `thinking: true` / `on` → enabled
  - `thinking: minimal | low | medium | high | xhigh | max` → enabled with that effort
- **`default: true`**: At most one model should be marked `default: true`. Agents that omit `model:` automatically bind to the default model.

---

## 2. Agents (`./agents/<name>.md`)

The relative file path under `./agents/` without `.md` becomes the agent name. The Markdown body serves as the agent's primary system prompt.

### Example

```markdown
---
default: true                    # Marks this agent as the default when --agent is omitted
description: General-purpose engineering assistant.
model: claude-sonnet             # Strongly bound model name from ./models/ (omit to use default model)
thinking: medium                 # Optional: overrides bound model's thinking configuration
temperature: 0.3                 # Optional: overrides bound model's temperature
max_turns: 50                    # Max tool-calling iterations per user turn (default: 50)
tools:                           # Optional allowlist; omit or ["*"] for all tools (supports globs like mcp__github__*)
  - "*"
disallowed_tools: []             # Optional denylist applied after tools (glob-capable)
skills:                          # Optional skill allowlist; omit or ["*"] for all discovered skills
  - "*"
mcp_servers:                     # Optional MCP server allowlist; omit or ["*"] for all enabled; [] disables all
  - "*"
subagents:                       # Agents this agent may delegate to via delegate_agent (default: none)
  - reviewer
---
You are a pragmatic engineering assistant.

- Prefer reading files and verifying facts before making claims.
- Keep changes minimal, clean, and well-tested.
```

### Resolution & Permission Rules

- **Default agent resolution order**: explicit `--agent <name>` → agent with `default: true` → `./agents/default.md` → built-in fallback agent.
- **Built-in tool names** valid for `tools` / `disallowed_tools`: `read_file`, `write_file`, `edit_file`, `glob`, `grep`, `bash`, `load_skill`, `delegate_agent`, `*`, plus glob patterns matching MCP tools (`mcp__<server>__<tool>`, e.g. `mcp__github__*`) and channel tools (`channel__*`, e.g. `channel__send_file`, `channel__feishu_*`).
- **`disallowed_tools`** always overrides `tools`.
- **`mcp_servers`**: omitting the field or specifying `["*"]` connects all enabled servers from `./mcp_servers/`; specifying an empty list (`mcp_servers: []`) disables all MCP servers for this agent.
- **`subagents`** defaults to empty (no delegation). Setting `["*"]` permits delegating to any agent except itself.

---

## 3. Skills (`./skills/<name>/SKILL.md`)

`weft` follows the open Agent Skills directory convention with progressive disclosure:

```text
skills/
└── code-review/
    ├── SKILL.md                 # Required: front matter + actionable instructions
    ├── scripts/                 # Optional helper scripts
    ├── references/              # Optional reference documents
    └── assets/                  # Optional templates or static assets
```

### Example (`./skills/code-review/SKILL.md`)

```markdown
---
name: code-review                # Optional; defaults to directory name
description: Thorough pull-request and diff review checklist covering correctness, security, and maintainability.
metadata:
  owner: platform
---
# Code Review Procedure

1. Read modified files in full before commenting.
2. Check error handling, edge cases, and concurrency safety.
3. Reference `references/checklist.md` in this skill's base directory when auditing security-sensitive code.
```

At startup, only `name`, `description`, file location, and any declared `user_env` names are injected into `<available_skills>`. When relevant, the agent calls `load_skill(name)` to load the full `SKILL.md` body, companion file list, and `[SET]` / `[NOT SET]` status (never secret values) of any `user_env` variables.

### Per-User Environment Variables (`user_env`) in Skills

Skills that call external services with per-user credentials can declare `user_env` in `SKILL.md` front matter (supports shorthand `KEY: "hint"`, detailed `{hint, required, secret}` maps, or a list):

```markdown
---
name: upload-file
description: Upload local files to the internal file service and return a share URL.
user_env:
  UPLOAD_TOKEN: Obtain your personal token from https://upload-manager.example.com/access_keys
---
Upload files using:
`curl -H "X-API-Key: $UPLOAD_TOKEN" -F "file=@<path>" https://upload.example.com/api/upload`
```

- When `UPLOAD_TOKEN` is unset for the current user, `load_skill` informs the agent of the `hint` so it instructs the user to run `/set UPLOAD_TOKEN <value>`.
- `/set` persists values per user in `./data/users/<user>/env.json` (`0600 root:root`, never recorded in `session.jsonl` or sent to the LLM) and appends them to that user's sandboxed `bash` environment automatically. Reserved sandbox keys (`PATH`, `HOME`, etc.), loader/shell injection keys (`LD_*`, `DYLD_*`, `BASH_ENV`, etc.), and `WEFT_*` are always blocked.

---

## 4. MCP Servers (`./mcp_servers/<name>.md`)

The relative file path under `./mcp_servers/` without `.md` becomes the server name (supports nested subdirectories like `./mcp_servers/corp/jira.md`). Each file uses YAML front matter for transport and tool-filtering configuration, plus an optional Markdown body appended into `<mcp_servers>` in the system prompt whenever the server is active.

Three MCP transports are supported natively:

### Example 1: `stdio` (Local Subprocess)

```markdown
---
transport: stdio                 # stdio | sse | streamable-http
description: Local SQLite database inspector
command: npx
args:
  - "-y"
  - "@modelcontextprotocol/server-sqlite"
  - "app.db"
env:                             # Optional explicit env vars (supports ${VAR} from OS env > ./.env)
  SQLITE_API_TOKEN: ${SQLITE_API_TOKEN}
workdir: ""                      # Optional working directory (defaults to user workspace)
enabled: true                    # Optional (default: true)
timeout: 60s                     # Optional per-request timeout (default: 60s)
approval: ask                    # ask (default) | always | never
scope: user                      # user (default) | session (use session for stateful MCP servers)
tools: ["*"]                     # Optional remote tool allowlist (glob-capable)
disallowed_tools: []             # Optional remote tool denylist (glob-capable)
---
Use this server when inspecting or querying SQLite tables in the user's workspace.
```

### Example 2: `sse` (Legacy HTTP + SSE, 2024-11-05)

```markdown
---
transport: sse
description: Internal legacy MCP SSE endpoint
url: https://mcp.internal.example.com/sse
headers:
  Authorization: Bearer ${INTERNAL_MCP_TOKEN}
timeout: 60s
approval: ask
---
Prefer read-only queries before mutating internal records.
```

### Example 3: `streamable-http` (Modern Streamable HTTP, 2025-03-26 / 2025-06-18)

```markdown
---
transport: streamable-http
description: GitHub MCP server
url: https://api.githubcopilot.com/mcp/
headers:
  Authorization: Bearer ${GITHUB_MCP_TOKEN}
timeout: 60s
approval: ask
tools:
  - "get_*"
  - "list_*"
  - "search_*"
---
Use GitHub MCP tools for repository, issue, and pull-request lookups.
```

### MCP Field Notes

- **Aliases**: `type` / `protocol` are accepted as aliases for `transport`; `http` / `streamable_http` are accepted as aliases for `streamable-http`.
- **Tool naming**: Each exposed remote tool is registered as `mcp__<server>__<tool>` (non-alphanumeric characters normalized to `_`; truncated and disambiguated deterministically within 64 chars if needed).
- **Approval policy (`approval`)**:
  - `ask` (default): treats tools annotated with `annotations.readOnlyHint: true` (and not `destructiveHint: true`) as non-mutating and requires approval for all other tools.
  - `always`: marks all tools on this server as mutating (always asks in `ask` mode; blocked in `readonly` mode).
  - `never`: marks all tools on this server as read-only / non-mutating.
- **Connection scope (`scope`)**:
  - `user` (default): caches and reuses one live connection per `(server, user, workspace)` across sessions within a CLI/TUI process (avoids repeated cold starts for stateless servers).
  - `session`: isolates each connection per `(server, user, session)` and automatically closes the previous session's connection on `/new`, `/clear`, or `/resume` (recommended for stateful servers such as browser automation or in-memory REPLs).
- **Per-user credentials (`user_env`)**: MCP servers can also declare `user_env` with hints just like skills (and reference variables via `${MY_MCP_TOKEN}` or `$MY_MCP_TOKEN` in `headers`, `env`, `url`, or `args`; for `stdio`, declared `user_env` keys are also injected directly into the server's subprocess environment without leaking unrelated user tokens). If a required `user_env` variable is unset for the current user, `weft` skips connecting that server gracefully rather than failing the turn and instructs the agent to share the hint and `/set <KEY> <VALUE>` command; updating credentials via `/set` or `/unset` immediately refreshes cached connections for that user.
- **Linux multi-UID sandboxing**: In container mode, `stdio` MCP servers inherit the active user's non-root UID/GID, scrubbed allowlist base environment (plus only the server's explicit `env:` and declared `user_env:`), and isolated `workspace/` working directory, while `./mcp_servers/` is hardened to `0700 root:root`.
- **Testing**: Run `weft mcp tools <name>` to perform a live MCP handshake and list all discovered remote tools.

---

## 5. Channels (`./channels/<name>.md`)

The relative file path under `./channels/` without `.md` becomes the channel name. Each channel is **strictly bound to a single Agent** via `agent:` (falling back to the default agent when omitted), and you may run any number of channels of the same or different types side by side in a single `weft serve` process (e.g., `./channels/feishu-1.md` → `agent1`, `./channels/feishu-2.md` → `agent2`, `./channels/wecom-1.md` → `agent3`).

Each channel stores its runtime persistent state (thread-to-session bindings, message deduplication cache, and sticky session tool approvals) under `./data/channels/<channel-name>/` (`0700 root:root`), surviving container restarts cleanly.

### Example 1: Feishu / Lark (`type: feishu`, WebSocket Long Connection)

```markdown
---
type: feishu                     # feishu (alias: lark)
enabled: true
description: Feishu office assistant
mode: websocket                  # websocket (default, no public domain needed) | webhook
domain: feishu                   # feishu (default) | lark | custom http(s)://...
app_id: ${FEISHU_APP_ID}
app_secret: ${FEISHU_APP_SECRET}
agent: assistant                 # Strongly bound agent from ./agents/ (omit for default agent)
approval: ask                    # ask (interactive approval card) | auto | readonly
group_approval: ask              # Optional separate approval policy for group chats
group_policy: mention            # mention (default) | all | disabled
session_scope: thread            # thread (default) | chat
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # Optional group approver allowlist (defaults to requester)
streaming: true                  # CardKit v1 streaming card (falls back to PATCH card if needed)
---
Keep replies concise for Feishu mobile and desktop cards.
```

- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image`, `channel__read_history`, `channel__react`, `channel__feishu_send_card`, and (in group chats) `channel__feishu_list_members`.
- **Identity isolation**: DMs map to `<channel>_<open_id>` (1 user = 1 UID/workspace); group chats map to `<channel>_chat_<chat_id>`.

### Example 2: WeCom AI Bot (`type: wecom`, WebSocket Long Connection)

```markdown
---
type: wecom                      # wecom (aliases: wxwork, qiwei)
enabled: true
description: WeCom AI Bot assistant
ws_url: wss://openws.work.weixin.qq.com # Optional; defaults to official AI Bot WS endpoint
bot_id: ${WECOM_BOT_ID}
secret: ${WECOM_BOT_SECRET}
agent: assistant
approval: ask                    # ask (button_interaction template_card) | auto | readonly
group_approval: ask              # Optional separate approval policy for group chats
group_policy: mention            # mention (default) | all | disabled
allow_users: ["*"]
allow_chats: ["*"]
streaming: true                  # Native WeCom AI Bot streaming replies (msgtype: stream)
welcome_message: "Hello! How can I help you today?" # Optional reply for enter_chat event
---
Keep replies concise and stick to WeCom's supported Markdown subset.
```

- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image`, `channel__wecom_send_card` (`channel__read_history` and `channel__react` are intentionally omitted).
- **Platform notes**: Uses outbound WebSocket long connection (`aibot_subscribe` + 30s heartbeat)—no public domain or inbound Webhook URL needed. Supports 1-on-1 DMs and group `@` mentions, native streaming (`aibot_respond_msg`), AES-256-CBC inbound media decryption, chunked WebSocket media upload, and `template_card_event` approval callbacks. Each `bot_id` supports a single active WebSocket connection at a time.

### Example 3: Generic HTTP / SSE (`type: http`)

```markdown
---
type: http                       # http (aliases: sse, api)
enabled: true
description: Headless HTTP + SSE API channel
path_prefix: /channels/api
auth_token: ${WEFT_HTTP_TOKEN}
agent: default
approval: ask
streaming: true
---
```

- **Endpoints**: `POST <prefix>/turns` (SSE or JSON), `POST <prefix>/runs/{run_id}/approvals/{approval_id}`, `DELETE <prefix>/runs/{run_id}`, `POST/GET <prefix>/files`, `POST <prefix>/threads/reset`, plus shared `GET /healthz`.
- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image` (emits `file_delivered` SSE events).

---

## 6. Environment File (`./.env`)

`./.env` stores local development secrets in standard `KEY=VALUE` format (supports `#` comments, `export KEY=VALUE`, single/double quotes, and `\n`/`\r`/`\t` escapes inside double quotes).

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
```

- Always keep `.env` in `.gitignore` (and never hardcode raw secrets inside `./models/*.md`).
- Process environment variables always take precedence over `./.env`.
- `./.env` values are used only for in-memory config interpolation and are never passed to `bash` tool subprocesses by default (only variables explicitly opted in via `WEFT_BASH_ENV_PASS` are forwarded; `WEFT_*`, reserved sandbox variables, and loader/shell injection variables remain always blocked).

---

## 7. Configuration Validation (`weft check`)

Run `weft check` (or `/check` inside `weft setup`) to validate:

- YAML front matter syntax, supported `provider` values, valid HTTP(S) `url`, MCP `transport` / `approval` / `scope` / `command` / `url`, and channel `type` / `mode` / `approval` / `group_policy` / route uniqueness.
- Unresolved `${VAR}` references and likely hardcoded API keys or secrets (in `./models/*.md`, `./mcp_servers/*.md`, and `./channels/*.md`).
- Positive `timeout`, non-negative `context_window` / `max_tokens` / `max_turns` / `budget_tokens`, valid `temperature` / `top_p` ranges, and Anthropic `max_tokens > budget_tokens`.
- Missing default model when agents omit `model:`, multiple `default: true` declarations, valid glob syntax in `tools` / `disallowed_tools`, and unknown `model`, `tools`, `skills`, `mcp_servers`, or `subagents` cross-references.
- Missing skill `description` fields and duplicate skill names.
- `WEFT_BASH_ENV_PASS` glob syntax, `WEFT_APPROVAL` value, and `--isolation strict` host readiness (`weft check`).

---

See also: [Architecture & Design](./architecture.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
