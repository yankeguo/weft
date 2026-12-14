# 架构与核心设计

[English](./architecture.md) | 简体中文 · [返回 README](../README.zh.md)

`weft` 围绕少量清晰、严格的运行时契约设计，确保所有智能体配置均可版本控制、易于审查，并天然适合容器化部署。

## 目录

- [1. 单一根目录契约与容器化](#1-单一根目录契约与容器化)
- [2. 凭据隔离与每用户环境变量](#2-凭据隔离与每用户环境变量)
- [3. 多用户隔离与会话资产存储](#3-多用户隔离与会话资产存储)
- [4. 系统提示词装配与 Agent 强绑定](#4-系统提示词装配与-agent-强绑定)
- [5. 多协议自研 LLM 层](#5-多协议自研-llm-层)
- [6. 工具体系与审批策略](#6-工具体系与审批策略)

---

## 1. 单一根目录契约与容器化

`weft` 始终在包含 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 或 `./channels/` 至少其一的 **weft 根目录**启动。

```text
<weft-root>/                      # 启动目录（容器内如 WORKDIR /weft）
├── .env                          # 可选本地密钥（0600，绝不提交至 Git）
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
    │       ├── dedup.json        # 近期已处理消息 ID 去重记录（15m TTL，上限 4096）
    │       └── approvals.json    # 会话级工具审批记忆
    └── users/
        ├── .uidmap.json          # 持久化 Linux UID/GID 分配表（0600 root:root）
        ├── cli/
        │   ├── env.json          # 每用户独立环境变量（0600 root:root，flock 并发锁）
        │   ├── user.yaml         # 可选用户元数据（0600 root:root）
        │   ├── .history          # TUI 输入历史（0600 root:root；绝不记录 /set）
        │   ├── home/             # 用户独立 HOME（开启 Linux 多 UID 隔离时创建）
        │   ├── tmp/              # 用户独立 TMPDIR（开启 Linux 多 UID 隔离时创建）
        │   ├── workspace/        # CLI/TUI 启动后进程 cwd 自动切换至此目录
        │   └── sessions/
        │       └── <session-id>/
        │           ├── session.jsonl
        │           └── assets/
        └── <user>/               # 其他渠道/外部用户，目录布局完全一致
            ├── env.json
            ├── workspace/
            └── sessions/...
```

### 启动目录与工作区行为

- 在常规运行模式（`weft`、`weft chat`、`weft run`）下，`weft` 从启动根目录加载配置，随后解析并创建 `./data/users/<user>/workspace/`，自动执行 `os.Chdir` 切入该目录，确保文件工具与 `bash` 命令默认仅操作当前用户的工作区。
- 内存中始终保留原始启动根目录路径，因此即使切换了工作目录，`/reload` 仍会准确从 weft 根目录重新加载 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/`、`./channels/` 与 `./.env`（并平滑重置已缓存的 MCP 连接）。
- 在 `weft setup` 模式下，`weft` 直接在根目录工作，便于就地编排与校验配置文件，且不会在 `./data/users/` 下产生持久化会话。
- 在 `weft serve` 常驻多用户模式下，`weft` 不会调用全局 `os.Chdir`，且支持同时运行多个同类型或跨类型渠道实例（例如 `feishu-1 → agent1`、`feishu-2 → agent2`、`wecom-1 → agent3`）；每个并发回合均通过独立的 `sandbox.FS`（`os.OpenRoot`）、用户/群隔离上下文、热复用 MCP 连接池与独立的渠道状态目录（`data/channels/<channel-name>/{threads.json, dedup.json, approvals.json}`）隔离运行。若磁盘上的渠道状态 JSON 损坏，`weft serve` 会将其自动隔离备份为 `<file>.corrupt-<timestamp>` 并打印告警继续启动，不会导致服务崩溃。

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
COPY channels/ ./channels/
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
COPY channels/ ./channels/

VOLUME ["/weft/data"]

# 用于 `weft serve` 常驻渠道部署（同时启用 HTTP/Webhook 路由与 GET /healthz 探针）：
# ENV WEFT_LISTEN=:8080
# EXPOSE 8080
# CMD ["serve"]

ENTRYPOINT ["/usr/local/bin/weft"]
```

运行时通过容器环境变量注入 API Key 与渠道凭据（进程环境变量始终优先于 `./.env`）。

### 内置 PID 1 僵尸进程清理与信号转发

当 `weft` 作为容器主进程（Linux `PID 1`，如 `ENTRYPOINT ["/usr/local/bin/weft"]`）运行时，会自动充当内置轻量化 init 守护进程（无需额外引入 `tini` 或 `dumb-init`）：

- 以子进程方式自举真正的 `weft` 业务进程，彻底避免全局 `wait4(-1)` 回收僵尸进程与 Go 标准库 `os/exec.Cmd.Wait` 之间的竞态条件。
- 持续通过 `SIGCHLD` 与非阻塞 `wait4(-1, WNOHANG)` 回收所有托管至 PID 1 的孤儿僵尸进程。
- 将容器信号（`SIGTERM`、`SIGINT`、`SIGHUP`、`SIGQUIT`、`SIGUSR1`、`SIGUSR2`、`SIGWINCH`）透明转发给子进程；交互式 `docker run -it` 场景下自动将子进程置为前台进程组（避免 `Ctrl+C` 双重信号），并在子进程退出后原样透传其 POSIX 退出码。

---

## 2. 凭据隔离与每用户环境变量

### 运维级密钥与 `.env` 隔离

- 配置文件支持 `${VAR}`、`${VAR:-default}` 与 `${VAR-default}` 变量插值（`$$` 转义为字面量 `$`）。
- 系统级查找优先级：**进程环境变量优先**，缺失时回退至根目录 `./.env`。
- `./.env` 仅解析进独立的内存映射表用于配置渲染，**不会**写入 `os.Environ()`。
- 用户会话中的 `bash` 工具默认采用**环境变量白名单**运行（仅保留 `PATH`、独立 `HOME`/`TMPDIR`/`XDG_*` 与常规语言/代理/工具链变量），容器传入的 `ANTHROPIC_API_KEY`、`OPENAI_API_KEY` 等密钥、`.env` 内容及 `WEFT_*` 变量默认**绝不会**被子进程继承。若某些 Skill 脚本需要在 `bash` 中访问共享外部服务密钥，可通过 `WEFT_BASH_ENV_PASS` 显式配置逗号分隔的变量名或通配符模式（如 `WEFT_BASH_ENV_PASS=GITHUB_TOKEN,JIRA_*`，按「进程环境变量优先、回退 `./.env`」解析）。
- `weft check` 与 Setup 中的 `/check` 会自动检测模型与 MCP 配置中的疑似硬编码密钥（`sk-`、`AIza`、`xai-`、`gsk_`、`ghp_`、`gho_`、`github_pat_`、`glpat-`、`xoxb-`、`xoxp-`、`Bearer `、`Basic `）、`./channels/*.md` 中未使用 `${...}` 的字面量密钥字段（`app_secret`、`encrypt_key`、`verify_token`、`secret`、`auth_token`）及未设置的 `${VAR}` 引用。`weft check` 还会额外校验 `env.json`、`WEFT_LISTEN`、全禁用的渠道列表、`WEFT_APPROVAL` 与 `--isolation strict` 宿主机可用性；Setup 中的 `/check` 则校验全部配置目录与 `WEFT_BASH_ENV_PASS`。

### 每用户环境变量（`user_env`）安全与优先级模型

当多个用户共用同一 `weft` 实例（如飞书、企业微信、HTTP 渠道或 `weft --user`）时，Skill 与 MCP 服务器可通过 `user_env` 声明每用户独立凭据（YAML Schema 见 [配置参考手册](./configuration.zh.md#5-每用户独立环境变量user_env)，命令行与聊天指令见 [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md#管理每用户环境变量weft-env)）：

- **私有存储与并发安全**：按用户存放在 `./data/users/<user>/env.json`（`0600 root:root`），通过 `os.OpenRoot` 监禁原子读写，并同时受进程内互斥锁与跨进程 `flock`（`.env.lock`）保护。内置上限：单文件 1 MiB、单值 64 KiB、单用户最多 256 个键，禁止空值与 NUL 字节。在 Linux 多 UID 隔离下，`env.json` 为 root 属主且位于 `0710 root:<user-gid>` 目录中，用户 `bash` 进程与其他用户均无法直接读取或篡改。
- **严格跨执行面作用域隔离**：
  - **`bash` 工具（`filterBashUserEnv`）**：仅注入当前 Agent 被授权 Skill 声明的 `user_env` 变量以及用户额外设置的未声明变量；**仅在 MCP 服务器或未授权 Skill 中声明的密钥会被自动剔除**，防止 `bash` 窃取 MCP 专用凭据。用户变量永远无法覆盖沙箱保留变量或宿主机默认透传的安全基础变量（如 `LANG`、`HTTP_PROXY`、`SSL_CERT_FILE` 等）。
  - **MCP 服务器（`BuildMCPEnv` 与 `ResolveForUser`）**：模板展开（`command`、`workdir`、`url`、`args`、`env`、`headers`）**仅对当前服务器自身声明的 `user_env:` 键**读取 `env.json`。对于 `stdio` 子进程，`BuildMCPEnv` 仅提供安全基础沙箱环境 + 该服务器解析后的 `env:` 与其声明的 `user_env:`，绝不继承 `WEFT_BASH_ENV_PASS` 或 `env.json` 中的无关密钥。
- **解析优先级**：

| 执行面 | 优先级（从高到低） |
| --- | --- |
| `bash` 子进程 | 沙箱保留变量与安全基础变量 → 每用户 `env.json`（授权 Skill 变量 + 额外变量）→ `WEFT_BASH_ENV_PASS`（进程 env → `./.env`） |
| MCP 服务器（`stdio` / `sse` / `streamable-http`） | 每用户 `env.json`（仅当前服务器声明的 `user_env:`）→ 进程 env → `./.env`（`stdio` 另含安全基础变量） |

- **键名校验与禁用清单**：变量名必须符合 POSIX `[A-Za-z_][A-Za-z0-9_]*`（≤ 128 字符）。始终拒绝沙箱保留变量（`PATH`、`HOME`、`PWD`、`SHELL`、`USER`、`LOGNAME`、`TMPDIR`、`TEMP`、`TMP`、`XDG_CACHE_HOME`、`XDG_CONFIG_HOME`、`XDG_DATA_HOME`、`XDG_RUNTIME_DIR`、`XDG_STATE_HOME`）、`WEFT_*` 控制变量、动态加载器变量（`LD_*`、`DYLD_*`、`GLIBC_TUNABLES`）以及 Shell/解释器注入变量（`ENV`、`BASH_ENV`、`IFS`、`CDPATH`、`GCONV_PATH`、`SHELLOPTS`、`BASHOPTS`、`PS4`、`PROMPT_COMMAND`、`ZDOTDIR`、`BASH_FUNC_*`、`PYTHONSTARTUP`、`NODE_OPTIONS`、`PERL5OPT`、`RUBYOPT`、`JAVA_TOOL_OPTIONS`、`_JAVA_OPTIONS`、`JDK_JAVA_OPTIONS`、`HOSTALIASES`、`LOCPATH`、`NLSPATH`）。
- **脱敏与防泄漏机制**：
  - 统一按 Unicode 字符数（rune）脱敏：≤ 8 字符显示 `****`；9–15 字符显示 `前2…后2`；≥ 16 字符显示 `前4…后4`。声明 `secret: false` 仅在 `/env` 与 `weft env list` 中明文展示（磁盘权限仍为 `0600`，`/set` 确认回显仍脱敏）。
  - `/set` 在进入 LLM 之前直接拦截：绝不写入 `session.jsonl`，绝不写入 TUI `.history`（无论空格还是 Tab 分隔），TUI 系统卡片标题也会脱敏为 `/set`。键名非法报错时绝不回显原始输入，避免误把密钥填在键位时被回显泄漏。
  - **群聊提示**：IM 群聊映射到共享群身份（`<channel>_chat_<chat_id>`），在群内执行 `/set` 会写入该群共享工作区，因此系统会明确警告用户撤回消息并改在私聊中配置个人凭据。

---

## 3. 多用户隔离与会话资产存储

每个用户身份（默认 `cli`，可通过 `--user <id>` 或 `WEFT_USER` 切换）在 `./data/users/<user>/` 下拥有独立目录树：

- `workspace/` — 首次运行时自动创建的用户工作目录（`0700`；渠道入站附件暂存在 `workspace/inbox/`）。
- `home/` — 用户独立的 `HOME` 目录（`0700`，仅在开启 Linux 多 UID 隔离时创建），承接 `.cache`、`.config`、`.gitconfig` 等缓存而不污染 `workspace/`。
- `tmp/` — 用户独立的 `TMPDIR`（`0700`，仅在开启 Linux 多 UID 隔离时创建）。
- 在无法激活或关闭多 UID 隔离的环境（如 macOS、非 root Linux 或 `--isolation off`）下，保持宿主机原本的 `HOME`、`TMPDIR` 与 `XDG_*` 不被重写，同时继续保留环境变量密钥清洗与 `os.OpenRoot` 工作区监禁。
- `env.json` — 每用户私有环境变量（`0600`，root 属主，经 `.env.lock` 并发同步）。
- `user.yaml` — 可选的用户元数据（`0600`，root 属主）。
- `.history` — TUI 输入历史（`0600`，root 属主；绝不记录 `/set`）。
- `sessions/<session-id>/` — 自包含的独立会话目录（`0700`，root 属主）：
  - `session.jsonl` — 追加式事件日志（`0600`，`meta`、`message`、`agent_switch`、`usage`）。
  - `assets/` — 二进制图片附件，按 `sha256[:16]` + 扩展名在会话内自动去重存储（单资产上限 20 MiB）。

### 单容器内核级多用户隔离机制

`weft` 无需挂载 `docker.sock`、无需 `--privileged`、也无需多容器/多 Pod 编排，在**单个普通容器内**即可提供内核级多用户隔离：

1. **Go `os.OpenRoot` 文件系统监禁（始终开启）**：
   - 所有内置文件工具（`read_file`、`write_file`、`edit_file`、`glob`、`grep`）、渠道文件发送工具（`channel__send_file`、`channel__send_image`）及 `bash` 的 `workdir` 均通过 Go 标准库 `os.OpenRoot`（Linux 底层 `openat2(RESOLVE_BENEATH)`）访问。
   - 写操作严格限定在当前用户的 `workspace/` 内；读操作仅限 `workspace/` 与当前 Agent 被授权的 `./skills/<name>/`（只读；渠道发送工具更严格地限定只能读取 `workspace/`）。任何 `..` 路径穿越或软链逃逸（如指向他人 workspace 或 `.env`）都会在内核层被拒绝。
2. **Linux 多 UID 系统级隔离（`--isolation auto | strict | off`，环境变量 `WEFT_ISOLATION`）**：
   - `auto`（默认）在 Linux 且以 UID 0 运行时（Docker 容器默认形态）自动开启；生产环境可设 `WEFT_ISOLATION=strict`，若无法开启多 UID 隔离则直接快速失败。
   - 为每个用户分配持久化、无冲突的独立 Linux UID/GID（`20000..60000`，通过 `flock` 并发安全地持久化在 `data/users/.uidmap.json`）。
   - 启动时自动收紧目录与文件权限（`HardenRoot` 还会扫描已存在的 `data/users/*` 目录，确保迁移或宿主机挂载的旧目录在首次运行前也不会对其他用户开放）：
     - 根目录敏感配置：`.env`（`0600`）、`models/` / `agents/` / `mcp_servers/` / `channels/` / `data/channels/`（`0700 root:root`）。
     - 仅穿过父目录：weft 根目录、`data/`、`data/users/`、`skills/`（`0711 root:root`，仅可穿过、禁止 `ls` 列举）；`data/users/.uidmap.json` / `.uidmap.lock` / `.prepare-*.lock`（`0600 root:root`）。
     - 每用户目录：`data/users/<user>/`（`0710 root:<user-gid>`，即使用户在自己 workspace 内执行 `chmod 777`，其他用户仍会被挡在用户根目录外）、`env.json` / `.env.lock` / `user.yaml` / `.user.lock` / `.history`（`0600 root:root`）、`sessions/`（`0700 root:root`）、`workspace/` / `home/` / `tmp/`（`0700 <uid>:<gid>`）。
   - `bash` 与 `stdio` MCP 子进程均通过 `syscall.Credential` 降权至该用户的非 root UID/GID 并清空附加组（内核自动清零全部 Linux capabilities），`bash` 另启用 `umask 0077`；`bash` 接收安全基础环境 + `WEFT_BASH_ENV_PASS` + 作用域过滤后的用户 Skill 变量，`stdio` MCP 仅接收安全基础环境 + 其自身配置的 `env:` 与声明的 `user_env:`（绝不继承 `WEFT_BASH_ENV_PASS` 或无关用户密钥）。`write_file`/`edit_file` 写入文件时直接在打开的 FD 上 `f.Chown` 为 `<uid>:<gid>`，与 `bash` 权限无缝衔接。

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
4. `<available_skills>` — 当前 Agent 允许访问的 Skill 摘要清单（名称、描述、路径及声明的 `user_env` 变量名；当 `model.tools` 与 `load_skill` 开启时注入），运行时通过 `load_skill` 按需加载全文与 `[SET]`/`[NOT SET]` 状态。
5. `<available_agents>` — 当前 Agent 的 `subagents:` 允许委派的子智能体摘要清单（当 `model.tools` 与 `delegate_agent` 开启时注入），通过 `delegate_agent` 调用。
6. `<mcp_servers>` — 当 `model.tools` 开启时：对已连接的 MCP 服务器注入经过安全清洗的 `./mcp_servers/<name>.md` 使用指引与服务端握手返回的 `instructions`（上限 8 KiB）；对缺少必填 `user_env` 的服务器（`UnavailableMCP`）注入配置指引（引导用户在私聊执行 `/set` 或 CLI 执行 `weft env set`）；对连接失败的服务器（`FailedMCP`）注入经鉴权脱敏的失败说明，让 Agent 明确告知用户而不中断整轮对话。
7. `<approval_workflow>` — 当 Agent 配置了 `approval_users` 且允许使用 `request_approval` 时，注入精简审批指引，约束 Agent 在敏感操作前主动发起人工审批并严格遵守审批结果。
8. `<channel_context>` — 在渠道常驻模式（`weft serve`）下，注入当前渠道的稳定能力声明、格式规范、动态暴露的 `channel__*` 工具清单以及 `./channels/<name>.md` 正文指引（单条消息动态元数据随 User Message 附带，不破坏前缀 KV Cache）。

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

## 6. 工具体系与审批策略

### 内置工作区工具

| 工具 | 有副作用 | 说明 |
| --- | --- | --- |
| `read_file` | 否 | 读取文本文件（1-based `offset`/`limit` 行切片，UTF-8 安全截断）、列出目录，或在模型支持 `vision: true` 时读取图片（PNG/JPEG/WebP/GIF）。 |
| `glob` | 否 | 递归文件匹配，支持 `*` 与 `**` 通配符（默认跳过 `.git` 与 `node_modules`）。 |
| `grep` | 否 | 基于 Go 正则搜索文本文件（自动跳过二进制文件，支持 `glob` 过滤与 `ignore_case`）。 |
| `write_file` | **是** | 通过临时文件 + 原子重命名创建或覆写文本文件，自动创建父目录。 |
| `edit_file` | **是** | 精确文本替换（默认要求唯一匹配，可选 `replace_all: true`），原子写入并保留原文件权限。 |
| `bash` | **是** | 在独立进程组（`Setpgid: true`）中运行 `/bin/sh -c`，超时或中断时终止整个进程组；采用定常内存、对齐 UTF-8 边界的首尾缓冲（上限 32 KiB）捕获输出。 |
| `load_skill` | 否 | 按需加载允许访问的 Skill 完整 `SKILL.md` 正文、伴随文件清单以及声明的 `user_env` `[SET]`/`[NOT SET]` 状态。 |
| `delegate_agent` | 否 | 在隔离上下文中将子任务委派给允许的子智能体（内置最大递归深度 `3` 保护）。 |
| `request_approval` | 否 | *（仅当 Agent 配置了 `approval_users` 时暴露）* 向配置列表中的每位审批人单独发送可交互审批卡片，等待授权审批人一次性批准或拒绝后再决定是否执行敏感操作。 |

### 动态渠道工具（`weft serve`）

在渠道常驻模式下，`weft` 按当前渠道驱动真实支持的能力动态注册 `channel__*` 工具（受绑定 Agent 的 `tools` / `disallowed_tools` 过滤控制）。全部渠道工具均为只读无副作用工具；文件/图片发送工具严格通过 `sandbox.FS` 仅允许读取当前用户的 `workspace/`（禁止读取 `./skills/` 或越界路径，单文件上限 20 MiB）：

| 工具 | 暴露渠道 | 说明 |
| --- | --- | --- |
| `channel__send_file` | 飞书、企业微信、钉钉、HTTP | 从用户工作区发送文件到当前会话（HTTP 渠道触发带 `path` 字段的 `file_delivered` 事件）。 |
| `channel__send_image` | 飞书、企业微信、钉钉、HTTP | 从用户工作区发送图片（`PNG`/`JPEG`/`WebP`/`GIF`）到当前会话。 |
| `channel__read_history` | 飞书 | 读取当前话题或会话近期消息（默认 20 条，上限 50 条）。 |
| `channel__react` | 飞书 | 为指定消息添加表情回复（如 `THUMBSUP`、`OK`、`DONE`）。 |
| `channel__feishu_send_card` | 飞书 | 发送带彩色标题栏与 Markdown 正文的飞书 Card JSON 2.0 结构化卡片。 |
| `channel__feishu_list_members` | 飞书（仅群聊） | 列出当前飞书群成员（`open_id` 与昵称，默认 50，上限 100）。 |
| `channel__wecom_send_card` | 企业微信 | 发送企业微信 `text_notice` 模板卡片（支持核心指标、键值行与跳转链接）。 |
| `channel__dingtalk_send_card` | 钉钉 | 发送钉钉结构化 Markdown 卡片或单按钮 `sampleActionCard`。 |

### 审批策略

有副作用工具（`write_file`、`edit_file`、`bash`，以及按服务器 `approval` 策略判定为有副作用的 MCP 工具）受审批策略控制：

- **CLI / TUI（`--approval` / `WEFT_APPROVAL`）**：
  - `ask`（交互式 TTY 默认）— 交互确认（`y` 放行一次 / `a` 本会话始终放行该工具 / `n` 拒绝）。
  - `auto`（或 `-y` / `--yes`）— 自动放行全部有副作用工具。
  - `readonly`（非 TTY stdin 默认：管道 `weft chat`、非 TTY `weft run`、非 TTY `weft setup`）— 拒绝所有有副作用工具，仅允许只读操作。
- **多渠道常驻服务（`weft serve`，按渠道配置 `approval` / `dm_approval` / `group_approval`）**：
  - `ask`（默认）通过异步 `ApprovalBroker` 协调：飞书发送 Card JSON 2.0 交互按钮卡片，企业微信发送 `button_interaction` `template_card`，钉钉在配置 `approval_card_template_id` 时发送 Stream 交互卡片（未配置时发送零模板 Markdown 提示并通过聊天回复 `y`/`a`/`n` 或 `/approve`/`/deny` 确认），HTTP SSE 发送 `approval_required` 事件并通过 `POST <prefix>/runs/{run_id}/approvals/{approval_id}` 回调确认。
  - 支持三种决策：**仅允许本次**（`once`）、**本会话始终允许**（`session`，持久化在 `./data/channels/<name>/approvals.json`，`/new` 时清除）或**拒绝**（`deny`）。
  - 超过 `approval_timeout`（默认 `5m`）未响应或用户触发 `/stop` / `DELETE /runs/{run_id}` 取消时，自动更新飞书/钉钉审批卡片、向企业微信/钉钉发送超时或取消提示，或向 HTTP SSE 推送 `approval_timeout` / `approval_canceled` 事件。
  - 私聊审批始终校验 `operator == requester`；群聊默认仅发起人可审批，配置 `approval_users` 后按白名单鉴权。
- **Agent 主动敏感操作审批（`approval_users` + `request_approval`）**：
  - 独立于渠道级 `approval` 模式（`ask` / `auto` / `readonly`），任何在 `./agents/<name>.md` 中配置了 `approval_users` 的 Agent（含被委派的子智能体）都会自动获得 `request_approval(title, reason, details?)` 工具。
  - 调用后会向每位审批人单独推送一次性可交互审批卡片（飞书私聊 Card 2.0、企微私聊 `template_card`、钉钉私聊卡片/Markdown 审批提示，或 HTTP SSE `kind: "agent"` 的 `approval_required` 事件），严格校验点击人属于 `agent.approval_users`（不支持通配符、不产生会话粘性），任一审批人处理、超时或取消后同步更新其余卡片并将 `APPROVED` / `DENIED` 结果返回给 Agent。

---

延伸阅读：[配置参考手册](./configuration.zh.md) · [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md)
