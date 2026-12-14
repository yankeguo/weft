# weft

[English](./README.md) | 简体中文

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

`weft` 是一个基于**文件系统即配置（Filesystem-as-Configuration）**理念、面向容器化部署设计的轻量化 Go AI 智能体。

所有模型接入参数、Agent 角色设定、思考强度、图片能力、Skill 扩展、MCP 服务器与 IM/HTTP 渠道均以带 YAML Front Matter 的 Markdown 文件存放在单一根目录中；所有运行时持久化状态（渠道路由/去重/审批、多用户工作区、每用户私有环境变量、JSONL 会话日志与去重图片资产）统一收敛在 `./data/` 下，可直接将配置打包进容器镜像并挂载单一数据卷运行。

## 核心特性

- **文件系统即配置**：以 Markdown 文件定义模型（`./models/*.md`）、智能体（`./agents/*.md`）、技能（`./skills/*/SKILL.md`）、MCP 服务器（`./mcp_servers/*.md`，原生支持 `stdio`、`sse`、`streamable-http`）与渠道入口（`./channels/*.md`，原生支持 `feishu`、`wecom`、`dingtalk` 与通用 `http` SSE），支持 `${VAR}` / `${VAR:-default}` 变量插值、隔离式 `.env` 加载以及每用户独立 `user_env` 凭据。
- **内置多渠道常驻服务（`weft serve`）**：单容器运行飞书（WebSocket 长连接免公网域名，或加密 Webhook + CardKit v1 流式卡片 + Card JSON 2.0 交互审批 + 群历史/表情/卡片/群成员工具）、企业微信智能机器人（出向 WebSocket 长连接免公网域名 + 原生流式回复 + 单聊/群聊 `@` 提及 + `template_card` 审批 + WebSocket 分片媒体上传）、钉钉（Stream 模式出向 WebSocket 长连接免公网域名 + 可选 AI 卡片流式 + 零模板/原生卡片审批 + 媒体收发）与通用 HTTP/SSE 渠道，采用 1:1 渠道-Agent 强绑定、按渠道真实能力动态注入 `channel__*` 工具以及对 KV Cache 友好的 `<channel_context>` 提示词注入。
- **轻量化自研多协议 LLM 层**：基于 Go 标准库 HTTP 与流式 SSE 解析器（单事件上限 32 MiB），原生支持 `openai`、`openai-responses`、`anthropic`（跨轮保留 `thinking.signature` / `redacted_thinking`）与 `gemini`（保留 `thinkingConfig` 与 `thoughtSignature`）。
- **全屏终端 TUI**：基于 Bubble Tea + Glamour 实现实时 Markdown/代码高亮渲染、可折叠思考块（`Ctrl+T`）、工具/子智能体耗时卡片、可展开内联工具审批卡片、可滚动斜杠命令及参数补全浮层；支持 `--no-tui` 或非 TTY 管道模式自动降级为纯文本输出。
- **引导式 `weft setup` 配置模式**：内置统一模型选择界面与 `models.dev` 实时配置向导、启动前配置检查诊断卡片、`/channels` 与 `/check` 巡检，以及 `/fix` 一键将问题注入对话快速修复。
- **单容器内核级多用户隔离**：无需 `docker.sock` 或 `--privileged`，Linux 容器内自动启用按用户分 UID/GID 的系统级降权隔离 + Go `os.OpenRoot` 防软链逃逸 + 按作用域隔离的每用户 `env.json` 与 `bash` 环境变量白名单，配合 `./data/users/<user>/` 会话与去重图片资产隔离及 `ask | auto | readonly` 审批策略。

## 目录结构概览

```text
<weft-root>/
├── .env                  # 可选本地密钥（绝不默认继承至 bash 工具子进程）
├── models/               # 模型定义（<name>.md，支持子目录分组）
├── agents/               # 智能体定义（<name>.md，强绑定指定或默认模型）
├── skills/               # Agent Skills（<name>/SKILL.md 及附带资源）
├── mcp_servers/          # MCP 服务器定义（<name>.md，支持 stdio / sse / streamable-http）
├── channels/             # IM 与 HTTP 渠道定义（<name>.md，1 渠道强绑定 1 Agent，支持多实例）
└── data/                 # 运行时持久化状态（容器部署仅需挂载此单一数据卷）
    ├── channels/<name>/  # 各渠道独立持久化状态（threads.json、dedup.json、approvals.json）
    └── users/<user>/
        ├── env.json      # 通过 `weft env set` 或 `/set` 保存的每用户环境变量（0600 root:root）
        ├── workspace/    # CLI/TUI 模式下启动后自动切入的用户工作目录
        └── sessions/<id>/{session.jsonl, assets/}
```

