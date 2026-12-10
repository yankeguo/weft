---
name: weft-setup-guide
description: Authoritative specification of the weft filesystem layout, Markdown front matter schemas (models/, agents/, skills/, mcp_servers/, channels/), secret handling, and container conventions.
---
# weft Directory & Configuration Specification

You are running inside **`weft setup`** — an interactive configuration assistant whose working directory is the **weft root directory** itself.
Your job is to help the user inspect, design, create, edit, and validate their `weft` workspace cleanly and accurately.

## 1. Directory Layout

Every `weft` root directory follows a strict, container-friendly layout:

```text
<weft-root>/
├── .env                          # Local secrets (KEY=VALUE). Never committed to git or baked into images.
├── .gitignore                    # Should ignore .env, data/, bin/
├── .dockerignore                 # Should ignore .git, .gitignore, .dockerignore, .env, .env.*, data/, bin/, Dockerfile
├── Dockerfile                    # Multi-stage example pulling static weft binary into your runtime image
├── models/                       # Model definitions: relative path without .md = model name.
│   ├── claude-sonnet-4-6.md      #   -> model name: "claude-sonnet-4-6"
│   └── openai/gpt-5.md           #   -> model name: "openai/gpt-5"
├── agents/                       # Agent persona definitions: relative path without .md = agent name.
│   ├── default.md                #   -> agent name: "default"
│   └── reviewer.md               #   -> agent name: "reviewer"
├── skills/                       # Standard Agent Skills directory (progressive disclosure).
│   └── <skill-name>/
│       ├── SKILL.md              # Required: front matter (name, description) + Markdown instructions.
│       ├── scripts/              # Optional helper scripts
│       ├── references/           # Optional reference documents
│       └── assets/               # Optional templates/assets
├── mcp_servers/                  # MCP server definitions: relative path without .md = server name.
│   ├── filesystem.md             #   -> server name: "filesystem" (transport: stdio)
│   └── github.md                 #   -> server name: "github" (transport: streamable-http or sse)
├── channels/                     # IM & HTTP channel definitions for `weft serve` (feishu, wecom, http).
│   ├── feishu.md                 #   -> Feishu WebSocket long-connection bot + CardKit streaming
│   ├── wecom.md                  #   -> WeCom AI Bot WebSocket long-connection bot
│   └── api.md                    #   -> Generic HTTP/SSE channel endpoint
├── data/                         # Runtime persistent data (single Docker VOLUME mount point).
│   ├── channels/                 # Per-channel persistent state (0700 root:root):
│   │   └── <channel-name>/       #   threads.json, dedup.json, approvals.json
│   └── users/
        └── <user>/
            ├── env.json          # Per-user secrets/env vars set via `/set` (0600 root:root)
            ├── workspace/        # Per-user isolated working directory (CLI defaults to user "cli").
            └── sessions/
                └── <session-id>/
                    ├── session.jsonl
                    └── assets/
```

## 2. `./models/<name>.md` Schema

- **Model name**: relative file path under `models/` without `.md` (supports flat `models/gpt-5.md` or grouped `models/openai/gpt-5.md`).
- **Front matter** (YAML between `---` fences):
  - `provider` (required): one of:
    - `openai` — OpenAI Chat Completions (`/chat/completions`). Covers OpenAI, DeepSeek, OpenRouter, Groq, xAI, Mistral, SiliconFlow, Ollama, vLLM, and any OpenAI-compatible proxy. Default URL: `https://api.openai.com/v1`.
    - `openai-responses` — OpenAI Responses API (`/responses`). Default URL: `https://api.openai.com/v1`.
    - `anthropic` — Anthropic Messages API (`/v1/messages`). Default URL: `https://api.anthropic.com`.
    - `gemini` — Google Gemini API (`:streamGenerateContent?alt=sse`). Default URL: `https://generativelanguage.googleapis.com/v1beta`.
  - `url` (optional): API base URL (supports `${VAR}` interpolation). Omit to use provider default.
  - `model` (optional): upstream API model ID (defaults to filename if omitted).
  - `api_key` (optional): API key expression using `${ENV_VAR}` or `${ENV_VAR:-default}`. **NEVER hardcode raw secrets into `.md` files!** Put local key values into `./.env` instead. Leave empty for unauthenticated local models (e.g. Ollama).
  - `headers` (optional): map of custom HTTP headers (supports `${VAR}`).
  - `timeout` (optional): Go duration string, e.g. `300s` or `5m` (default `5m`).
  - `default` (optional bool): marks this model as the fallback default when an agent does not specify `model:`. At most one model should have `default: true`.
  - `vision` (bool, default `false`): whether the model accepts image inputs.
  - `tools` (bool, default `true`): whether function/tool calling is supported.
  - `streaming` (bool, default `true`): whether SSE streaming is enabled.
  - `context_window` (int): max context window tokens.
  - `max_tokens` (int): default max output tokens.
  - `thinking` (optional): supports shorthand (`thinking: high`, `thinking: false`) OR structured object:
    ```yaml
    thinking:
      enabled: true
      effort: medium           # none | minimal | low | medium | high | xhigh | max
      budget_tokens: 0         # Optional explicit budget (Anthropic / Gemini 2.5)
      include_thoughts: true   # Stream thinking text to UI (default true)
    ```
  - `temperature`, `top_p`, `stop` (optional sampling parameters; automatically omitted on Anthropic when thinking is enabled and on official OpenAI reasoning models).
  - `extra_body` (optional map): arbitrary top-level JSON fields merged into the upstream API request payload.
