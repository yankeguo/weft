# weft

English | [简体中文](./README.zh.md)

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

`weft` is a lightweight, container-friendly Go AI agent built around **Filesystem-as-Configuration**.

Every model endpoint, agent persona, thinking policy, multimodal capability, skill, MCP server, and IM/HTTP channel lives as a plain Markdown file with YAML front matter in a single root directory. All runtime state—per-user workspaces, JSONL session logs, and deduplicated image assets—is isolated under `./data/`, so you can bake configuration into a container image and mount a single data volume.

## Highlights

- **Filesystem-as-Configuration**: Define models (`./models/*.md`), agents (`./agents/*.md`), skills (`./skills/*/SKILL.md`), MCP servers (`./mcp_servers/*.md`, supporting `stdio`, `sse`, and `streamable-http`), and IM/HTTP channels (`./channels/*.md`, supporting `feishu`, `wecom`, and generic `http` SSE) in readable Markdown with `${VAR}` / `${VAR:-default}` secret interpolation and isolated `.env` loading.
- **Built-In Multi-Channel Daemon (`weft serve`)**: Run Feishu (WebSocket long connection + CardKit streaming + interactive approval cards + rich chat tools), WeCom AI Bot (WebSocket long connection + native streaming + DM & group chats + template card approvals), and generic HTTP/SSE channels in a single container, with asymmetric per-channel tool exposure (`channel__*`) and cache-friendly `<channel_context>` prompt injection.
- **Native Multi-Protocol LLM Layer**: Built on Go's standard HTTP client and a streaming SSE parser (bounded to 32 MiB per event) supporting `openai`, `openai-responses`, `anthropic` (with `thinking.signature` / `redacted_thinking`), and `gemini` (with `thinkingConfig` & `thoughtSignature`).
- **Full-Screen Terminal TUI**: Powered by Bubble Tea and Glamour with live Markdown/code rendering, collapsible thinking blocks (`Ctrl+T`), tool/subagent timers, expandable inline approval cards, scrolling slash-command & argument autocomplete, and automatic plain-text fallback (`--no-tui` or pipes).
- **Guided `weft setup` Mode**: Interactive model selector and `models.dev` configuration wizard, pre-session validation diagnostics, and `/fix` to resolve config issues with an embedded specification assistant.
- **Single-Container Multi-User Isolation**: Kernel-enforced Linux per-user UID/GID separation (automatically active in Docker containers, no `docker.sock` or `--privileged` needed), Go `os.OpenRoot` symlink-safe workspace confinement, allowlisted `bash` environments, and SHA-256 deduplicated lazy-loaded session assets under `./data/users/<user>/`.

## Directory Layout

```text
<weft-root>/
├── .env                  # Optional local secrets (never injected into bash tools)
├── models/               # Model definitions (<name>.md; supports nested folders)
├── agents/               # Agent definitions (<name>.md; strongly bound to a model)
├── skills/               # Agent Skills (<name>/SKILL.md + companion files)
├── mcp_servers/          # MCP server definitions (<name>.md; stdio, sse, streamable-http)
├── channels/             # IM & HTTP channel definitions (<name>.md; 1 channel = 1 bound agent)
└── data/                 # Runtime state (mount a single Volume here in containers)
    ├── channels/<name>/  # Per-channel persistent state (threads.json, dedup.json, approvals.json)
    └── users/<user>/
        ├── env.json      # Per-user secrets/env vars set via `/set` (0600 root:root)
        ├── workspace/    # Working directory switched into automatically at startup
        └── sessions/<id>/{session.jsonl, assets/}
```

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

Single-turn CLI execution with stdin piping, images, or NDJSON output:

```bash
weft run --agent default -i ./screenshot.png --output json "Analyze this layout"
weft run --user feishu_ou_123 -y "Create notes.md in my workspace"
```

## Container Usage (Multi-Stage Fat Image)

The official image (`ghcr.io/yankeguo/weft:latest`, also mirrored to `docker.io/yankeguo/weft` and `quay.io/yankeguo/weft`, or pinned `:<version>`) is intentionally lightweight (Alpine + a single static `CGO_ENABLED=0` binary at `/usr/local/bin/weft`).

When your agent needs a rich ("fat") runtime environment—such as `python3`, `node`, `git`, `jq`, or custom internal CLIs—pull the static `weft` binary into your own base image via a multi-stage `Dockerfile` and run `weft` as the container's main process:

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
docker run --rm -it -e ANTHROPIC_API_KEY -v my-agent-data:/weft/data my-agent
# Or run configured channels in ./channels/ as a multi-user daemon:
docker run --rm -e ANTHROPIC_API_KEY -e FEISHU_APP_SECRET -v my-agent-data:/weft/data my-agent serve
```

## Documentation

- [Architecture & Design](./docs/architecture.md) — Single-root contract, containerization, multi-user storage, secret isolation, LLM protocols, and tools.
- [Configuration Reference](./docs/configuration.md) — Complete YAML front matter schemas for `models/`, `agents/`, `skills/`, `mcp_servers/`, and `.env`.
- [CLI, TUI & Setup Guide](./docs/cli-and-tui.md) — Subcommands, flags, environment variables, TUI shortcuts, slash commands, and `weft setup`.

## License

MIT © [Y.-K. Guo](./LICENSE)
