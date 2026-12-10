# weft

`weft` 是一个基于**文件系统即配置（Filesystem-as-Configuration）**理念、面向容器化部署设计的轻量化 Go AI 智能体。

所有系统指令、模型接入参数、思考强度、图片能力、多智能体角色与 Skill 扩展均以 Markdown 文件存放在根目录中；运行时持久化数据（用户工作目录、会话日志、图片附件及扩展状态）统一收敛在 `./data/` 下，便于直接以镜像打包配置并挂载单一数据卷运行。

## 核心特性

- **单一根目录契约（容器友好）**
  - 在 `weft` 根目录启动，全部配置直接从当前目录加载。
  - `./AGENTS.md`：全局系统与智能体指令。
  - `./models/<name>.md`：文件名（支持子目录如 `openai/gpt-5.md`）即模型名；YAML Front Matter 配置 `provider`、`url`、`model`、`api_key`、`default: true`（供未显式指定模型的 Agent 自动分配）、`vision`、`thinking`、`extra_body` 等，Markdown 正文作为该模型专属附加指令。
  - `./agents/<name>.md`：多智能体/角色定义；通过 Front Matter 的 `default: true` 标记默认 Agent，强绑定其 `model`（省略时自动分配默认模型），并可配置思考强度、工具白/黑名单、可见 Skill 及可委派子智能体（`subagents`）。
  - `./skills/<name>/SKILL.md`：遵循开放 Agent Skills 规范，启动时仅将摘要注入 System Prompt，运行时通过 `load_skill` 按需加载。
  - 凭据隔离：支持 `${VAR}` 与 `${VAR:-default}` 插值（优先读取进程环境变量，回退本地 `.env`）；`.env` 仅用于内存配置渲染，不注入 `bash` 子进程环境。
- **轻量化自研多协议 LLM 层**（标准库 HTTP + 无行长限制 SSE 解析）
  - `openai`（OpenAI Chat Completions `/chat/completions`，兼容 DeepSeek / OpenRouter / Ollama / vLLM 等）
  - `openai-responses`（OpenAI Responses API `/responses`）
  - `anthropic`（Anthropic Messages API `/v1/messages`，跨轮保留 `thinking.signature` / `redacted_thinking`）
  - `gemini`（Google Gemini `:streamGenerateContent?alt=sse`，跨轮保留 `thinkingConfig` 与 `thoughtSignature`）
- **统一的多用户目录与会话资产隔离**
  - 默认 CLI 交互用户为 `cli`（支持 `--user <id>` / `WEFT_USER` 切换），启动后自动将进程 `cwd` 切至 `./data/users/<user>/workspace/`（热重载 `/reload` 仍从启动根目录重新读取配置）。
  - 每个会话独立目录 `./data/users/<user>/sessions/<session-id>/{session.jsonl, assets/}`：图片按 SHA-256 会话内去重存盘、按需懒加载、JSONL 不存 Base64、删除会话即原子清理。
- **全屏终端 TUI（Bubble Tea + Glamour Markdown）**
  - `weft` / `weft chat` 与 `weft setup` 共享现代全屏 TUI：自适应深/浅色终端主题、顶部状态栏（模式/Agent/绑定模型/能力徽章/实时 Token 用量）、可滚动对话视口（支持鼠标滚轮与 `PgUp`/`PgDn` 智能贴底）。
  - 完整终端 Markdown 渲染（标题、表格、列表、引用与 Chroma 语法高亮代码块，流式输出实时渲染无闪烁）。
  - 可折叠思考块（`Ctrl+T` 展开/收起）、带动画 Spinner 的工具与子智能体进度卡片、内联工具审批卡片（`y` 放行 / `a` 本会话始终放行 / `n` 拒绝）。
  - 多行输入框（`Enter` 发送、`Ctrl+J` / `Alt+Enter` 换行）、输入 `/` 自动弹出命令补全浮层（`Tab` 补全）与上下键历史浏览；非 TTY 管道模式自动降级为轻量文本输出。
- **引导式 `weft setup` 配置模式**
  - 在目标根目录直接执行 `weft setup`（无命令行参数），自动初始化 `models/`、`agents/`、`skills/` 目录（全空时填充 `AGENTS.md`、示例 Agent 与示例 Skill，`models/` 保持为空）。
  - 启动后展示统一的模型选择界面：`default: true` 模型始终排在最前面，且底部始终提供基于 `models.dev` 实时目录的「新增模型配置向导」入口，随时可按步骤新增模型并配置 `.env` 密钥。
  - 进入 Setup REPL 前自动扫描并打印配置检查问题（如 Agent 未指定模型且无默认模型、引用的 Skill/Tool 不存在、硬编码密钥等），支持使用 `/fix` 将发现的问题直接注入对话上下文辅助快速修复。
  - Setup REPL 直接在 `weft` 根目录工作，仅加载内置 `weft-setup-guide` 规范 Skill 与 `search_models_dev` 检索工具，便于交互式编排与校验整个 `weft` 目录。
