# weft

English | [简体中文](./README.zh.md)

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

`weft` is a lightweight, container-friendly Go AI agent built around **Filesystem-as-Configuration**.

Every model endpoint, agent persona, thinking policy, multimodal capability, and skill lives as a plain Markdown file with YAML front matter in a single root directory. All runtime state—per-user workspaces, JSONL session logs, and deduplicated image assets—is isolated under `./data/`, so you can bake configuration into a container image and mount a single data volume.

## Highlights

- **Filesystem-as-Configuration**: Define models (`./models/*.md`), agents (`./agents/*.md`), and skills (`./skills/*/SKILL.md`) in readable Markdown with `${VAR}` / `${VAR:-default}` secret interpolation and isolated `.env` loading.
- **Native Multi-Protocol LLM Layer**: Built on Go's standard HTTP client and an unlimited-line SSE parser supporting `openai`, `openai-responses`, `anthropic` (with `thinking.signature` / `redacted_thinking`), and `gemini` (with `thinkingConfig` & `thoughtSignature`).
- **Full-Screen Terminal TUI**: Powered by Bubble Tea and Glamour with live Markdown/code rendering, collapsible thinking blocks (`Ctrl+T`), tool/subagent timers, inline approval cards, scrolling slash-command & argument autocomplete, and automatic plain-text fallback for pipes.
- **Guided `weft setup` Mode**: Interactive model selector and `models.dev` configuration wizard, pre-session validation diagnostics, and `/fix` to resolve config issues with an embedded specification assistant.
- **Multi-User & Container Ready**: Strict per-user isolation under `./data/users/<user>/{workspace,sessions}`, SHA-256 deduplicated lazy-loaded session assets, and process-group-safe built-in tools with `ask | auto | readonly` approval modes.

## Directory Layout

```text
<weft-root>/
├── .env                  # Optional local secrets (never injected into bash tools)
├── models/               # Model definitions (<name>.md; supports nested folders)
├── agents/               # Agent definitions (<name>.md; strongly bound to a model)
├── skills/               # Agent Skills (<name>/SKILL.md + companion files)
└── data/                 # Runtime state (mount a single Volume here in containers)
    └── users/<user>/
        ├── workspace/    # Working directory switched into automatically at startup
        └── sessions/<id>/{session.jsonl, assets/}
```

## Quick Start

```bash
# 1. Build the binary
go build -o ./bin/weft ./cmd/weft

# 2. Initialize and interactively configure a weft root directory
mkdir my-agent && cd my-agent
weft setup

# 3. Validate configs and start chatting
weft check
weft
```

Single-turn CLI execution with stdin piping, images, or NDJSON output:

```bash
weft run --agent default -i ./screenshot.png --output json "Analyze this layout"
weft run --user feishu_ou_123 -y "Create notes.md in my workspace"
```

## Documentation

- [Architecture & Design](./docs/architecture.md) — Single-root contract, containerization, multi-user storage, secret isolation, LLM protocols, and tools.
- [Configuration Reference](./docs/configuration.md) — Complete YAML front matter schemas for `models/`, `agents/`, `skills/`, and `.env`.
- [CLI, TUI & Setup Guide](./docs/cli-and-tui.md) — Subcommands, flags, environment variables, TUI shortcuts, slash commands, and `weft setup`.

## License

MIT © [Y.-K. Guo](./LICENSE)
