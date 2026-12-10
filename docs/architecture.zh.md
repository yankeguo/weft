# 架构与核心设计

[English](./architecture.md) | 简体中文 · [返回 README](../README.zh.md)

`weft` 围绕少量清晰、严格的运行时契约设计，确保所有智能体配置均可版本控制、易于审查，并天然适合容器化部署。

---

## 1. 单一根目录契约与容器化

`weft` 始终在包含 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 或 `./channels/` 的 **weft 根目录**启动。

```text
<weft-root>/                      # 启动目录（容器内如 WORKDIR /weft）
├── .env                          # 可选本地密钥（绝不提交至 Git）
├── models/                       # 模型定义（通过 default: true 指定默认模型）
│   ├── claude-sonnet.md
│   └── openai/gpt-5.md
├── agents/                       # 智能体定义（通过 default: true 指定默认 Agent）
│   ├── default.md
│   └── reviewer.md
├── skills/                       # 标准 Agent Skills（按需渐进式披露）
│   └── code-review/
│       └── SKILL.md
├── mcp_servers/                  # MCP 服务器定义（stdio / sse / streamable-http）
│   └── github.md
├── channels/                     # IM 与 HTTP 渠道定义（1 渠道强绑定 1 Agent，支持多实例并存）
│   ├── feishu-1.md
│   ├── feishu-2.md
│   └── wecom-1.md
└── data/                         # 全部运行时持久化状态（容器部署挂载单一 Volume）
    ├── channels/                 # 各渠道独立持久化状态目录（0700 root:root）
    │   └── <channel-name>/
    │       ├── threads.json      # 线程到会话路由映射
    │       ├── dedup.json        # 近期已处理消息 ID 去重记录
    │       └── approvals.json    # 会话级工具审批记忆
    └── users/
        ├── cli/
        │   ├── workspace/        # 启动后进程 cwd 自动切换至此目录
        │   └── sessions/
        │       └── <session-id>/
        │           ├── session.jsonl
        │           └── assets/
        └── <user>/               # 其他渠道/外部用户，目录布局完全一致
            ├── workspace/
            └── sessions/...
```

### 启动目录与工作区行为

- 在常规运行模式（`weft`、`weft chat`、`weft run`）下，`weft` 从启动根目录加载配置，随后解析并创建 `./data/users/<user>/workspace/`，自动执行 `os.Chdir` 切入该目录，确保文件工具与 `bash` 命令默认仅操作当前用户的工作区。
- 内存中始终保留原始启动根目录路径，因此即使切换了工作目录，`/reload` 仍会准确从 weft 根目录重新加载 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 与 `./.env`（并平滑重置已缓存的 MCP 连接）。
- 在 `weft setup` 模式下，`weft` 直接在根目录工作，便于就地编排与校验配置文件，且不会在 `./data/users/` 下产生持久化会话。
- 在 `weft serve` 常驻多用户模式下，`weft` 不会调用全局 `os.Chdir`，且支持同时运行多个同类型或跨类型渠道实例（例如 `feishu-1 → agent1`、`feishu-2 → agent2`、`wecom-1 → agent3`）；每个并发回合均通过独立的 `sandbox.FS`（`os.OpenRoot`）、用户/群隔离上下文、热复用 MCP 连接池与独立的渠道状态目录（`data/channels/<channel-name>/{threads.json, dedup.json, approvals.json}`）隔离运行。

### 容器打包思路

官方多架构镜像（`linux/amd64`、`linux/arm64`）同步发布至 GHCR、Docker Hub 与 Quay.io：

- `ghcr.io/yankeguo/weft`、`docker.io/yankeguo/weft`、`quay.io/yankeguo/weft`
- `:latest` — 由 `main` 主分支构建推送
- `:<version>` — 由 Git Tag 去除前缀 `v` 后构建推送（例如 `v0.2.0` → `0.2.0`）

由于全部静态配置均位于根目录，而全部可变运行时数据均收敛在 `./data/`，支持两种常见打包方式：

1. **基于官方轻量镜像直接构建**（极小 Alpine 体积）：

```dockerfile
FROM ghcr.io/yankeguo/weft:latest
WORKDIR /weft
COPY models/ ./models/
COPY agents/ ./agents/
COPY skills/ ./skills/
COPY mcp_servers/ ./mcp_servers/
VOLUME ["/weft/data"]
```

2. **Multi-Stage 嵌入自定义 Fat 镜像**（推荐：当 `bash` 工具需要 Python、Node、Git 或业务 CLI 时）：直接从官方镜像拷贝零依赖静态二进制 `/usr/local/bin/weft` 到任意 fat 基础镜像，并设置 `ENTRYPOINT ["/usr/local/bin/weft"]` 让 `weft` 作为主进程运行：

