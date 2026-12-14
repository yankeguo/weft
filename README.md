# weft

English | [简体中文](./README.zh.md)

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

`weft` is a lightweight, container-friendly Go AI agent built around **Filesystem-as-Configuration**.

Every model endpoint, agent persona, thinking policy, multimodal capability, skill, MCP server, and IM/HTTP channel lives as a plain Markdown file with YAML front matter in a single root directory. All runtime state—per-channel routing/dedup/approvals, per-user workspaces, private user environment variables, JSONL session logs, and deduplicated image assets—is isolated under `./data/`, so you can bake configuration into a container image and mount a single data volume.

## Highlights

- **Filesystem-as-Configuration**: Define models (`./models/*.md`), agents (`./agents/*.md`), skills (`./skills/*/SKILL.md`), MCP servers (`./mcp_servers/*.md`, supporting `stdio`, `sse`, and `streamable-http`), and IM/HTTP channels (`./channels/*.md`, supporting `feishu`, `wecom`, `dingtalk`, and generic `http` SSE) in readable Markdown with `${VAR}` / `${VAR:-default}` secret interpolation, isolated `.env` loading, and per-user `user_env` credentials.
- **Built-In Multi-Channel Daemon (`weft serve`)**: Run Feishu (WebSocket long connection with no public domain needed, or encrypted Webhook + CardKit v1 streaming + Card JSON 2.0 interactive approvals + chat history/reactions/cards/member tools), WeCom AI Bot (outbound WebSocket long connection with no public domain needed + native streaming + DM & group `@` chats + `template_card` approvals + chunked WebSocket media upload), DingTalk (Stream Mode outbound WebSocket with no public domain needed + optional AI Card streaming + zero-template or native card approvals + media upload/download), and generic HTTP/SSE channels in a single container, with 1:1 channel-to-agent binding, asymmetric per-channel `channel__*` tool exposure, and cache-friendly `<channel_context>` prompt injection.
- **Native Multi-Protocol LLM Layer**: Built on Go's standard HTTP client and a streaming SSE parser (bounded to 32 MiB per event) supporting `openai`, `openai-responses`, `anthropic` (with `thinking.signature` / `redacted_thinking`), and `gemini` (with `thinkingConfig` & `thoughtSignature`).
- **Full-Screen Terminal TUI**: Powered by Bubble Tea and Glamour with live Markdown/code rendering, collapsible thinking blocks (`Ctrl+T`), tool/subagent timers, expandable inline approval cards, scrolling slash-command & argument autocomplete, and automatic plain-text fallback (`--no-tui` or pipes).
- **Guided `weft setup` Mode**: Interactive model selector and `models.dev` configuration wizard, pre-session validation diagnostics, `/channels` & `/check` inspection, and `/fix` to resolve config issues with an embedded specification assistant.
- **Single-Container Multi-User Isolation**: Kernel-enforced Linux per-user UID/GID separation (automatically active in Docker containers, no `docker.sock` or `--privileged` needed), Go `os.OpenRoot` symlink-safe workspace confinement, scoped per-user `env.json` & allowlisted `bash` environments, SHA-256 deduplicated lazy-loaded session assets under `./data/users/<user>/`, and `ask | auto | readonly` approval policies.

## Directory Layout

```text
<weft-root>/
├── .env                  # Optional local secrets (never inherited by bash tools)
├── models/               # Model definitions (<name>.md; supports nested folders)
├── agents/               # Agent definitions (<name>.md; strongly bound to a model)
├── skills/               # Agent Skills (<name>/SKILL.md + companion files)
├── mcp_servers/          # MCP server definitions (<name>.md; stdio, sse, streamable-http)
├── channels/             # IM & HTTP channel definitions (<name>.md; 1 channel = 1 bound agent, multi-instance)
└── data/                 # Runtime state (mount a single volume here in containers)
    ├── channels/<name>/  # Per-channel persistent state (threads.json, dedup.json, approvals.json)
    └── users/<user>/
        ├── env.json      # Per-user env vars set via `weft env set` or `/set` (0600 root:root)
        ├── workspace/    # Working directory switched into automatically in CLI/TUI mode
        └── sessions/<id>/{session.jsonl, assets/}
```