- **内置工具与多模态保护**
  - `read_file`（文本切片 + 图片识别，自动校验模型 `vision` 能力）、`write_file`、`edit_file`、`glob`（支持 `**`）、`grep`、`bash`（独立进程组超时清理）、`load_skill`、`delegate_agent`。
  - 交互模式默认对有副作用工具（`write_file`、`edit_file`、`bash`）弹出确认，支持 `--yes` / `--approval` / `WEFT_APPROVAL`（`ask | auto | readonly`）。

## 目录结构

```text
<weft-root>/                      # 启动目录（容器内如 WORKDIR /weft）
├── .env                          # 可选本地密钥（容器部署直接使用环境变量）
├── AGENTS.md                     # 全局指令
├── models/                       # 模型定义（用 default: true 指定默认模型）
│   ├── claude-sonnet.md
│   ├── gpt-5.md
│   ├── gpt-5-responses.md
│   └── gemini-pro.md
├── agents/                       # 智能体定义（用 default: true 指定默认 Agent）
│   ├── default.md
│   └── reviewer.md
├── skills/                       # 标准 Agent Skills 目录
│   └── code-review/
│       └── SKILL.md
└── data/                         # 运行时持久化数据目录（容器部署挂载单一 Volume 到此）
    └── users/
        ├── cli/
        │   ├── workspace/        # CLI 启动后自动 chdir 到此目录
        │   └── sessions/
        │       └── <session-id>/
        │           ├── session.jsonl
        │           └── assets/
        └── <user>/               # 其他用户（如按渠道标识符区分，完全一致的布局）
            ├── workspace/
            └── sessions/...
```

## 快速开始

### 1. 构建

```bash
go build -o ./bin/weft ./cmd/weft
```

### 2. 初始化并交互式配置根目录

```bash
mkdir my-agent && cd my-agent
weft setup                 # 引导配置首个默认模型并进入 Setup TUI 编排目录
```

配置完成后即可校验并进入日常对话：

```bash
weft check                 # 校验 models/ agents/ skills/ 与环境变量
weft models                # 查看所有模型（* 标记默认模型）
weft agents                # 查看所有 Agent（* 标记默认 Agent）
weft                       # 启动交互式终端（自动切入 ./data/users/cli/workspace/）
```

### 3. 容器化打包思路

配置目录本身即可作为镜像构建上下文，运行时仅需挂载 `./data/` 数据卷并注入 API Key 环境变量：

```dockerfile
FROM your-registry/weft:latest
WORKDIR /weft
ADD . .
VOLUME ["/weft/data"]
```

## Front Matter 配置示例

### 模型定义 (`./models/claude-sonnet.md`)

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com
model: claude-sonnet-4-6
api_key: ${ANTHROPIC_API_KEY}
default: true                    # 标记为默认模型
vision: true
tools: true
streaming: true
context_window: 200000
max_tokens: 16384
thinking:                        # 支持简写 thinking: high 或完整对象
  enabled: true
  effort: medium                 # none | minimal | low | medium | high | xhigh | max
  budget_tokens: 0
  include_thoughts: true
extra_body: {}
---
（可选）此处的 Markdown 正文将作为该模型专属的附加系统提示词。
```

### Agent 定义 (`./agents/default.md`)

```markdown
---
default: true                    # 标记为默认 Agent
description: General-purpose engineering assistant.
model: claude-sonnet             # 强绑定的模型名（省略时自动分配标记 default: true 的默认模型）
thinking: medium                 # 可选：覆盖模型思考强度
tools:
  - "*"
skills:
  - "*"
subagents:
  - reviewer
max_turns: 50
---
你是一位务实的工程助手……
```

## 常用命令（在 weft 根目录执行）

```bash
# 交互式对话（支持中文编辑、Tab 补全与 /reload 热重载）
weft --agent reviewer

# 单次执行 + 多模态图片输入 + NDJSON 输出
weft run --agent default -i ./screenshot.png --output json "分析这个界面布局问题"

# 模拟第三方渠道用户隔离运行
weft run --user feishu_ou_123 -y "在我的 workspace 里创建 notes.md"
weft sessions --all-users
```

### 交互快捷键与斜杠命令

**快捷键**：`Enter` 发送 · `Ctrl+J` / `Alt+Enter` 换行 · `↑`/`↓` 浏览历史 · `Tab` 补全命令或参数 · `Ctrl+T` 展开/收起思考块 · `PgUp`/`PgDn` 或鼠标滚轮滚动 · `Esc`/`Ctrl+C` 中断当前回合 · `Ctrl+D` 退出

**对话模式斜杠命令**：

- `/agent [name]` — 查看当前 Agent 及绑定模型，或切换 Agent
- `/thinking [effort]` — 动态调整思考强度
- `/skills` / `/skill <name> [prompt]` — 列出或主动加载 Skill
- `/image <path> [prompt]` — 附加本地图片
- `/reload` — 从启动根目录热重载 `AGENTS.md`、`models/`、`agents/`、`skills/` 与 `.env`
- `/user` — 查看当前根目录、用户、工作区与会话资产统计
- `/sessions` / `/resume <id|last>` / `/new` — 会话管理
- `/usage` / `/prompt` / `/exit`