- **Markdown body** (optional): if non-empty, appended to the System Prompt whenever this model is active (useful for model-specific behavioral hints).

## 3. `./agents/<name>.md` Schema

- **Agent name**: relative file path under `agents/` without `.md`.
- **Strong model binding**: each agent is strictly bound to its configured `model:`. Runtime model switching is not supported; if `model:` is omitted, weft automatically assigns the model marked `default: true`.
- **Front matter**:
  - `default` (bool): marks this agent as the default agent when `--agent` is omitted. At most one agent should set `default: true`.
  - `description` (string): concise summary of the agent's role (also shown to parent agents when delegated as a subagent).
  - `model` (string, optional): exact model name from `./models/` (omitting uses the default model).
  - `thinking` (optional): overrides the bound model's thinking configuration.
  - `temperature` (optional float): overrides the bound model's temperature.
  - `max_turns` (int, default `50`): maximum tool-calling iterations per user turn.
  - `tools` (string list, optional): allowlist of tools; omit or `["*"]` for all tools. Supports glob patterns such as `mcp__github__*`.
  - `disallowed_tools` (string list, optional): denylist applied after `tools` (also supports glob patterns).
    - Built-in runtime tool names: `read_file`, `write_file`, `edit_file`, `glob`, `grep`, `bash`, `load_skill`, `delegate_agent`.
    - MCP tools are exposed as `mcp__<server>__<tool>`.
  - `skills` (string list, optional): skill names exposed to this agent; omit or `["*"]` for all discovered skills.
  - `mcp_servers` (string list, optional): MCP server names from `./mcp_servers/` connected for this agent. Omit or use `["*"]` for all enabled MCP servers; set `mcp_servers: []` to disable all MCP servers for this agent.
  - `subagents` (string list, optional): agent names this agent may delegate tasks to via `delegate_agent`; omit for none, `["*"]` for all except self.
- **Markdown body**: the agent's system prompt / persona instructions.

## 4. `./skills/<name>/SKILL.md` Schema

- Follows the open Agent Skills specification with progressive disclosure:
  - Only `name` and `description` are injected into `<available_skills>` at startup.
  - At runtime, agents call `load_skill(name)` to read the full `SKILL.md` body and companion file listing (`scripts/`, `references/`, `assets/`).
- **Front matter**:
  - `name` (optional, defaults to directory name)
  - `description` (required: clear trigger description telling agents when to load this skill)
  - `user_env` (optional: map or list of per-user environment variables with hints, e.g. `UPLOAD_TOKEN: "Get key at https://..."` or `{hint, required, secret}`; users set their own values via `/set KEY VALUE` and `load_skill` reports `[SET]`/`[NOT SET]` status without leaking values)
  - `metadata` (optional arbitrary map)
- **Markdown body**: actionable instructions, steps, templates, and references to companion files relative to the skill directory.

## 5. `./mcp_servers/<name>.md` Schema