```dockerfile
FROM ghcr.io/yankeguo/weft:latest AS weft
FROM python:3.15-slim

RUN apt-get update && apt-get install -y --no-install-recommends git curl jq \
 && rm -rf /var/lib/apt/lists/*

COPY --from=weft /usr/local/bin/weft /usr/local/bin/weft

WORKDIR /weft
COPY models/ ./models/
COPY agents/ ./agents/
COPY skills/ ./skills/
COPY mcp_servers/ ./mcp_servers/

VOLUME ["/weft/data"]
ENTRYPOINT ["/usr/local/bin/weft"]
```

运行时通过容器环境变量注入 API Key（进程环境变量始终优先于 `./.env`）。

### 内置 PID 1 僵尸进程清理与信号转发

当 `weft` 作为容器主进程（Linux `PID 1`，如 `ENTRYPOINT ["/usr/local/bin/weft"]`）运行时，会自动充当内置轻量化 init 守护进程（无需额外引入 `tini` 或 `dumb-init`）：

- 以子进程方式自举真正的 `weft` 业务进程，彻底避免全局 `wait4(-1)` 回收僵尸进程与 Go 标准库 `os/exec.Cmd.Wait` 之间的竞态条件。
- 持续通过 `SIGCHLD` 与非阻塞 `wait4(-1, WNOHANG)` 回收所有托管至 PID 1 的孤儿僵尸进程。
- 将容器信号（`SIGTERM`、`SIGINT`、`SIGHUP`、`SIGQUIT`、`SIGUSR1`、`SIGUSR2`、`SIGWINCH`）透明转发给子进程；交互式 `docker run -it` 场景下自动将子进程置为前台进程组（避免 `Ctrl+C` 双重信号），并在子进程退出后原样透传其 POSIX 退出码。

---

## 2. 凭据隔离机制

- 配置文件支持 `${VAR}`、`${VAR:-default}` 与 `${VAR-default}` 变量插值（`$$` 转义为字面量 `$`）。
- 查找优先级：**进程环境变量优先**，缺失时回退至根目录 `./.env`。
- `./.env` 仅解析进独立的内存映射表用于配置渲染，**不会**写入 `os.Environ()`。
- 用户会话中的 `bash` 工具默认采用**环境变量白名单**运行（仅保留 `PATH`、独立 `HOME`/`TMPDIR` 与常规语言/代理/工具链变量），容器传入的 `ANTHROPIC_API_KEY`、`OPENAI_API_KEY` 等密钥、`.env` 内容及 `WEFT_*` 变量默认**绝不会**被子进程继承。若某些 Skill 脚本需要在 `bash` 中访问外部服务密钥，可通过 `WEFT_BASH_ENV_PASS` 显式配置逗号分隔的变量名或通配符模式（如 `WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*`，按「进程环境变量优先、回退 `./.env`」解析；`WEFT_*` 控制变量、沙箱保留变量以及 `LD_*`/`DYLD_*`/`ENV`/`BASH_ENV`/`IFS`/`CDPATH`/`GCONV_PATH` 等加载器/Shell 注入变量始终禁止覆盖/透传）。
- `weft check` 与 `weft setup` 会自动检测模型与 MCP 配置中的疑似硬编码密钥（`sk-`、`AIza`、`xai-`、`gsk_`、`ghp_`、`github_pat_`、`glpat-`、`xoxb-`、`Bearer ` 等）及未设置环境变量，同时校验 `WEFT_BASH_ENV_PASS`、`WEFT_APPROVAL` 与 `--isolation strict` 可用性。

---

## 3. 多用户隔离与会话资产存储

每个用户身份（默认 `cli`，可通过 `--user <id>` 或 `WEFT_USER` 切换）在 `./data/users/<user>/` 下拥有独立目录树：

- `workspace/` — 首次运行时自动创建的用户工作目录（`0700`）。
- `home/` — 用户独立的 `HOME` 目录（`0700`，仅在开启 Linux 多 UID 隔离时创建），承接 `.cache`、`.config`、`.gitconfig` 等缓存而不污染 `workspace/`。
- `tmp/` — 用户独立的 `TMPDIR`（`0700`，仅在开启 Linux 多 UID 隔离时创建）。
- 在无法激活或关闭多 UID 隔离的环境（如 macOS、非 root Linux 或 `--isolation off`）下，保持宿主机原本的 `HOME`、`TMPDIR` 与 `XDG_*` 不被重写，同时继续保留环境变量密钥清洗与 `os.OpenRoot` 工作区监禁。
- `user.yaml` — 可选的用户元数据（`0600`，root 属主）。
- `sessions/<session-id>/` — 自包含的独立会话目录（`0700`，root 属主）：
  - `session.jsonl` — 追加式事件日志（`0600`，`meta`、`message`、`agent_switch`、`usage`）。
  - `assets/` — 二进制图片附件，按 `sha256[:16]` + 扩展名在会话内自动去重存储（单资产上限 20 MiB）。

