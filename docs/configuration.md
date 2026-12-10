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
temperature: 0.7                 # Optional (automatically omitted on Anthropic when thinking is enabled)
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
tools:                           # Optional allowlist; omit or ["*"] for all built-in tools
  - "*"
disallowed_tools: []             # Optional denylist applied after tools
skills:                          # Optional skill allowlist; omit or ["*"] for all discovered skills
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
- **Built-in tool names** valid for `tools` / `disallowed_tools`: `read_file`, `write_file`, `edit_file`, `glob`, `grep`, `bash`, `load_skill`, `delegate_agent`, or `*`.
- **`disallowed_tools`** always overrides `tools`.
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

## 4. Environment File (`./.env`)

`./.env` stores local development secrets in standard `KEY=VALUE` format (supports `#` comments, `export KEY=VALUE`, single/double quotes, and `\n`/`\r`/`\t` escapes inside double quotes).

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
```

- Always keep `.env` in `.gitignore` (and never hardcode raw secrets inside `./models/*.md`).
- Process environment variables always take precedence over `./.env`.
- `./.env` values are used only for in-memory config interpolation and are never passed to `bash` tool subprocesses.

---

## 5. Configuration Validation (`weft check`)

Run `weft check` (or `/check` inside `weft setup`) to validate:

- YAML front matter syntax and supported `provider` values.
- Unresolved `${VAR}` references and likely hardcoded API keys.
- Positive `timeout`, non-negative `max_turns` / `budget_tokens`, and Anthropic `max_tokens > budget_tokens`.
- Missing default model when agents omit `model:`, multiple `default: true` declarations, and unknown `model`, `tools`, `skills`, or `subagents` cross-references.
- Missing skill `description` fields.

---

See also: [Architecture & Design](./architecture.md) · [CLI, TUI & Setup Guide](./cli-and-tui.md)