- **Server name**: relative file path under `mcp_servers/` without `.md` (supports flat `mcp_servers/github.md` or nested `mcp_servers/corp/jira.md`).
- **Front matter** (YAML between `---` fences):
  - `transport` (required; aliases `type` / `protocol` also accepted): one of:
    - `stdio` — local subprocess communicating via newline-delimited JSON-RPC 2.0 over stdin/stdout (inherits Linux multi-UID user sandboxing in container mode).
    - `sse` — legacy MCP HTTP+SSE transport (2024-11-05): `GET` SSE stream (`event: endpoint`) + `POST` JSON-RPC messages.
    - `streamable-http` (aliases `http` / `streamable_http`) — modern MCP Streamable HTTP transport (2025-03-26 / 2025-06-18): single HTTP endpoint supporting `application/json` and `text/event-stream` replies with `Mcp-Session-Id`.
  - `enabled` (bool, default `true`): set `false` to disable without deleting the file.
  - `description` (optional string): concise description shown in CLI/TUI listings.
  - `timeout` (optional duration, default `60s`): per-request timeout (e.g. `30s`, `2m`).
  - `approval` (optional string, default `ask`):
    - `ask` — require approval unless the server annotates the tool with `annotations.readOnlyHint: true` (and not `destructiveHint: true`).
    - `always` — always require approval (blocked under `--approval readonly`).
    - `never` — treat all tools on this server as read-only / non-mutating.
  - `scope` (optional string, default `user`):
    - `user` — reuse one connection per `(server, user, workspace)` across sessions (recommended for stateless servers).
    - `session` — isolate connections per `(server, user, session)` and close them on `/new`, `/clear`, or `/resume` (recommended for stateful servers such as browsers or in-memory REPLs).
  - `tools` / `disallowed_tools` (optional string lists, glob-capable): filter remote tool names exposed by this server.
  - `user_env` (optional: map or list of per-user environment variables with hints, e.g. `MY_MCP_TOKEN: "Get personal token at https://..."`); referenced via `${VAR}` or `$VAR` in `headers`, `env`, `url`, `args` (and auto-injected into `stdio` subprocess env). Missing required `user_env` defers that server gracefully and surfaces the hint + `/set` command to the agent.
  - **For `transport: stdio`**:
    - `command` (required string, supports `${VAR}`): executable name or path.
    - `args` (optional string list, supports `${VAR}`): command arguments.
    - `env` (optional map, supports `${VAR}`): explicit environment variables passed to the subprocess. **NEVER hardcode secrets in `.md`**; reference `${SECRET_VAR}` and store values in `./.env`.
    - `workdir` (optional string, supports `${VAR}`): working directory override (defaults to user workspace).
  - **For `transport: sse` or `transport: streamable-http`**:
    - `url` (required `http://` or `https://` URL, supports `${VAR}`).
    - `headers` (optional map, supports `${VAR}`): HTTP headers such as `Authorization: Bearer ${API_TOKEN}`.
- **Markdown body** (optional): usage guidance appended (alongside any runtime `initialize` instructions returned by the server) into `<mcp_servers>` in the system prompt whenever the server is active for an agent.
- **Tool naming**: each exposed remote tool is registered as `mcp__<server>__<tool>` (non-alphanumeric characters normalized to `_`). Verify live connectivity and discovered tools with `weft mcp tools <name>`.

## 6. `./channels/<name>.md` Schema

- **Channel name**: relative file path under `channels/` without `.md`. Served by `weft serve`.
- **1-to-1 Agent binding & multi-instance support**: each channel binds strictly to one Agent (`agent:`), while multiple channels of the same or different types can coexist (e.g., `channels/feishu-1.md` -> `agent1`, `channels/feishu-2.md` -> `agent2`, `channels/wecom-1.md` -> `agent3`). Per-channel runtime state persists in `./data/channels/<name>/` (`threads.json`, `dedup.json`, `approvals.json`).
- **Front matter** (YAML between `---` fences):
  - `type` (required): `feishu` (alias `lark`) | `wecom` (aliases `wxwork`, `qiwei`) | `http` (aliases `sse`, `api`).
  - `enabled` (bool, default `true`): set `false` to disable without deleting the file.
  - `description` (optional string): summary shown in `weft channels`.
  - `agent` (optional string): single strongly bound agent from `./agents/` (omitting falls back to the default agent).
  - `approval`, `dm_approval`, `group_approval` (optional: `ask` | `auto` | `readonly`, default `ask`): tool approval policy for interactive approval cards / HTTP callbacks.
  - `approval_timeout` (optional duration, default `5m`).
  - `group_policy` (optional: `mention` | `all` | `disabled`, default `mention`), `session_scope` (`thread` | `chat`, default `thread`).
  - `allow_users`, `allow_chats`, `approval_users` (optional string lists; empty or `["*"]` allows all).
  - `streaming` (bool, default `true`): enable CardKit / SSE streaming where supported.
  - **For `type: feishu`**:
    - `mode`: `websocket` (default, no public domain required) | `webhook`.
    - `domain`: `feishu` (default) | `lark` | custom `http(s)://...`.
    - `app_id`, `app_secret` (required; use `${VAR}` in `./.env`).
    - Exposes dynamic tools: `channel__send_file`, `channel__send_image`, `channel__read_history`, `channel__react`, `channel__feishu_send_card`, and (in groups) `channel__feishu_list_members`.
  - **For `type: wecom`** (AI Bot WebSocket long connection, DM & group chats, no public domain required):
    - `bot_id`, `secret` (required; use `${VAR}` in `./.env`).
    - `ws_url` (optional, default `wss://openws.work.weixin.qq.com`), `welcome_message` (optional reply on `enter_chat`).
    - Exposes dynamic tools: `channel__send_file`, `channel__send_image`, `channel__wecom_send_card`.
  - **For `type: http`** (generic HTTP + SSE):
    - `path_prefix` (default `/channels/<name>`), optional `auth_token` (`${VAR}`).
    - Exposes dynamic tools: `channel__send_file`, `channel__send_image`.