### 单容器内核级多用户隔离机制

`weft` 无需挂载 `docker.sock`、无需 `--privileged`、也无需多容器/多 Pod 编排，在**单个普通容器内**即可提供内核级多用户隔离：

1. **Go `os.OpenRoot` 文件系统监禁（始终开启）**：
   - 所有内置文件工具（`read_file`、`write_file`、`edit_file`、`glob`、`grep`）及 `bash` 的 `workdir` 均通过 Go 标准库 `os.OpenRoot`（Linux 底层 `openat2(RESOLVE_BENEATH)`）访问。
   - 写操作严格限定在当前用户的 `workspace/` 内；读操作仅限 `workspace/` 与当前 Agent 被授权的 `./skills/<name>/`（只读）。任何 `..` 路径穿越或软链逃逸（如指向他人 workspace 或 `.env`）都会在内核层被拒绝。
2. **Linux 多 UID 系统级隔离（`--isolation auto | strict | off`，环境变量 `WEFT_ISOLATION`）**：
   - `auto`（默认）在 Linux 且以 UID 0 运行时（Docker 容器默认形态）自动开启；生产环境可设 `WEFT_ISOLATION=strict`，若无法开启多 UID 隔离则直接快速失败。
   - 为每个用户分配持久化、无冲突的独立 Linux UID/GID（`20000..60000`，通过 `flock` 并发安全地持久化在 `data/users/.uidmap.json`）。
   - 自动收紧目录权限：`.env`（`0600`）、`models/` / `agents/` / `mcp_servers/` / `channels/` / `data/channels/` / `sessions/`（`0700 root:root`）、`data/` / `data/users/` / `skills/`（`0711 root:root`，仅可穿过、禁止 `ls` 列举）、`data/users/<user>/`（`0710 root:<user-gid>`，即使用户在自己 workspace 内执行 `chmod 777`，其他用户仍会被挡在用户根目录外）、`workspace/` / `home/` / `tmp/`（`0700 <uid>:<gid>`）。
   - `bash` 与 `stdio` MCP 子进程均通过 `syscall.Credential` 降权至该用户的非 root UID/GID 并清空附加组（内核自动清零全部 Linux capabilities），同时启用 `umask 0077` 与白名单环境变量（`stdio` MCP 子进程仅额外叠加其自身配置中显式声明的 `env:`）；`write_file`/`edit_file` 写入文件时直接在打开的 FD 上 `f.Chown` 为 `<uid>:<gid>`，与 `bash` 权限无缝衔接。

### 核心存储保障

- **JSONL 不内联 Base64**：图片先原子落盘至 `assets/`，日志中仅记录可移植的相对路径 `asset_path` 与元信息。
- **按需懒加载（Lazy Hydration）**：列出或恢复会话时不读取二进制图片内容，仅在向 `vision: true` 模型发起请求前才将图片字节加载进内存。
- **轻量列表扫描**：`weft sessions` 与 `/sessions` 通过轻量扫描提取元数据、消息计数与用量，不反序列化完整消息正文。
- **原子清理**：删除会话（`weft sessions delete <id>`）直接移除整个会话目录及关联 `assets/`。
- **中断一致性保护**：若回合在工具调用中途被取消或中断，`weft` 会为未完成的 `tool_call` 自动补写合成错误 `tool_result` 并落盘，确保会话历史在所有模型协议下保持合法，后续对话不会出现 HTTP 400 损坏。

---

## 4. 系统提示词装配与 Agent 强绑定

`./agents/<name>.md` 中的每个 Agent 均**强绑定**其配置的 `model:`（省略时自动绑定标记 `default: true` 的默认模型），不支持脱离 Agent 单独切换模型，从而保持每个角色的行为与能力边界稳定可预期。

System Prompt 按固定确定顺序组装：

1. `<runtime_context>` — 当前用户、工作目录、操作系统/架构、当前日期、当前 Agent 与绑定模型能力。
2. 当前 Agent 的 Markdown 正文（`./agents/<name>.md`）。
3. 可选的模型专属附加提示词（`./models/<name>.md` 正文，非空时追加）。
4. `<available_skills>` — 当前 Agent 允许访问的 Skill 摘要清单（名称、描述与路径；当 `model.tools` 与 `load_skill` 开启时注入），运行时通过 `load_skill` 按需加载全文。
5. `<available_agents>` — 当前 Agent 的 `subagents:` 允许委派的子智能体摘要清单（当 `model.tools` 与 `delegate_agent` 开启时注入），通过 `delegate_agent` 调用。
6. `<mcp_servers>` — 当前 Agent 激活的 MCP 服务器的 `./mcp_servers/<name>.md` 正文使用指引与服务端握手返回的 `instructions`（当 `model.tools` 开启时注入）。
7. `<channel_context>` — 在渠道常驻模式（`weft serve`）下，注入当前渠道的稳定能力声明、格式规范、动态暴露的 `channel__*` 工具清单以及 `./channels/<name>.md` 正文指引（单条消息动态元数据随 User Message 附带，不破坏前缀 KV Cache）。

