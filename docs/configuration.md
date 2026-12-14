# Configuration Reference

English | [简体中文](./configuration.zh.md) · [Back to README](../README.md)

All `weft` configuration lives in plain Markdown files with YAML front matter under the weft root directory, plus an optional `./.env` file for local secrets.

## Contents

- [1. Models (`./models/<name>.md`)](#1-models-modelsnamemd)
- [2. Agents (`./agents/<name>.md`)](#2-agents-agentsnamemd)
- [3. Skills (`./skills/<name>/SKILL.md`)](#3-skills-skillsnameskillmd)
- [4. MCP Servers (`./mcp_servers/<name>.md`)](#4-mcp-servers-mcp_serversnamemd)
- [5. Per-User Environment Variables (`user_env`)](#5-per-user-environment-variables-user_env)
- [6. Channels (`./channels/<name>.md`)](#6-channels-channelsnamemd)
  - [Common Channel Fields & Fail-Closed Access Rules](#common-channel-fields--fail-closed-access-rules)
  - [Feishu / Lark (`type: feishu`)](#feishu--lark-type-feishu)
  - [WeCom AI Bot (`type: wecom`)](#wecom-ai-bot-type-wecom)
  - [Generic HTTP / SSE (`type: http`)](#generic-http--sse-type-http)
- [7. Environment File (`./.env`)](#7-environment-file-env)
- [8. Configuration Validation (`weft check`)](#8-configuration-validation-weft-check)

---

## 1. Models (`./models/<name>.md`)

The relative file path under `./models/` without the `.md` extension becomes the model name. Nested subdirectories are supported (e.g., `./models/openai/gpt-5.md` registers model name `openai/gpt-5`).

### Example

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com   # Optional; defaults to the provider's standard URL
model: claude-sonnet-4-6         # Upstream model ID (defaults to filename if omitted)
api_key: ${ANTHROPIC_API_KEY}    # Supports ${VAR}, ${VAR:-default}, ${VAR-default}; omit for local models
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
- **`default: true`**: Mark at most one model `default: true`. Agents that omit `model:` automatically bind to the model marked `default: true` (at runtime, if no model is marked default, `weft` falls back to the first model lexicographically, while `weft check` emits a warning).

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
tools:                           # Optional allowlist; omit or ["*"] for all tools (supports globs)
  - "*"
disallowed_tools: []             # Optional denylist applied after tools (glob-capable)
skills:                          # Optional skill allowlist; omit or ["*"] for all discovered skills
  - "*"
mcp_servers:                     # Optional MCP server allowlist; omit or ["*"] for all enabled; [] disables all
  - "*"
subagents:                       # Agents this agent may delegate to via delegate_agent (default: none)
  - reviewer
approval_users: []               # Optional explicit approver user IDs (supports ${VAR}); exposes request_approval tool
---
You are a pragmatic engineering assistant.

- Prefer reading files and verifying facts before making claims.
- Keep changes minimal, clean, and well-tested.
```

### Resolution & Permission Rules

- **Default agent resolution order**: explicit `--agent <name>` (or channel's `agent:`) → agent with `default: true` → `./agents/default.md` → built-in fallback agent.
- **Tool names & globs** valid for `tools` / `disallowed_tools`:
  - Built-in tools: `read_file`, `write_file`, `edit_file`, `glob`, `grep`, `bash`, `load_skill`, `delegate_agent`, `request_approval`, `*`.
  - MCP tools: `mcp__<server>__<tool>` (e.g. `mcp__github__*`).
  - Channel tools: `channel__*` (e.g. `channel__send_file`, `channel__send_image`, `channel__read_history`, `channel__react`, `channel__feishu_*`, `channel__wecom_*`).
- **`disallowed_tools`** always overrides `tools`.
- **`mcp_servers`**: omitting the field or specifying `["*"]` connects all enabled servers from `./mcp_servers/`; specifying an empty list (`mcp_servers: []`) disables all MCP servers for this agent.
- **`subagents`** defaults to empty (no delegation). Setting `["*"]` permits delegating to any agent except itself.
- **`approval_users`** (optional list of explicit user IDs; supports `${VAR}` expansion; wildcard `"*"` is disallowed): when configured, automatically exposes the built-in `request_approval` tool and injects `<approval_workflow>` guidance into the system prompt. Calling `request_approval(title, reason, details?)` sends a **separate interactive approval card** directly to each listed approver (Feishu DM Card JSON 2.0, WeCom DM `button_interaction` `template_card`, or HTTP SSE `approval_required` event with `kind: "agent"`) and waits until an authorized approver clicks **Approve** or **Deny** (updating sibling approvers' cards automatically and failing closed if unresolved or timed out). Users can run `/whoami` (or `/id`) in chat to inspect their exact user ID.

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

- Standard optional Agent Skills metadata keys (`license`, `compatibility`, `allowed-tools`) are accepted without `weft check` warnings.
- At startup, only `name`, `description`, file location, and any declared `user_env` names are injected into `<available_skills>`.
- When relevant, the agent calls `load_skill(name)` to load the full `SKILL.md` body, companion file list, and `[SET]` / `[NOT SET]` status (checking both `./data/users/<user>/env.json` and `WEFT_BASH_ENV_PASS`, never exposing secret values) of declared `user_env` keys.
- To declare per-user credentials for a skill, add `user_env:` to `SKILL.md` front matter—see [Section 5 (`user_env`)](#5-per-user-environment-variables-user_env).

---

## 4. MCP Servers (`./mcp_servers/<name>.md`)

The relative file path under `./mcp_servers/` without `.md` becomes the server name (supports nested subdirectories like `./mcp_servers/corp/jira.md`). Each file uses YAML front matter for transport and tool-filtering configuration, plus an optional Markdown body appended into `<mcp_servers>` in the system prompt whenever the server is active.

Three MCP transports are supported natively with zero third-party SDK dependencies:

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
env:                             # Optional explicit env vars (${VAR} from OS env > ./.env, or declared user_env)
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

### Example 3: `streamable-http` with Per-User Credentials (`user_env`)

```markdown
---
transport: streamable-http
description: GitHub MCP server using each user's personal access token
url: https://api.githubcopilot.com/mcp/
user_env:
  GITHUB_PAT: "Create a fine-grained PAT at https://github.com/settings/tokens"
headers:
  Authorization: "Bearer ${GITHUB_PAT}"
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
  - `user` (default): caches and reuses one live connection per `(server, user, workspace)` across sessions within a process (avoids repeated cold starts for stateless servers).
  - `session`: isolates each connection per `(server, user, session)` and automatically closes the previous session's connection on `/new`, `/clear`, or `/resume` (recommended for stateful servers such as browser automation or in-memory REPLs).
- **Per-user credential expansion (`user_env`)**:
  - MCP template expansion covers **all six fields**: `command`, `workdir`, `url`, `args`, `env`, and `headers`.
  - Per-user values from `./data/users/<user>/env.json` are consulted **strictly for keys declared in that server's own `user_env:`** (preventing a user's `env.json` from hijacking system `${VAR}` placeholders or leaking tokens across MCP servers).
  - Supported syntaxes for declared `user_env` keys: `${VAR}`, `${VAR:-default}`, `${VAR-default}`, and bare `$VAR` (use `$$` for a literal dollar sign).
  - For `stdio` servers, declared `user_env:` keys are also auto-injected into the subprocess environment alongside `env:` (unrelated `env.json` keys and `WEFT_BASH_ENV_PASS` are never leaked into `stdio` MCP subprocesses).
  - **Avoid secret `user_env` in `stdio` `args:`**: On Linux, subprocess arguments are visible in `/proc/<pid>/cmdline`. Pass secrets via `env:` (or auto-injection) instead; `weft check` warns whenever a `secret: true` `user_env` key is referenced inside `stdio` `args:`.
  - **Graceful degradation & live refresh**: If any required `user_env` variable is unset for the current user, `weft` skips connecting that server (rather than failing the turn) and appends an onboarding hint under `<mcp_servers>` so the agent guides the user to run `/set <KEY> <VALUE>`. Other connection failures are surfaced in `<mcp_servers>` with URLs and credentials redacted. Updating values via `/set` / `/unset` immediately invalidates cached connections for that user, and external changes via `weft env set` are auto-detected on the next turn via an environment fingerprint.
- **Linux multi-UID sandboxing**: In container mode, `stdio` MCP servers inherit the active user's non-root UID/GID, scrubbed allowlist base environment, and isolated `workspace/` working directory, while `./mcp_servers/` is hardened to `0700 root:root`.
- **Testing**: Run `weft mcp tools <name>` (optionally with `-u <user>`) to perform a live MCP handshake and list all discovered remote tools.

---

## 5. Per-User Environment Variables (`user_env`)

Skills (`./skills/<name>/SKILL.md`) and MCP servers (`./mcp_servers/<name>.md`) can declare `user_env:` in YAML front matter whenever an integration requires **per-user** credentials or preferences (such as personal API tokens, GitLab/GitHub PATs, or upload keys) rather than shared deployment secrets in `./.env`.

### Supported Declaration Forms

`user_env` accepts three YAML forms:

```yaml
# Form 1: Shorthand map (KEY: "hint") — defaults to required: true, secret: true
user_env:
  UPLOAD_TOKEN: "Get your personal token at https://upload.example.com/access_keys"

# Form 2: Structured map (`description` is accepted as an alias for `hint`)
user_env:
  UPLOAD_TOKEN:
    hint: "Get your personal token at https://upload.example.com/access_keys"
    required: true    # default: true
    secret: true      # default: true (masked in /env and `weft env list`)
  UPLOAD_REGION:
    description: "Optional default upload region (e.g. us-east-1)"
    required: false
    secret: false     # non-secret values display in plaintext in /env and `weft env list`

# Form 3: Sequence (list of strings or objects; `key` is accepted as an alias for `name`)
user_env:
  - UPLOAD_TOKEN
  - name: UPLOAD_REGION
    hint: "Optional region"
    required: false
    secret: false
```

### Copy-Pasteable Skill Example (`./skills/upload-file/SKILL.md`)

```markdown
---
name: upload-file
description: Upload a workspace file to the internal file service and return a share URL.
user_env:
  UPLOAD_TOKEN: "Obtain your personal API key at https://upload.example.com/access_keys"
  UPLOAD_REGION:
    hint: "Optional region override (default: ap-east-1)"
    required: false
    secret: false
---
Upload files using:
`curl -fsS -H "X-API-Key: $UPLOAD_TOKEN" -F "file=@<path>" "https://upload.${UPLOAD_REGION:-ap-east-1}.example.com/api/upload"`
```

When a user asks to upload a file without having set `UPLOAD_TOKEN`, `load_skill("upload-file")` reports `UPLOAD_TOKEN: [NOT SET] (required) — Obtain your personal API key at ...`, and the agent instructs the user to run `/set UPLOAD_TOKEN <value>` (or `weft env set UPLOAD_TOKEN` from the CLI).

### Scoping, Precedence, Masking & Validation Summary

- **Storage & limits**: Persisted per user in `./data/users/<user>/env.json` (`0600 root:root`, atomic writes with cross-process `.env.lock` locking; max 1 MiB file, max 64 KiB per value, max 256 keys, non-empty values, no NUL bytes).
- **Precedence & scoping**:
  - **MCP servers**: Only keys declared in that server's own `user_env:` are resolved from `env.json` (and auto-injected for `stdio`). Deployment `env:` / `headers:` resolve from OS env > `./.env`.
  - **`bash` tool**: Permitted-skill `user_env` keys + undeclared extra user keys from `env.json` are injected, overriding `WEFT_BASH_ENV_PASS` on collision, while **never** exposing keys declared exclusively on MCP servers or disallowed skills, and **never** overriding sandbox-reserved vars or host default pass-through vars.
- **Masking (`secret: true`)**: Values `<= 8` runes render as `****`; `9..15` runes as `first2…last2`; `>= 16` runes as `first4…last4`. Setting `secret: false` shows plaintext only in `/env` and `weft env list` (confirmation lines still mask).
- **Key validation**: Keys must match `[A-Za-z_][A-Za-z0-9_]*` (`<= 128` chars) and must not be sandbox-reserved (`PATH`, `HOME`, `PWD`, `SHELL`, `USER`, `LOGNAME`, `TMPDIR`, `TEMP`, `TMP`, `XDG_*`), `WEFT_*`, dynamic linker vars (`LD_*`, `DYLD_*`, `GLIBC_TUNABLES`), or shell/interpreter injection vars (`BASH_ENV`, `ENV`, `IFS`, `PROMPT_COMMAND`, `PYTHONSTARTUP`, `NODE_OPTIONS`, `JAVA_TOOL_OPTIONS`, etc.).

For the complete security architecture, see [Architecture: Secret Isolation & Per-User Environment Variables](./architecture.md#2-secret-isolation-and-per-user-environment-variables). For CLI and interactive management (`/env`, `/set`, `/unset`, `weft env`), see [CLI, TUI & Setup Guide: Managing Per-User Environment Variables](./cli-and-tui.md#managing-per-user-environment-variables-weft-env).

---

## 6. Channels (`./channels/<name>.md`)

The relative file path under `./channels/` without `.md` becomes the channel name (nested subdirectories such as `./channels/ops/feishu-oncall.md` are supported).

- **Strict 1:1 channel-agent binding**: Each channel binds to a single agent via `agent:` (inheriting the default agent if omitted). Run as many channel files of the same or different types as needed inside one `weft serve` process (e.g., `./channels/feishu-eng.md` → `coder`, `./channels/feishu-hr.md` → `hr-helper`, `./channels/wecom-ops.md` → `oncall`).
- **Markdown body**: Any Markdown body below the YAML front matter is appended to `<channel_context>` in the system prompt for turns arriving on that channel (ideal for formatting instructions or tone guidelines).
- **Persistent runtime state**: Stored under `./data/channels/<channel-name>/` (`0700 root:root`): `threads.json`, `dedup.json`, and `approvals.json`.

### Common Channel Fields & Fail-Closed Access Rules

| Field | Type / Values | Default | Description |
| --- | --- | --- | --- |
| `type` (alias `provider`) | `feishu` (`lark`) \| `wecom` (`wxwork`, `qiwei`) \| `dingtalk` (`ding`, `dingding`) \| `http` (`sse`, `api`) | *(required)* | Channel driver type. |
| `enabled` | boolean | `true` | Whether `weft serve` starts this channel automatically (disabled channels can still be started explicitly via `--channel <name>`). |
| `description` | string | `""` | Human-readable description shown in `weft channels show`. |
| `agent` | string | *(default agent)* | Single agent name from `./agents/` bound to this channel. |
| `approval` | `ask` \| `auto` \| `readonly` | `ask` | Default tool approval policy for both DMs and group chats. |
| `dm_approval` | `ask` \| `auto` \| `readonly` | *(inherits `approval`)* | Optional separate approval policy for 1-on-1 direct messages. |
| `group_approval` | `ask` \| `auto` \| `readonly` | *(inherits `approval`)* | Optional separate approval policy for group chats. |
| `approval_timeout` | Go duration | `5m` | How long an interactive IM/HTTP approval prompt waits before timing out and denying the tool call. |
| `group_policy` | `mention` \| `all` \| `disabled` | `mention` | Group activation rule (`mention`: respond only when `@`-mentioned; `all`: respond to every group message; `disabled`: ignore group chats). |
| `session_scope` | `thread` \| `chat` | `thread` | Session boundary (`thread`: separate sessions per thread/topic when supported; `chat`: single shared session per chat). |
| `allow_users` | list of strings (supports `${VAR}`) | *(all allowed)* | Sender ID allowlist (`["*"]` or omitted allows everyone). Run `/whoami` (or `/id`) in chat to inspect your exact sender ID. |
| `allow_chats` | list of strings (supports `${VAR}`) | *(all allowed)* | Group chat ID allowlist (`["*"]` or omitted allows all chats). Run `/whoami` (or `/id`) in the group chat to inspect its `chat_id`. |
| `approval_users` | list of strings (supports `${VAR}`) | *(requester only)* | Optional group approver allowlist (`["*"]` allows any group member). Direct message approvals always require the original requester. Run `/whoami` (or `/id`) in chat to get the exact user ID to put here. |
| `streaming` | boolean | `true` | Enable streaming replies (Feishu CardKit v1, WeCom `msgtype: stream`, DingTalk AI Card when `card_template_id` is set, HTTP default SSE). |

> **Fail-closed security rules**:
> 1. **Allowlists (`allow_users`, `allow_chats`, `approval_users`)**: Omitting a list allows default open access (or requester-only for `approval_users`). However, if a list **is configured** (e.g. `allow_users: ["${ADMIN_OPEN_ID}"]`) and **every entry resolves to empty** because the env var is unset, `weft` **fails closed** (denies all access) and reports an error in `weft check`.
> 2. **Credentials**: Unresolved `${VAR}` credentials (`app_id`, `app_secret`, `verify_token`, `encrypt_key`, `bot_id`, `secret`, `client_id`, `client_secret`, `auth_token`) fail `weft check` with an `error` for enabled channels (`warning` for disabled channels) and refuse unauthenticated traffic at runtime.

---

### Feishu / Lark (`type: feishu`)

Feishu / Lark supports **WebSocket Long Connection** (`mode: websocket`, default—no public domain, TLS certificate, or inbound port needed) and **HTTP Webhook** (`mode: webhook`, with optional `verify_token` and AES-256-CBC `encrypt_key` + `X-Lark-Signature` verification).

#### 1. Feishu Open Platform Console Setup

1. **Create the app & enable Bot capability**:
   - In the [Feishu Open Platform](https://open.feishu.cn/app) or [Lark Developer Console](https://open.larksuite.com/app), create a **Custom App** (企业自建应用), copy its **App ID** (`cli_...`) and **App Secret**, and enable **Bot** (机器人) under **Add Features** (添加应用能力).
   - **About QR-code quick bot setup**: Feishu's official CLI (`npx @larksuite/cli@latest config init --new`) and some third-party onboarding tools support a scan-to-create device flow (`accounts.feishu.cn/oauth/v1/app/registration`) that auto-creates a bot app and returns `App ID` / `App Secret` after scanning a QR code in mobile Feishu/Lark. `weft` does not invoke this undocumented registration endpoint directly; if you bootstrap an app via QR code, still open the Developer Console afterward to batch-import the permissions below, verify event/callback subscriptions (especially `card.action.trigger`), and publish the app version.

2. **Configure permissions (JSON batch import — recommended)**:
   - Open **Permissions & Scopes** (权限管理) → **Batch Import/Export Permissions** (批量导入/导出权限), paste the JSON below, confirm, and submit. Because `weft` calls Feishu APIs exclusively with `tenant_access_token`, all scopes live under `"tenant"` and `"user"` stays empty:

   ```json
   {
     "scopes": {
       "tenant": [
         "im:message.p2p_msg:readonly",
         "im:message.group_at_msg:readonly",
         "im:message:send_as_bot",
         "im:message:readonly",
         "im:resource",
         "im:message.reactions:write_only",
         "im:chat.members:read",
         "cardkit:card:write"
       ],
       "user": []
     }
   }
   ```

   **Scope reference**:

   | Scope | Requirement | Used by `weft` for |
   | --- | --- | --- |
   | `im:message.p2p_msg:readonly` | Required (DM) | Receiving direct messages via `im.message.receive_v1` |
   | `im:message.group_at_msg:readonly` | Required (Group `@bot`) | Receiving group `@`-mentions (`group_policy: mention`) via `im.message.receive_v1` |
   | `im:message:send_as_bot` | Required | Sending messages, thread replies, proactive DM approval cards (`approval_users`), and in-place interactive card `PATCH` updates |
   | `im:message:readonly` | Recommended | Reading quoted parent messages and DM/thread history (`channel__read_history`) |
   | `im:resource` | Recommended | Downloading inbound images/files and uploading outbound images/files (`channel__send_image`, `channel__send_file`) |
   | `im:message.reactions:write_only` | Recommended | Adding/removing 👀 / ✅ processing status reactions and `channel__react` |
   | `im:chat.members:read` | Optional (Group) | Listing group members via `channel__feishu_list_members` (`im:chat:readonly` also works) |
   | `cardkit:card:write` | Recommended | Smooth CardKit v1 streaming cards (automatically falls back to classic card `PATCH` updates if omitted) |
   | `im:message.group_msg` | **Optional (Sensitive)** | Not included in the JSON above because Feishu marks it sensitive (often requires admin review). Add it to `"tenant"` if you set `group_policy: all` (receive all group messages without `@bot`) **or** need `channel__read_history` / quoted-message lookup inside group chats |

   > **Notes**:
   > - `GET /open-apis/bot/v3/info` and callback `card.action.trigger` require **no extra scopes** beyond enabling the **Bot** capability.
   > - `weft` identifies Feishu users by `open_id` (also returned by `/whoami`), so `contact:*` scopes such as `contact:user.employee_id:readonly` are **not required**.

3. **Configure Events & Callbacks** (事件与回调):
   - **Recommended (`mode: websocket`)**: Start `weft serve` with `FEISHU_APP_ID` and `FEISHU_APP_SECRET` first so Feishu detects an active client, then select **Receive events through persistent connection** (使用长连接接收事件) for both **Events** and **Callbacks**, and add event **`im.message.receive_v1`** and callback **`card.action.trigger`**.
   - **Webhook (`mode: webhook`)**: Point the Request URL to `https://<your-host>/channels/<name>/webhook` (matching `webhook_path`), configure **Encrypt Key** and **Verification Token**, and subscribe to `im.message.receive_v1` and `card.action.trigger`.

4. **Publish a version** (版本管理与发布):
   - Create and publish an app version so newly imported permissions and event/callback subscriptions take effect. Ensure target users (including any `approval_users`) are inside the app's **Availability** (可用范围).

#### 2. Channel Configuration (`./channels/feishu.md`)

```markdown
---
type: feishu                     # feishu (alias: lark)
enabled: true
description: Feishu engineering assistant
mode: websocket                  # websocket (default; aliases: ws, long_connection, long-connection) | webhook (alias: http)
domain: feishu                   # feishu (default, https://open.feishu.cn) | lark (https://open.larksuite.com) | custom http(s)://...
app_id: ${FEISHU_APP_ID}
app_secret: ${FEISHU_APP_SECRET}
# Webhook-only options (when mode: webhook):
# webhook_path: /channels/feishu/webhook   # Optional (default: /channels/<name>/webhook)
# verify_token: ${FEISHU_VERIFY_TOKEN}     # Optional Verification Token
# encrypt_key: ${FEISHU_ENCRYPT_KEY}       # Recommended: AES-256-CBC decryption + X-Lark-Signature verification
agent: assistant                 # Strongly bound agent from ./agents/ (omit for default agent)
approval: ask                    # ask (interactive Card 2.0 buttons) | auto | readonly
dm_approval: ask                 # Optional DM override
group_approval: ask              # Optional group override
approval_timeout: 5m
group_policy: mention            # mention (default) | all | disabled
session_scope: thread            # thread (default) | chat
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # Optional group approver open_id list (defaults to requester)
streaming: true                  # Lazy CardKit v1 streaming card (falls back to classic card PATCH)
---
You are replying inside Feishu. Keep answers well-structured with concise headings and bullet lists.
```

Add credentials to `./.env`:

```dotenv
FEISHU_APP_ID=cli_xxxxxxxxxxxxxxxx
FEISHU_APP_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. Feishu Runtime Behavior & Capabilities

- **Identity isolation**: DMs map to `<channel>_<open_id>` (1 person = 1 workspace/UID); groups map to `<channel>_chat_<chat_id>`.
- **Precise group `@mention` detection**: Fetches the bot's own `open_id` via `GET /open-apis/bot/v3/info` at startup so `group_policy: mention` ignores `@SomeoneElse` and `@all`, strips only the bot's `@_user_N` placeholder, and restores other mentioned users' display names.
- **Lazy streaming & reactions**: Streaming cards and 👀 → ✅ reactions start lazily on `OnRunStart`, so slash commands (`/help`, `/status`, `/whoami`, `/env`, `/set`, `/new`) reply cleanly with a single card without flashing `"思考中…"` or stale reactions.
- **Long responses & threads**: Responses exceeding Feishu's ~24 KB safe Markdown budget (under the 30 KB card limit) are automatically split across continuation cards. Thread replies preserve `thread_id` and work with `channel__read_history`.
- **Interactive approvals**: Card JSON 2.0 approval cards (`Allow Once` / `Allow for Session` / `Deny`) are patched in place upon click, timeout, or `/stop` cancellation.
- **Webhook security (`mode: webhook`)**: When `encrypt_key` is configured, `weft` verifies `X-Lark-Signature` (`hex(SHA256(timestamp + nonce + encrypt_key + rawBody))` in constant time), decrypts AES-256-CBC payloads, and rejects plaintext downgrade attempts.
- **Inbound media**: Supports `text`, `post` (rich text + embedded images), `image`, `file`, and quoted interactive cards—staging inbound files and images under the user's `workspace/inbox/` (up to 10 images per post, 40 MiB aggregate per message).
- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image`, `channel__read_history`, `channel__react`, `channel__feishu_send_card`, and (in groups) `channel__feishu_list_members`.

---

### WeCom AI Bot (`type: wecom`)

WeCom uses the official **WeCom AI Bot (企业微信智能机器人) outbound WebSocket Long Connection** protocol (`wss://openws.work.weixin.qq.com`). No CorpID, AgentID, public domain, TLS certificate, or inbound webhook URL is required.

> **Upgrading from legacy WeCom webhook fields?** Old Corp App webhook fields (`corp_id`, `corp_secret`, `agent_id`, `token`, `encoding_aes_key`, `msg_format`, `base_url`) have been removed in favor of AI Bot WebSocket (`bot_id`, `secret`, `ws_url`). `weft check` flags any legacy keys with clear migration hints.

#### 1. WeCom Admin Console Setup

1. Open the WeCom Admin Console (企业微信管理后台) → **Smart Bot / AI Bot** (智能机器人) and create an API-mode AI Bot.
2. Select **Long Connection (长连接)** mode and copy the generated **`BotID`** and **`Secret`**.
3. Configure visibility/scope in WeCom so target employees and groups can message or `@`-mention the bot.

#### 2. Channel Configuration (`./channels/wecom.md`)

```markdown
---
type: wecom                      # wecom (aliases: wxwork, qiwei)
enabled: true
description: WeCom AI Bot assistant
ws_url: wss://openws.work.weixin.qq.com  # Optional; defaults to official AI Bot WS endpoint
bot_id: ${WECOM_BOT_ID}
secret: ${WECOM_BOT_SECRET}
agent: assistant                 # Strongly bound agent from ./agents/ (omit for default agent)
approval: ask                    # ask (button_interaction template_card) | auto | readonly
dm_approval: ask                 # Optional DM override
group_approval: ask              # Optional group override
approval_timeout: 5m
group_policy: mention            # mention (default) | all | disabled
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # Optional group approver userid list (defaults to requester)
streaming: true                  # Native WeCom AI Bot streaming replies (msgtype: stream)
welcome_message: "Hello! How can I help you today?"  # Optional reply on enter_chat event
---
You are replying inside WeCom. Keep responses concise and stick to WeCom's supported Markdown subset.
```

Add credentials to `./.env`:

```dotenv
WECOM_BOT_ID=aib_xxxxxxxxxxxxxxxx
WECOM_BOT_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. WeCom Runtime Behavior & Capabilities

- **Outbound WebSocket lifecycle**: Authenticates via `aibot_subscribe`, maintains a 30-second `ping` heartbeat, and reconnects automatically with exponential backoff (`2s`..`60s`).
- **Single-connection constraint**: WeCom allows **only one active WebSocket connection per `bot_id`**. When running rolling deployments or multiple replicas, ensure only one instance serves a given `bot_id` (or use `--channel` to partition channels across instances).
- **Identity & group behavior**: DMs map to `<channel>_<userid>`; groups map to `<channel>_chat_<chatid>`. Because WeCom AI Bot only pushes group messages that `@`-mention the bot, `group_policy: mention` and `group_policy: all` behave identically (`disabled` suppresses group chats), and `session_scope` operates at the chat level (`chatid`).
- **Inbound media & voice**: Handles `text`, `voice` (transcribed text), `image`, `file`, `mixed` (text + images), and quoted `text`/`voice`. Inbound encrypted media is decrypted with AES-256-CBC and staged into `workspace/inbox/` (up to 10 images / 40 MiB per mixed message).
- **Streaming & overflow**: Streams natively via `aibot_respond_msg` (`msgtype: stream`) up to WeCom's ~20,000 UTF-8 byte stream cap; replies exceeding that limit (or proactive continuations) automatically chunk into `aibot_send_msg` Markdown messages (~4,000 UTF-8 bytes per chunk).
- **Interactive approvals**: Sends a `button_interaction` `template_card` keyed by `task_id` (the approval ID), respects `approval_users`, updates the card in place via `aibot_respond_update_msg` upon click, and sends proactive timeout/cancel notices when an approval expires or `/stop` is issued.
- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image` (using 3-step 512 KiB chunked WebSocket upload), and `channel__wecom_send_card`. (`channel__read_history` and `channel__react` are not supported by the WeCom AI Bot protocol and are omitted automatically.)

---

### DingTalk (`type: dingtalk`)

DingTalk uses the official **DingTalk Stream Mode (WebSocket outbound long connection)** protocol (`POST /v1.0/gateway/connections/open` → `wss://...`). No public domain, TLS certificate, or inbound webhook URL is required.

#### 1. DingTalk Open Platform Console Setup

1. Open the [DingTalk Open Platform](https://open-dev.dingtalk.com) and create an **Enterprise Internal App** (企业内部应用). Note its **Client ID** (AppKey) and **Client Secret** (AppSecret) under **Credentials & Basic Info**.
2. Under **Add Application Capability** (添加应用能力), enable **Robot** (机器人) and set **Message Receiving Mode** (消息接收模式) to **Stream Mode** (Stream 模式).
3. Under **Permissions** (权限管理), grant:
   - **Robot message sending & media permissions** (企业内机器人发送消息权限 / 媒体文件上传与下载) — required for proactive DM/group messages, `approval_users` DM prompts, inbound media downloads, and outbound `channel__send_file` / `channel__send_image`.
   - **`Card.Instance.Write`** and **`Card.Streaming.Write`** *(optional)* — only needed if you configure `card_template_id` (AI Card streaming) or `approval_card_template_id` (native interactive approval card buttons).
4. Publish a version under **Version Management & Release** (版本管理与发布) and ensure target users (including any `approval_users`) are within the app's availability scope.

#### 2. Channel Configuration (`./channels/dingtalk.md`)

```markdown
---
type: dingtalk                   # dingtalk (aliases: ding, dingding)
enabled: true
description: DingTalk engineering assistant
client_id: ${DINGTALK_CLIENT_ID}
client_secret: ${DINGTALK_CLIENT_SECRET}
# robot_code: ${DINGTALK_ROBOT_CODE}                 # Optional; defaults to client_id
# api_url: https://api.dingtalk.com                  # Optional override for New OpenAPI
# oapi_url: https://oapi.dingtalk.com                # Optional override for OAPI (media upload)
# card_template_id: 382e4302-551d-4880-bf29-a30acfab2e71.schema  # Optional AI Card template ID for streaming
# card_template_key: content                         # Optional Markdown variable key in AI Card template (default: content)
# approval_card_template_id: <your-template-id>      # Optional Interactive Card template ID with Stream callback buttons
agent: assistant                 # Strongly bound agent from ./agents/ (omit for default agent)
approval: ask                    # ask | auto | readonly
dm_approval: ask                 # Optional DM override
group_approval: ask              # Optional group override
approval_timeout: 5m
group_policy: mention            # mention (default) | all | disabled
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # Optional group approver userId (staffId) list (defaults to requester)
streaming: true                  # Used when card_template_id is configured (falls back to Markdown otherwise)
---
You are replying inside DingTalk. Keep answers structured with concise Markdown headings and bullet lists.
```

Add credentials to `./.env`:

```dotenv
DINGTALK_CLIENT_ID=dingxxxxxxxxxxxxxxxx
DINGTALK_CLIENT_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. DingTalk Runtime Behavior & Capabilities

- **Outbound Stream lifecycle**: Registers subscriptions for `/v1.0/im/bot/messages/get` and `/v1.0/card/instances/callback` via `/v1.0/gateway/connections/open`, handles `SYSTEM/ping` heartbeats and `SYSTEM/disconnect` graceful reconnects automatically, and reconnects with jittered exponential backoff (`2s`..`60s`).
- **Identity & group behavior**: Identifies users by DingTalk enterprise `userId` (`senderStaffId`, falling back to `senderId` when absent; inspect via `/whoami`). DMs map to `<channel>_<userid>`; groups map to `<channel>_chat_<conversationId>`. DingTalk bots only receive group messages when `@`-mentioned (`group_policy: disabled` ignores group chats).
- **Inbound media & rich text**: Supports `text`, `richText` (text + embedded images up to 10 images / 40 MiB), `picture`, `file`, `audio` (uses speech `recognition` text directly, falling back to audio file download), and `video` via `/v1.0/robot/messageFiles/download`.
- **AI Card streaming & Markdown fallback**: When `card_template_id` is configured and `streaming: true`, turns lazily create an AI Card (`createAndDeliver`) on `OnRunStart` (so instant slash commands stay fast Markdown replies), stream updates via `PUT /v1.0/card/streaming` (`isFull: true`), and finalize cleanly. If `card_template_id` is omitted or card creation fails, replies automatically fall back to chunked Markdown via `sessionWebhook` (with automatic fallback to OpenAPI `oToMessages/batchSend` / `groupMessages/send` when the webhook expires).
- **Approvals (zero-template & native card)**:
  - **Zero-template default** (no `approval_card_template_id`): Sends structured Markdown approval prompts (and proactive DMs to each user in an agent's `approval_users`) that approvers can resolve directly in chat via `y` / `a` / `n`, `同意` / `始终允许` / `拒绝`, or `/approve <id>` / `/always <id>` / `/deny <id>`.
  - **Native interactive cards** (when `approval_card_template_id` is set): Sends interactive cards with `callbackType: "STREAM"`, handles `/v1.0/card/instances/callback` clicks (reading `cardPrivateData.params.decision` or action IDs), and updates clicked/sibling cards in place via `PUT /v1.0/card/instances`.
- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image` (uploaded via `oapi.dingtalk.com/media/upload` and delivered via OpenAPI `sampleFile` / `sampleImageMsg`), and `channel__dingtalk_send_card` (Markdown card or single-button `sampleActionCard`).

---

### Generic HTTP / SSE (`type: http`)

Exposes a channel-agnostic REST + Server-Sent Events (SSE) API for custom web UIs, internal gateways, CI pipelines, and automation.

#### 1. Channel Configuration (`./channels/api.md`)

```markdown
---
type: http                       # http (aliases: sse, api)
enabled: true
description: Headless HTTP + SSE API channel
path_prefix: /channels/api       # Optional (default: /channels/<name>)
auth_token: ${WEFT_HTTP_TOKEN}   # Recommended Bearer token (constant-time check)
agent: default
approval: ask                    # ask | auto | readonly
approval_timeout: 5m
streaming: true                  # Default mode when client does not specify stream preference
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []
---
```

Add the token to `./.env`:

```dotenv
WEFT_HTTP_TOKEN=replace-with-a-long-random-token
```

- **Authentication**:
  - When `auth_token` is set, every channel endpoint requires `Authorization: Bearer <token>` (compared in constant time; missing/invalid tokens return `401 Unauthorized` with `WWW-Authenticate: Bearer`).
  - If `auth_token` references an unset `${VAR}` (resolving to empty), the channel **fails closed** with HTTP `503 Service Unavailable`.
  - If `auth_token` is omitted completely, `weft check` and `weft serve` emit a startup warning and serve endpoints without authentication (suitable only behind a trusted reverse proxy or localhost).
- **Upfront ACLs & approval override**:
  - Unauthorized `user`, `chat_id`, or `is_group: true` when `group_policy: disabled` fail immediately with HTTP `403 Forbidden`.
  - Per-request `approval` in `POST /turns` may only **tighten** the channel policy (`readonly < ask < auto`); attempting to escalate (e.g. requesting `auto` on an `ask` channel) returns `403 Forbidden`.

#### 2. Endpoints Reference

Let `<prefix>` be `path_prefix` (default `/channels/<name>`). All JSON error responses use `{"error": "<message>"}`.

| Method & Path | Purpose |
| --- | --- |
| `POST <prefix>/turns` | Send a user turn (returns SSE `text/event-stream` or buffered `application/json`). |
| `POST <prefix>/runs/{run_id}/approvals/{approval_id}` | Resolve a pending interactive tool approval (`once`, `session`, or `deny`). |
| `DELETE <prefix>/runs/{run_id}` | Cancel an active turn (`200 {"status":"canceled","run_id":"..."}` or `404`). |
| `POST <prefix>/files` | Upload a file (`multipart/form-data` with `user` + `file`, max 20 MiB) into `workspace/inbox/` (`200 {"user","path","size"}`). |
| `GET <prefix>/files?user=<user>&path=<relpath>` | Download a file from the user's workspace (max 20 MiB, `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment`). |
| `POST <prefix>/threads/reset` | Reset a thread: cancels any active turn, closes session MCP servers, clears sticky approvals, and creates a fresh session (`200 {"user","thread_key","session_id","agent","model"}`). |
| `GET /healthz` | Shared unauthenticated health probe (`200 {"status":"ok"}`). Available whenever an HTTP listener is active (`--listen` / `WEFT_LISTEN`, HTTP channel, or Feishu webhook). |

#### 3. `POST <prefix>/turns` Request & Response Details

**Request JSON body** (max ~28.7 MiB total; up to 10 images / 20 MiB total decoded):

```json
{
  "user": "alice",
  "thread_key": "ticket-42",
  "chat_id": "",
  "is_group": false,
  "text": "Summarize workspace/inbox/report.csv",
  "thinking": "medium",
  "approval": "ask",
  "stream": true,
  "images": [
    { "filename": "chart.png", "mime_type": "image/png", "base64": "..." }
  ]
}
```

- `user` defaults to `"http_user"` if omitted.
- **Stream negotiation priority**: JSON body `"stream"` → query parameter `?stream=true|false|1|0` → `Accept` header (`text/event-stream` vs `application/json`) → channel `streaming:` config.
- **SSE mode (`text/event-stream`, `X-Accel-Buffering: no`, `: keepalive` every 15s)**:
  Emits `event: <name>\ndata: <json>\n\n` frames (each JSON object also carries `"type": "<name>"`):
  - `session`: `{"type":"session","run_id","user","session_id","agent","model"}`
  - `thinking_delta`: `{"type":"thinking_delta","text"}`
  - `text_delta`: `{"type":"text_delta","text"}`
  - `tool_start`: `{"type":"tool_start","id","name","summary"}`
  - `tool_result`: `{"type":"tool_result","id","name","is_error","summary","duration_ms"?}`
  - `subagent_start`: `{"type":"subagent_start","agent","task","depth"}`
  - `subagent_end`: `{"type":"subagent_end","agent","error"?}`
  - `approval_required`: `{"type":"approval_required","run_id","approval_id","tool","summary","detail"}` (for agent `request_approval` calls, also includes `"kind":"agent"`, `"approvers"`, `"title"`, `"reason"`, `"details"`, `"requester"`, and `"agent"`, and requires `"operator"` matching `approvers` on the resolve callback)
  - `approval_timeout`: `{"type":"approval_timeout","run_id","approval_id","tool"}`
  - `approval_canceled`: `{"type":"approval_canceled","run_id","approval_id","tool"}`
  - `file_delivered`: `{"type":"file_delivered","kind","path"?,"filename","mime_type","size"}` (fetch via `GET <prefix>/files?user=<user>&path=<path>`)
  - `usage`: `{"type":"usage","usage":{...}}`
  - `turn_end`: `{"type":"turn_end","stop_reason"}`
  - `error`: `{"type":"error","error","run_id"?}`
- **Buffered JSON mode (`application/json`)**:
  Returns `{"run_id","user","session_id","agent","model","text","files":[...],"usage":{...},"warnings"?:[...]}`.
  - In `approval: ask` mode, previously sticky-approved session tools succeed automatically while unapproved mutating tools are denied with an actionable entry in `warnings` (use SSE streaming to resolve approvals interactively, or configure `approval: auto` / `readonly`).
  - Status codes: `200` OK, `400` bad input, `401` unauthorized, `403` forbidden (ACL or approval escalation), `408` deadline exceeded, `409` canceled (includes `"canceled": true`), `413` payload too large, `500` internal error, `503` unresolved `auth_token` / unready runtime.

#### 4. Copy-Pasteable `curl` Examples

```bash
# 1. Start weft serve on :8080
weft serve --listen :8080

# 2. Stream a turn over SSE (supports interactive approvals)
curl -N -X POST "http://127.0.0.1:8080/channels/api/turns" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1","text":"List files in my workspace","stream":true}'

# 3. Approve a pending tool call emitted by an `approval_required` SSE event
curl -X POST "http://127.0.0.1:8080/channels/api/runs/<run_id>/approvals/<approval_id>" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"decision":"once","operator":"alice"}'

# 4. Run a synchronous JSON turn (non-streaming)
curl -sS -X POST "http://127.0.0.1:8080/channels/api/turns?stream=false" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1","text":"Summarize inbox/report.csv","approval":"readonly"}'

# 5. Upload a file into alice's workspace/inbox/, then download a generated file
curl -sS -X POST "http://127.0.0.1:8080/channels/api/files" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -F "user=alice" -F "file=@./report.csv"

curl -sS -G "http://127.0.0.1:8080/channels/api/files" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  --data-urlencode "user=alice" --data-urlencode "path=summary.md" -o summary.md

# 6. Cancel an active run or reset a thread session
curl -X DELETE "http://127.0.0.1:8080/channels/api/runs/<run_id>" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN"

curl -sS -X POST "http://127.0.0.1:8080/channels/api/threads/reset" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1"}'

# 7. Health probe (unauthenticated)
curl -sS "http://127.0.0.1:8080/healthz"
```

- **Dynamic tools exposed**: `channel__send_file`, `channel__send_image` (emits `file_delivered` events / entries in `files` with workspace `path`, `kind`, `filename`, `mime_type`, and `size`).

---

## 7. Environment File (`./.env`)

`./.env` stores local development secrets in standard `KEY=VALUE` format (supports `#` comments, `export KEY=VALUE`, single/double quotes, and `\n`/`\r`/`\t` escapes inside double quotes).

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
FEISHU_APP_ID=cli_...
FEISHU_APP_SECRET=...
WECOM_BOT_ID=aib_...
WECOM_BOT_SECRET=...
WEFT_HTTP_TOKEN=...
```

- Always keep `.env` in `.gitignore` (and never hardcode raw secrets inside `./models/*.md`, `./mcp_servers/*.md`, or `./channels/*.md`).
- Process environment variables always take precedence over `./.env`.
- `./.env` values are used only for in-memory config interpolation and are never passed to `bash` tool subprocesses by default (only variables explicitly opted in via `WEFT_BASH_ENV_PASS` are forwarded; `WEFT_*`, reserved sandbox variables, and loader/shell injection variables remain always blocked).

---

## 8. Configuration Validation (`weft check`)

Run `weft check` (alias `weft doctor`, or `/check` inside `weft setup`) to print a root summary (including isolation status, `WEFT_BASH_ENV_PASS` matches, active user's `User env:` status, and discovered asset counts) and validate:

- **Front matter syntax & unknown fields**: Parses YAML front matter across `./models`, `./agents`, `./skills`, `./mcp_servers`, and `./channels`; warns on unknown keys with typo suggestions (`user-env` → `user_env`, `allowed_users` → `allow_users`, `approvers` → `approval_users`, etc.) and migration hints for removed legacy channel fields (`dm_agent`, `group_agent`, `corp_id`, `corp_secret`, `agent_id`, `token`, `encoding_aes_key`, `msg_format`, `base_url`).
- **Models**: Supported `provider`, valid HTTP(S) `url`, positive `timeout`, non-negative `context_window` / `max_tokens` / `budget_tokens`, valid `temperature` / `top_p` ranges, Anthropic `max_tokens > budget_tokens`, multiple `default: true` declarations, unresolved `${VAR}`, and likely hardcoded secrets (`sk-`, `AIza`, `xai-`, `gsk_`, `ghp_`, `gho_`, `github_pat_`, `glpat-`, `xoxb-`, `xoxp-`, `Bearer `, `Basic `).
- **Agents**: Non-negative `max_turns`, valid glob syntax in `tools` / `disallowed_tools`, unknown `model` / `tools` / `skills` / `mcp_servers` / `subagents` cross-references, missing `default: true` model when agents omit `model:`, multiple `default: true` agents, and `approval_users` integrity (fail-closed unresolved `${VAR}`, disallowed wildcard `"*"`, and warning if `request_approval` is blocked by `tools`/`disallowed_tools`).
- **Skills**: Missing `description`, duplicate skill names, and `user_env` key validity / duplicate declarations.
- **MCP Servers**: Valid `transport`, `approval`, `scope`, `command` / HTTP(S) `url`, glob syntax in `tools` / `disallowed_tools`, `user_env` key validity / duplicates, warning when a `secret: true` `user_env` key is referenced in `stdio` `args:` (cmdline exposure), hardcoded secrets, and unresolved non-`user_env` `${VAR}` references.
- **Channels**: Valid `type`, `mode`, `domain`, `ws_url`, `approval` / `dm_approval` / `group_approval`, `group_policy`, `session_scope`, positive `approval_timeout`, unknown `agent` references, missing or unresolved required credentials (`error` if enabled, `warning` if disabled), fail-closed unresolved `allow_users` / `allow_chats` / `approval_users`, hardcoded channel secrets, unauthenticated Feishu webhooks or HTTP channels, duplicate enabled `app_id` or `bot_id`, HTTP route conflicts (including against built-in `/healthz` and sub-routes), and a warning when every configured channel has `enabled: false`.
- **Runtime environment & user state**: Active user's `./data/users/<user>/env.json` parse validity, `WEFT_LISTEN` address syntax, `WEFT_APPROVAL` validity, `WEFT_BASH_ENV_PASS` glob syntax (and catch-all `*` warning), uidmap integrity, and `--isolation strict` host readiness.

---

See also: [Architecture & Design](./architecture.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
