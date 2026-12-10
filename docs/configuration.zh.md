# 配置参考手册

[English](./configuration.md) | 简体中文 · [返回 README](../README.zh.md)

`weft` 的全部配置均以带 YAML Front Matter 的 Markdown 文件存放在根目录，并配合可选的 `./.env` 文件管理本地开发密钥。

---

## 1. 模型定义（`./models/<name>.md`）

`./models/` 下去掉 `.md` 后缀的相对路径即模型名称；支持使用子目录分组（例如 `./models/openai/gpt-5.md` 对应的模型名为 `openai/gpt-5`）。

### 配置示例

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com   # 可选；省略时使用对应协议的标准默认地址
model: claude-sonnet-4-6         # 上游模型 ID（省略时默认取文件名）
api_key: ${ANTHROPIC_API_KEY}    # 支持 ${VAR} 与 ${VAR:-default}；免鉴权本地模型可省略
headers: {}                      # 可选额外 HTTP 请求头（支持 ${VAR} 插值）
timeout: 5m                      # Go duration 格式超时（默认 5m）
default: true                    # 标记为默认模型（供未指定 model: 的 Agent 自动绑定）
vision: true                     # 是否支持图片输入（默认 false）
tools: true                      # 是否支持工具调用（默认 true）
streaming: true                  # 是否启用 SSE 流式输出（默认 true）
context_window: 200000           # 上下文窗口元信息
max_tokens: 16384                # 单次最大输出 Token 数
thinking:                        # 支持简写（如 thinking: high）或完整对象
  enabled: true
  effort: medium                 # none | minimal | low | medium | high | xhigh | max
  budget_tokens: 0               # 可选显式思考预算（Anthropic / Gemini 2.5）
  include_thoughts: true         # 是否向界面流式输出思考内容（默认 true）
temperature: 0.7                 # 可选（Anthropic 开启思考时会自动忽略）
top_p: 0.95                      # 可选
stop: []                         # 可选停止序列
extra_body: {}                   # 合并到上游 JSON 请求顶层的自定义扩展字段
---
（可选）此处的 Markdown 正文将作为该模型激活时的专属附加系统提示词。
```

### 字段说明

- **兼容别名**：`protocol` 等价于 `provider`；`base_url` 等价于 `url`；`images` 等价于 `vision`；未设置 `thinking` 时可使用 `reasoning_effort` 简写。能力开关也支持写在 `capabilities: { vision, images, tools, streaming, thinking }` 下，顶层字段优先级更高。
- **默认协议地址**（省略 `url` 时自动生效）：
  - `openai`、`openai-responses`：`https://api.openai.com/v1`
  - `anthropic`：`https://api.anthropic.com`
  - `gemini`：`https://generativelanguage.googleapis.com/v1beta`
- **`thinking` 简写规则**：
  - `thinking: false` / `none` / `off` → 关闭思考
  - `thinking: true` / `on` → 开启思考
  - `thinking: minimal | low | medium | high | xhigh | max` → 开启并设置对应思考强度
- **`default: true`**：建议最多将一个模型标记为 `default: true`，未显式指定 `model:` 的 Agent 会自动绑定它。

---

## 2. 智能体定义（`./agents/<name>.md`）

`./agents/` 下去掉 `.md` 后缀的相对路径即 Agent 名称；Markdown 正文作为该 Agent 的主系统提示词。

### 配置示例

```markdown
---
default: true                    # 标记为未传入 --agent 时的默认 Agent
description: General-purpose engineering assistant.
model: claude-sonnet             # 强绑定的模型名（省略时自动绑定标记 default: true 的默认模型）
thinking: medium                 # 可选：覆盖绑定模型的思考配置
temperature: 0.3                 # 可选：覆盖绑定模型的温度参数
max_turns: 50                    # 单次用户回合最大工具迭代轮次（默认 50）
tools:                           # 可选工具白名单；省略或 ["*"] 表示允许全部内置工具
  - "*"
disallowed_tools: []             # 可选工具黑名单（在 tools 之后生效）
skills:                          # 可选 Skill 白名单；省略或 ["*"] 表示可见全部 Skill
  - "*"
subagents:                       # 允许通过 delegate_agent 委派的子智能体列表（默认为空）
  - reviewer
---
你是一位务实的工程助手。

- 做出判断前先阅读文件并核实事实。
- 保持修改精简、清晰并经过验证。
```

### 解析与权限规则

- **默认 Agent 解析顺序**：命令行显式 `--agent <name>` → 标记 `default: true` 的 Agent → `./agents/default.md` → 内置兜底默认 Agent。
- **内置工具名**（可用于 `tools` / `disallowed_tools`）：`read_file`、`write_file`、`edit_file`、`glob`、`grep`、`bash`、`load_skill`、`delegate_agent` 或 `*`。
- **`disallowed_tools`** 优先级始终高于 `tools`。
- **`subagents`** 默认为空（禁止委派）；设为 `["*"]` 时允许委派给除自身以外的所有 Agent。

---

## 3. 技能定义（`./skills/<name>/SKILL.md`）

`weft` 遵循开放 Agent Skills 目录规范与渐进式披露机制：

```text
skills/
└── code-review/
    ├── SKILL.md                 # 必需：YAML Front Matter + 操作指引正文
    ├── scripts/                 # 可选辅助脚本
    ├── references/              # 可选参考文档
    └── assets/                  # 可选模板或静态资源
```

### 配置示例（`./skills/code-review/SKILL.md`）

```markdown
---
name: code-review                # 可选；省略时默认取目录名
description: 面向 PR 与代码变更的审查清单，覆盖正确性、安全性与可维护性。
metadata:
  owner: platform
---
# 代码审查流程

1. 评审前先完整阅读受影响文件。
2. 重点检查错误处理、边界条件与并发安全。
3. 涉及安全敏感逻辑时，先阅读本 Skill 目录下的 `references/checklist.md`。
```

启动时仅将 `name`、`description` 与路径注入 `<available_skills>`；当任务匹配时，Agent 通过 `load_skill(name)` 按需加载完整 `SKILL.md` 正文与伴随文件清单。

---

## 4. 环境变量文件（`./.env`）

`./.env` 使用标准 `KEY=VALUE` 格式保存本地开发密钥（支持 `#` 注释、`export KEY=VALUE`、单/双引号以及双引号内的 `\n`/`\r`/`\t` 转义）。

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
```

- 请务必将 `.env` 加入 `.gitignore`，切勿在 `./models/*.md` 中硬编码明文密钥。
- 进程环境变量优先级始终高于 `./.env`。
- `./.env` 仅用于内存配置插值，绝不会泄漏到 `bash` 工具子进程。

---

## 5. 配置校验（`weft check`）

运行 `weft check`（或在 `weft setup` 中输入 `/check`）会自动检查：

- YAML Front Matter 语法与受支持的 `provider` 协议。
- 未设置的 `${VAR}` 环境变量引用及疑似硬编码 API Key。
- `timeout` 为正时长、`max_turns`/`budget_tokens` 非负，以及 Anthropic `max_tokens > budget_tokens`。
- Agent 未指定 `model:` 且缺少 `default: true` 默认模型、多个 `default: true` 声明，以及无效的 `model`、`tools`、`skills`、`subagents` 引用。
- Skill 缺失 `description` 字段。

---

延伸阅读：[架构与核心设计](./architecture.zh.md) · [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md)