---

## 5. 多协议自研 LLM 层

`weft` 直接基于 Go 标准库 HTTP 与流式 SSE 解析器（`bufio.Reader`，单事件上限 32 MiB）实现多协议接入（零第三方 LLM SDK 依赖），并在流开始前针对瞬态错误（`429`、`500`、`502`、`503`、`504`、`529`，遵循 `Retry-After`）执行指数退避重试。

| 协议 (`provider`) | 接口端点 | 说明 |
| --- | --- | --- |
| `openai` | `<url>/chat/completions` | OpenAI Chat Completions；兼容 DeepSeek、OpenRouter、Groq、xAI、Mistral、Ollama、vLLM 及各类兼容网关。官方 `api.openai.com` 使用 `max_completion_tokens`（并在官方推理模型上自动省略 `temperature`/`top_p`），其余使用 `max_tokens`。 |
| `openai-responses` | `<url>/responses` | OpenAI Responses API，支持 `instructions`、`reasoning`（`effort` + `summary: auto`）与函数调用；在官方推理模型上自动省略 `temperature`/`top_p`。 |
| `anthropic` | `<url>/v1/messages` | Anthropic Messages API；跨轮保留 `thinking.signature` 与 `redacted_thinking`；支持 `budget_tokens` 与自适应 `output_config.effort`；开启思考时自动省略不兼容的 `temperature`/`top_p`。 |
| `gemini` | `<url>/models/<model>:streamGenerateContent?alt=sse` | Google Gemini API；跨轮保留 `thinkingConfig`（`thinkingBudget` / `thinkingLevel`）与 `thoughtSignature`；自动展开本地 `$ref`/`$defs`、扁平化可空 `anyOf`/`oneOf` 并清理不支持的 JSON Schema 字段（`$schema`、`additionalProperties` 等）。 |

### 多模态视觉能力保护

- 当当前 Agent 绑定模型的 `vision: false` 时，用户显式附加图片会立即快速失败并给出明确提示。
- 非视觉模型通过 `read_file` 读取图片时，返回友好工具错误而非原始字节。
- 恢复含历史图片的会话并切到非视觉模型时，历史图片会自动降级为可读的文本占位说明。

---

## 6. 内置工具与审批策略

| 工具 | 有副作用 | 说明 |
| --- | --- | --- |
| `read_file` | 否 | 读取文本文件（1-based `offset`/`limit` 行切片，UTF-8 安全截断）、列出目录，或在模型支持 `vision: true` 时读取图片（PNG/JPEG/WebP/GIF）。 |
| `glob` | 否 | 递归文件匹配，支持 `*` 与 `**` 通配符（默认跳过 `.git` 与 `node_modules`）。 |
| `grep` | 否 | 基于 Go 正则搜索文本文件（自动跳过二进制文件，支持 `glob` 过滤与 `ignore_case`）。 |
| `write_file` | **是** | 通过临时文件 + 原子重命名创建或覆写文本文件，自动创建父目录。 |
| `edit_file` | **是** | 精确文本替换（默认要求唯一匹配，可选 `replace_all: true`），原子写入并保留原文件权限。 |
| `bash` | **是** | 在独立进程组（`Setpgid: true`）中运行 `/bin/sh -c`，超时或中断时终止整个进程组；采用定常内存首尾缓冲（上限 32 KiB）捕获输出并对齐 UTF-8 边界。 |
| `load_skill` | 否 | 按需加载允许访问的 Skill 完整 `SKILL.md` 正文与伴随文件清单。 |
| `delegate_agent` | 否 | 在隔离上下文中将子任务委派给允许的子智能体（内置最大递归深度 `3` 保护）。 |

有副作用工具（`write_file`、`edit_file`、`bash`，以及按服务器 `approval` 策略判定为有副作用的 MCP 工具）受 `--approval` / `WEFT_APPROVAL` 策略控制：

- `ask`（TTY 默认）— 交互确认（`y` 放行一次 / `a` 本会话始终放行该工具 / `n` 拒绝）。
- `auto`（或 `-y` / `--yes`）— 自动放行全部有副作用工具。
- `readonly`（非 TTY `weft run` / `weft setup` 默认）— 拒绝所有有副作用工具，仅允许只读操作。

---

延伸阅读：[配置参考手册](./configuration.zh.md) · [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md)
