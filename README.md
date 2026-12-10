# weft

`weft` 是一个基于**文件系统即配置（Filesystem-as-Configuration）**理念构建的轻量化 Go AI 智能体。

所有模型接入参数、思考强度、图片能力、多智能体角色、Skill 扩展以及按用户隔离的会话与附件资产，都以纯文本 / Markdown / JSONL 文件组织在本地目录中，天然可读、可审查、可纳入 Git 管理。

## 核心特性

- **目录驱动配置**
  - `./models/<name>.md`：文件名（支持子目录如 `openai/gpt-5.md`）即模型名；YAML Front Matter 定义调用细节（`provider`、`url`、`model`、`api_key`、`vision`、`thinking`、`extra_body` 等），Markdown 正文自动作为该模型专属的附加 System Prompt。
  - `./agents/<name>.md`：多智能体/角色定义，可绑定默认模型、思考强度、工具白/黑名单、可见 Skill 及可委派子智能体（`subagents`）。
  - `./skills/<name>/SKILL.md`：遵循开放 Agent Skills 规范，启动时仅将摘要注入 System Prompt，运行时通过 `load_skill` 按需渐进式加载。
  - `SYSTEM.md` & `AGENTS.md`：分层系统指令与仓库指令。
  - 凭据隔离：支持 `${VAR}` 与 `${VAR:-default}` 插值及 `.env` 文件读取；`.env` 仅留在内存配置解析层，不污染 `bash` 子进程环境。
- **轻量化自研多协议 LLM 层**（零官方大 SDK 依赖，纯标准库 HTTP + 无行长限制 SSE 解析）
  - `openai`（OpenAI Chat Completions `/chat/completions`，兼容 DeepSeek / OpenRouter / Ollama / vLLM 等）
  - `openai-responses`（OpenAI Responses API `/responses`）
  - `anthropic`（Anthropic Messages API `/v1/messages`，支持 `thinking` / `signature` 跨轮保留）
  - `gemini`（Google Gemini `:streamGenerateContent?alt=sse`，支持 `thinkingConfig` 与 `thoughtSignature` 跨轮保留）
- **多用户隔离与会话资产管理**
  - 默认 CLI 交互用户为 `cli`（使用当前终端目录 `cwd` 作为默认工作目录），支持 `--user <id>` / `WEFT_USER` 切换（非 `cli` 用户自动隔离至 `./users/<user>/workspace/`），为未来接入飞书/Telegram/Slack 等聊天渠道铺平道路。
  - 每个会话独立目录 `./users/<user>/sessions/<session-id>/{session.jsonl, assets/}`：图片附件按 SHA-256 会话内去重存盘、按需懒加载、JSONL 不存 Base64、删除会话即原子清理。
- **内置工具与多模态保护**
  - `read_file`（文本切片 + 图片识别，自动校验模型 `vision` 能力）、`write_file`、`edit_file`、`glob`（支持 `**`）、`grep`、`bash`（独立进程组超时清理）、`load_skill`、`delegate_agent`。
  - 交互模式默认对有副作用工具（`write_file`、`edit_file`、`bash`）弹出确认，支持 `--yes` 或 `--approval ask|auto|readonly`。

## 快速开始

### 1. 构建

```bash
go build -o ./bin/weft ./cmd/weft
```

### 2. 初始化工作区

```bash
./bin/weft init ./my-agent
cd ./my-agent
cp .env.example .env
# 在 .env 中填入你的 OPENAI_API_KEY / ANTHROPIC_API_KEY / GEMINI_API_KEY
```

### 3. 校验配置并启动

```bash
weft check
weft models
weft                       # 启动交互式终端 REPL
weft run "总结当前目录结构"  # 单次执行（适合脚本与管道）
```

## 目录规范

```text
<config-dir>/                     # 配置层：支持 ~/.weft < ./.weft < . 三层覆盖
├── .env                          # 本地密钥（不提交 Git）
├── weft.yaml                     # 可选默认项（default_model, default_agent, approval）
├── SYSTEM.md                     # 系统提示词
├── AGENTS.md                     # 项目/仓库级说明
├── models/
│   ├── claude-sonnet.md          # -> 模型名: claude-sonnet
│   ├── gpt-5.md                  # -> 模型名: gpt-5
│   ├── gpt-5-responses.md        # -> 模型名: gpt-5-responses
│   └── gemini-pro.md             # -> 模型名: gemini-pro
├── agents/
│   ├── default.md
│   └── reviewer.md
├── skills/
│   └── code-review/
│       └── SKILL.md
└── users/                        # 运行时用户态目录（建议加入 .gitignore）
    └── cli/
        ├── workspace/
        └── sessions/
            └── <session-id>/
                ├── session.jsonl
                └── assets/
```

### 模型文件示例 (`./models/claude-sonnet.md`)

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com
model: claude-sonnet-4-6
api_key: ${ANTHROPIC_API_KEY}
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

## 常用命令

```bash
# 交互式对话（支持中文输入编辑、Tab 补全与热重载 /reload）
weft --model gpt-5 --agent coder

# 单次执行 + 多模态图片输入 + NDJSON 输出
weft run --model claude-sonnet -i ./screenshot.png --output json "分析这个界面布局问题"

# 管道集成
git diff | weft run "用中文总结这段改动并指出潜在风险"

# 多用户隔离会话与工作目录
weft run --user feishu_ou_123 "在我的工作区里创建 notes.md"
weft sessions --all-users
```

### 交互模式斜杠命令

- `/model [name]` — 查看或切换模型
- `/agent [name]` — 查看或切换 Agent
- `/thinking [effort]` — 动态调整思考强度
- `/skills` / `/skill <name> [prompt]` — 列出或主动加载 Skill
- `/image <path> [prompt]` — 附加本地图片
- `/reload` — 从文件系统热重载所有配置与 `.env`
- `/user` — 查看当前用户、工作目录与会话资产统计
- `/sessions` / `/resume <id|last>` / `/new` — 会话管理
- `/usage` / `/prompt` / `/exit`
