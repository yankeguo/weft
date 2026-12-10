# weft

[English](./README.md) | 简体中文

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

`weft` 是一个基于**文件系统即配置（Filesystem-as-Configuration）**理念、面向容器化部署设计的轻量化 Go AI 智能体。

所有模型接入参数、Agent 角色设定、思考强度、图片能力、Skill 扩展、MCP 服务器与 IM/HTTP 渠道均以带 YAML Front Matter 的 Markdown 文件存放在单一根目录中；所有运行时持久化数据（多用户工作区、JSONL 会话日志与去重图片资产）统一收敛在 `./data/` 下，可直接将配置打包进容器镜像并挂载单一数据卷运行。

## 核心特性

- **文件系统即配置**：以 Markdown 文件定义模型（`./models/*.md`）、智能体（`./agents/*.md`）、技能（`./skills/*/SKILL.md`）、MCP 服务器（`./mcp_servers/*.md`，原生支持 `stdio`、`sse`、`streamable-http`）与渠道入口（`./channels/*.md`，原生支持 `feishu`、`wecom` 与通用 `http` SSE），支持 `${VAR}` / `${VAR:-default}` 变量插值与隔离式 `.env` 加载。
- **内置多渠道常驻服务（`weft serve`）**：单容器直连飞书（WebSocket 长连接免公网域名 + CardKit 流式卡片 + 交互审批卡片 + 群历史/表情/卡片富工具）、企业微信智能机器人（WebSocket 长连接免公网域名 + 原生流式回复 + 单聊/群聊 + `template_card` 审批 + 分片媒体上传）与通用 HTTP/SSE 渠道，采用非对称渠道能力分层，按渠道真实能力动态注入 `channel__*` 工具与 `<channel_context>` 规范。
- **轻量化自研多协议 LLM 层**：基于 Go 标准库 HTTP 与流式 SSE 解析器（单事件上限 32 MiB），原生支持 `openai`、`openai-responses`、`anthropic`（跨轮保留 `thinking.signature` / `redacted_thinking`）与 `gemini`（保留 `thinkingConfig` 与 `thoughtSignature`）。
- **全屏终端 TUI**：基于 Bubble Tea + Glamour 实现实时 Markdown/代码高亮渲染、可折叠思考块（`Ctrl+T`）、工具/子智能体耗时卡片、可展开内联工具审批卡片、可滚动斜杠命令及参数补全浮层；支持 `--no-tui` 或非 TTY 管道模式自动降级为纯文本输出。
- **引导式 `weft setup` 配置模式**：内置统一模型选择界面与 `models.dev` 实时配置向导、启动前配置检查诊断卡片，以及 `/fix` 一键将问题注入对话快速修复。
- **单容器内核级多用户隔离**：无需 `docker.sock` 或 `--privileged`，Linux 容器内自动启用按用户分 UID/GID 的系统级降权隔离 + Go `os.OpenRoot` 防软链逃逸 + `bash` 环境变量白名单清洗，配合 `./data/users/<user>/` 会话与去重图片资产隔离及 `ask | auto | readonly` 审批策略。

## 目录结构概览

```text
<weft-root>/
├── .env                  # 可选本地密钥（绝不泄漏至 bash 子进程环境）
├── models/               # 模型定义（<name>.md，支持子目录分组）
├── agents/               # 智能体定义（<name>.md，强绑定指定或默认模型）
├── skills/               # Agent Skills（<name>/SKILL.md 及附带资源）
├── mcp_servers/          # MCP 服务器定义（<name>.md，支持 stdio / sse / streamable-http）
├── channels/             # IM 与 HTTP 渠道定义（<name>.md，强绑定单个 Agent，支持同/多类型多实例）
└── data/                 # 运行时持久化数据（容器部署仅需挂载此单一 Volume）
    ├── channels/<name>/  # 各渠道独立持久化状态（threads.json、dedup.json、approvals.json）
    └── users/<user>/
        ├── env.json      # 通过 `/set` 保存的每用户独立环境变量（0600 root:root）
        ├── workspace/    # 启动后自动切入的用户工作目录
        └── sessions/<id>/{session.jsonl, assets/}
```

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

单次命令行调用（支持管道输入、多模态图片与 NDJSON 输出）：

```bash
weft run --agent default -i ./screenshot.png --output json "分析这个界面布局问题"
weft run --user feishu_ou_123 -y "在我的 workspace 里创建 notes.md"
```

## 容器化使用（Multi-Stage 嵌入自定义 Fat 镜像）

官方镜像 `ghcr.io/yankeguo/weft:latest`（同步发布至 `docker.io/yankeguo/weft` 与 `quay.io/yankeguo/weft`，均支持按版本固定 `:<version>`）本身是极轻量化镜像（Alpine + 位于 `/usr/local/bin/weft` 的 `CGO_ENABLED=0` 静态二进制）。

实际场景中，智能体通常需要丰富的工具链（如 `python3`、`node`、`git`、`jq` 或内部 CLI）。推荐通过 Docker **multi-stage** 直接从官方镜像拷贝静态 `weft` 二进制到你自己的 **fat 基础镜像** 中，并将 `weft` 作为容器主进程（`ENTRYPOINT`）：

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
docker run --rm -it -e ANTHROPIC_API_KEY -v my-agent-data:/weft/data my-agent
# 或以多用户常驻模式启动 ./channels/ 中配置的 IM/HTTP 渠道：
docker run --rm -e ANTHROPIC_API_KEY -e FEISHU_APP_SECRET -v my-agent-data:/weft/data my-agent serve
```

## 详细文档

- [架构与核心设计](./docs/architecture.zh.md) — 单一根目录契约、容器化部署、多用户与会话资产存储、凭据隔离、多协议 LLM 层与内置工具。
- [配置参考手册](./docs/configuration.zh.md) — `./models/*.md`、`./agents/*.md`、`./skills/*/SKILL.md`、`./mcp_servers/*.md` 与 `.env` 完整 Schema 与示例。
- [CLI、TUI 与 Setup 指南](./docs/cli-and-tui.zh.md) — 子命令、参数与环境变量、TUI 快捷键、斜杠命令以及 `weft setup` 向导流程。

## 开源协议

MIT © [Y.-K. Guo](./LICENSE)