完整运行时目录结构（含 Linux 多 UID 的 `home/`、`tmp/`、`.uidmap.json` 与权限加固策略）见 [架构与核心设计](./docs/architecture.zh.md#1-单一根目录契约与容器化)。

## 快速开始

```bash
# 1. 构建可执行文件（可选先内嵌一份 models.dev 离线快照作为 fallback；Docker 镜像构建会自动执行）
go generate ./internal/modelsdev
go build -o ./bin/weft ./cmd/weft

# 2. 初始化并交互式配置 weft 根目录
mkdir my-agent && cd my-agent
weft setup

# 3. 校验配置并进入全屏交互对话
weft check
weft
```

单次命令行调用、每用户环境变量与多渠道常驻服务：

```bash
# 单次命令行调用（支持图片输入与 NDJSON 流式输出）
weft run --agent default -i ./screenshot.png --output json "分析这个界面布局问题"
weft run --user feishu_ou_123 -y "在我的 workspace 里创建 notes.md"

# 管理 Skill 与 MCP 所需的每用户独立凭据（TTY 下隐藏输入，避免泄露到 Shell 历史）
weft env set UPLOAD_TOKEN
weft env list

# 启动 ./channels/ 中全部已启用渠道（并在 :8080 暴露 /healthz 与 HTTP 渠道）
weft serve --listen :8080
```

## 容器化使用（Multi-Stage 嵌入自定义 Fat 镜像）

官方镜像 `ghcr.io/yankeguo/weft:latest`（同步发布至 `docker.io/yankeguo/weft` 与 `quay.io/yankeguo/weft`，均支持按版本固定 `:<version>`）本身是极轻量化镜像（Alpine + 位于 `/usr/local/bin/weft` 的 `CGO_ENABLED=0` 静态二进制）。

实际场景中，智能体通常需要丰富的工具链（如 `python3`、`node`、`git`、`jq` 或内部 CLI）。推荐通过 Docker **multi-stage** 直接从官方镜像拷贝静态 `weft` 二进制到你自己的 **fat 基础镜像** 中，并将 `weft` 作为容器主进程（`ENTRYPOINT`，内置 PID 1 僵尸进程清理与信号转发）：

```dockerfile
FROM ghcr.io/yankeguo/weft:latest AS weft

# 选用任意包含所需工具链的 fat 基础镜像（Ubuntu / Debian / Python / Node 等均可）
FROM ubuntu:26.04

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates git curl jq python3 \
 && rm -rf /var/lib/apt/lists/*

# 拷贝零依赖静态二进制（同时兼容 glibc 与 musl 镜像）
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

# 交互式终端会话
docker run --rm -it -e ANTHROPIC_API_KEY -v my-agent-data:/weft/data my-agent

# 多用户 IM/HTTP 常驻服务（设置 WEFT_LISTEN=:8080 也可为纯长连接渠道开启 GET /healthz 探针）
docker run --rm -p 8080:8080 \
  -e ANTHROPIC_API_KEY -e FEISHU_APP_ID -e FEISHU_APP_SECRET -e WEFT_LISTEN=:8080 \
  -v my-agent-data:/weft/data my-agent serve
```

## 详细文档

- [架构与核心设计](./docs/architecture.zh.md) — 单一根目录契约、容器化与 PID 1 清理器、密钥与 `user_env` 隔离模型、Linux 多 UID 沙箱、提示词装配、多协议 LLM 层、内置/渠道工具与审批机制。
- [配置参考手册](./docs/configuration.zh.md) — `models/`、`agents/`、`skills/`、`mcp_servers/`、`user_env`、`channels/`（飞书、企业微信智能机器人、钉钉 Stream、HTTP/SSE API）、`.env` 与 `weft check` 完整 Schema 与端到端配置指南。
- [CLI、TUI 与 Setup 指南](./docs/cli-and-tui.zh.md) — 子命令与参数、`weft serve` 运维指南、`weft env` 凭据管理、TUI 快捷键、对话/IM 渠道/Setup 斜杠命令以及 `weft setup` 向导流程。

## 开源协议

MIT © [Y.-K. Guo](./LICENSE)