See [Architecture & Design](./docs/architecture.md#1-single-root-contract-and-containerization) for the complete runtime layout (including Linux multi-UID `home/`, `tmp/`, `.uidmap.json`, and permission hardening).

## Quick Start

```bash
# 1. Build the binary (optionally embed a models.dev fallback snapshot first; Docker builds do this automatically)
go generate ./internal/modelsdev
go build -o ./bin/weft ./cmd/weft

# 2. Initialize and interactively configure a weft root directory
mkdir my-agent && cd my-agent
weft setup

# 3. Validate configs and start chatting
weft check
weft
```

Single-turn execution, per-user credentials, and multi-channel daemon mode:

```bash
# Single-turn CLI execution with images or NDJSON output
weft run --agent default -i ./screenshot.png --output json "Analyze this layout"
weft run --user feishu_ou_123 -y "Create notes.md in my workspace"

# Manage per-user credentials for skills & MCP servers (prompts securely without shell history)
weft env set UPLOAD_TOKEN
weft env list

# Run all enabled channels in ./channels/ (expose /healthz & HTTP channels on :8080)
weft serve --listen :8080
```

## Container Usage (Multi-Stage Fat Image)

The official image (`ghcr.io/yankeguo/weft:latest`, also mirrored to `docker.io/yankeguo/weft` and `quay.io/yankeguo/weft`, or pinned `:<version>`) is intentionally lightweight (Alpine + a single static `CGO_ENABLED=0` binary at `/usr/local/bin/weft`).

When your agent needs a rich ("fat") runtime environment—such as `python3`, `node`, `git`, `jq`, or custom internal CLIs—pull the static `weft` binary into your own base image via a multi-stage `Dockerfile` and run `weft` as the container's main process (with built-in PID 1 zombie reaping and signal forwarding):

```dockerfile
FROM ghcr.io/yankeguo/weft:latest AS weft

# Start from any fat base image containing the tools your agent needs
FROM ubuntu:26.04

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates git curl jq python3 \
 && rm -rf /var/lib/apt/lists/*

# Copy the static weft binary (works across glibc and musl images)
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

```bash
docker build -t my-agent .

# Interactive terminal session
docker run --rm -it -e ANTHROPIC_API_KEY -v my-agent-data:/weft/data my-agent

# Multi-user IM/HTTP daemon (`WEFT_LISTEN=:8080` also enables GET /healthz for WS-only bots)
docker run --rm -p 8080:8080 \
  -e ANTHROPIC_API_KEY -e FEISHU_APP_ID -e FEISHU_APP_SECRET -e WEFT_LISTEN=:8080 \
  -v my-agent-data:/weft/data my-agent serve
```

## Documentation

- [Architecture & Design](./docs/architecture.md) — Single-root contract, containerization & PID 1 reaper, secret & `user_env` isolation model, multi-user Linux UID sandboxing, prompt assembly, LLM protocols, built-in & channel tools, and approval policies.
- [Configuration Reference](./docs/configuration.md) — Complete YAML schemas & end-to-end setup guides for `models/`, `agents/`, `skills/`, `mcp_servers/`, `user_env`, `channels/` (Feishu, WeCom AI Bot, DingTalk Stream, HTTP/SSE API), `.env`, and `weft check`.
- [CLI, TUI & Setup Guide](./docs/cli-and-tui.md) — Subcommands & flags, `weft serve` daemon operations, `weft env` credential CLI, TUI shortcuts, Chat / IM / Setup slash commands, and the `weft setup` wizard.

## License

MIT © [Y.-K. Guo](./LICENSE)