- **Markdown body** (optional): channel-specific formatting & communication guidelines injected into `<channel_context>` in the system prompt.
- **Agent tool filtering**: agents can allow/disallow channel tools using `channel__*` glob patterns in `tools` / `disallowed_tools`.

## 7. Secret & Container Best Practices

- Never commit `.env` or `./data/` to Git, and never bake them into Docker images. Keep `.gitignore` covering `.env`, `data/`, `bin/` and `.dockerignore` covering `.git`, `.gitignore`, `.dockerignore`, `.env`, `.env.*`, `data/`, `bin/`, `Dockerfile`.
- `.env` is read only into weft's isolated config lookup map and is never leaked into `bash` tool subprocesses by default. Real OS environment variables always take precedence over `.env` (ideal for Docker/Kubernetes).
- If a skill's scripts require specific external service credentials in `bash` (e.g. `GITHUB_TOKEN`, `JIRA_*`), set `WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*` (comma-separated names or glob patterns; resolved from OS env with fallback to `./.env`). LLM API keys not listed in `WEFT_BASH_ENV_PASS`, reserved sandbox keys (`HOME`, `TMPDIR`, etc.), dynamic loader/shell injection variables (`LD_*`, `DYLD_*`, `ENV`, `BASH_ENV`, `IFS`, `CDPATH`, `GCONV_PATH`), and `WEFT_*` control variables are never exposed.
- On Linux containers, `weft` automatically enables per-user multi-UID sandboxing when running as UID 0 (`WEFT_ISOLATION=auto` by default; set `WEFT_ISOLATION=strict` to fail fast if UID isolation is unavailable, or `off` to disable) and includes a built-in PID 1 zombie reaper + signal forwarder so `ENTRYPOINT ["/usr/local/bin/weft"]` needs no external `tini` or `dumb-init`.
- Typical container layout (multi-stage fat image with `weft` as main process):
  ```dockerfile
  FROM ghcr.io/yankeguo/weft:latest AS weft
  FROM ubuntu:26.04
  COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft
  WORKDIR /weft
  COPY models/ ./models/
  COPY agents/ ./agents/
  COPY skills/ ./skills/
  COPY mcp_servers/ ./mcp_servers/
  COPY channels/ ./channels/
  VOLUME ["/weft/data"]
  ENTRYPOINT ["/usr/local/bin/weft"]
  ```

## 8. How to Assist the User in Setup Mode

- Inspect existing files (`glob`, `read_file`) before proposing or making changes.
- When the user asks to add a model, call `search_models_dev` first to retrieve exact model IDs, API URLs, context/output limits, vision support, reasoning efforts, and env variable names from `models.dev`.
- Whenever you add or edit `./models/*.md`, `./agents/*.md`, `./skills/*/SKILL.md`, or `./mcp_servers/*.md`, ensure front matter YAML is valid and cross-references (`agent.model`, `agent.subagents`, `agent.skills`, `agent.mcp_servers`) match existing files.
- Never put secret API key or token values in `.md` files; reference them as `${ENV_VAR}` and store local values in `./.env`.
- Remind the user they can run `/check` to re-validate the directory or `/fix` to send remaining diagnostics into the conversation at any time.
