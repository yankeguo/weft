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
- **Built-in tool names** valid for `tools` / `disallowed_tools`: `read_file`, `write_file`, `edit_file`, `glob`, `grep`, `bash`, `load_skill`, `delegate_agent`, `*`, plus glob patterns matching MCP tools (`mcp__<server>__<tool>`, e.g. `mcp__github__*`).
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

At startup, only `name`, `description`, and file location are injected into `<available_skills>`. When relevant, the agent calls `load_skill(name)` to load the full `SKILL.md` body and companion file list.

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
- **Linux multi-UID sandboxing**: In container mode, `stdio` MCP servers inherit the active user's non-root UID/GID, scrubbed allowlist base environment (plus only the server's explicit `env:` map), and isolated `workspace/` working directory, while `./mcp_servers/` is hardened to `0700 root:root`.
- **Testing**: Run `weft mcp tools <name>` to perform a live MCP handshake and list all discovered remote tools.

---

## 5. Environment File (`./.env`)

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

## 6. Configuration Validation (`weft check`)

Run `weft check` (or `/check` inside `weft setup`) to validate:

- YAML front matter syntax, supported `provider` values, valid HTTP(S) `url`, and valid MCP `transport` / `approval` / `scope` / `command` / `url` fields.
- Unresolved `${VAR}` references and likely hardcoded API keys or secrets (in `./models/*.md` api_key/headers and `./mcp_servers/*.md` env/headers/args).
- Positive `timeout`, non-negative `context_window` / `max_tokens` / `max_turns` / `budget_tokens`, valid `temperature` / `top_p` ranges, and Anthropic `max_tokens > budget_tokens`.
- Missing default model when agents omit `model:`, multiple `default: true` declarations, valid glob syntax in `tools` / `disallowed_tools`, and unknown `model`, `tools`, `skills`, `mcp_servers`, or `subagents` cross-references.
- Missing skill `description` fields and duplicate skill names.
- `WEFT_BASH_ENV_PASS` glob syntax, `WEFT_APPROVAL` value, and `--isolation strict` host readiness (`weft check`).

---

See also: [Architecture & Design](./architecture.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
