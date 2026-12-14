# 配置参考手册

[English](./configuration.md) | 简体中文 · [返回 README](../README.zh.md)

`weft` 的全部配置均以带 YAML Front Matter 的 Markdown 文件存放在根目录，并配合可选的 `./.env` 文件管理本地开发密钥。

## 目录

- [1. 模型定义（`./models/<name>.md`）](#1-模型定义modelsnamemd)
- [2. 智能体定义（`./agents/<name>.md`）](#2-智能体定义agentsnamemd)
- [3. 技能定义（`./skills/<name>/SKILL.md`）](#3-技能定义skillsnameskillmd)
- [4. MCP 服务器定义（`./mcp_servers/<name>.md`）](#4-mcp-服务器定义mcp_serversnamemd)
- [5. 每用户独立环境变量（`user_env`）](#5-每用户独立环境变量user_env)
- [6. 渠道定义（`./channels/<name>.md`）](#6-渠道定义channelsnamemd)
  - [通用渠道字段与默认拒绝（Fail-Closed）访问规则](#通用渠道字段与默认拒绝fail-closed访问规则)
  - [飞书 / Lark（`type: feishu`）](#飞书--larktype-feishu)
  - [企业微信智能机器人（`type: wecom`）](#企业微信智能机器人type-wecom)
  - [通用 HTTP / SSE（`type: http`）](#通用-http--ssetype-http)
- [7. 环境变量文件（`./.env`）](#7-环境变量文件env)
- [8. 配置校验（`weft check`）](#8-配置校验weft-check)

---

## 1. 模型定义（`./models/<name>.md`）

`./models/` 下去掉 `.md` 后缀的相对路径即模型名称；支持使用子目录分组（例如 `./models/openai/gpt-5.md` 对应的模型名为 `openai/gpt-5`）。

### 配置示例

```markdown
---
provider: anthropic              # openai | openai-responses | anthropic | gemini
url: https://api.anthropic.com   # 可选；省略时使用对应协议的标准默认地址
model: claude-sonnet-4-6         # 上游模型 ID（省略时默认取文件名）
api_key: ${ANTHROPIC_API_KEY}    # 支持 ${VAR}、${VAR:-default}、${VAR-default}；免鉴权本地模型可省略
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
temperature: 0.7                 # 可选（Anthropic 开启思考与官方 OpenAI 推理模型会自动忽略）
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
- **`default: true`**：建议最多将一个模型标记为 `default: true`。未显式指定 `model:` 的 Agent 会自动绑定标记 `default: true` 的模型（运行时若无任何模型标记为默认，则按字典序回退到首个模型，同时 `weft check` 会发出警告）。

---

## 2. 智能体定义（`./agents/<name>.md`）

`./agents/` 下去掉 `.md` 后缀的相对路径即 Agent 名称；Markdown 正文作为该 Agent 的主系统提示词。

### 配置示例

```markdown
---
default: true                    # 标记为未传入 --agent 时的默认 Agent
description: General-purpose engineering assistant.
model: claude-sonnet             # 强绑定的模型名（省略时自动绑定默认模型）
thinking: medium                 # 可选：覆盖绑定模型的思考配置
temperature: 0.3                 # 可选：覆盖绑定模型的温度参数
max_turns: 50                    # 单次用户回合最大工具迭代轮次（默认 50）
tools:                           # 可选工具白名单；省略或 ["*"] 表示允许全部工具（支持通配符）
  - "*"
disallowed_tools: []             # 可选工具黑名单（在 tools 之后生效，支持通配符）
skills:                          # 可选 Skill 白名单；省略或 ["*"] 表示可见全部 Skill
  - "*"
mcp_servers:                     # 可选 MCP 服务器白名单；省略或 ["*"] 表示连接全部已启用服务器；[] 表示禁用全部
  - "*"
subagents:                       # 允许通过 delegate_agent 委派的子智能体列表（默认为空）
  - reviewer
approval_users: []               # 可选：显式审批人用户 ID 列表（支持 ${VAR}）；配置后自动提供 request_approval 工具
---
你是一位务实的工程助手。

- 做出判断前先阅读文件并核实事实。
- 保持修改精简、清晰并经过验证。
```

### 解析与权限规则

- **默认 Agent 解析顺序**：显式指定 `--agent <name>`（或渠道的 `agent:`）→ 标记 `default: true` 的 Agent → `./agents/default.md` → 内置兜底默认 Agent。
- **工具名与通配符**（可用于 `tools` / `disallowed_tools`）：
  - 内置工具：`read_file`、`write_file`、`edit_file`、`glob`、`grep`、`bash`、`load_skill`、`delegate_agent`、`request_approval`、`*`。
  - MCP 工具：`mcp__<server>__<tool>`（如 `mcp__github__*`）。
  - 渠道工具：`channel__*`（如 `channel__send_file`、`channel__send_image`、`channel__read_history`、`channel__react`、`channel__feishu_*`、`channel__wecom_*`）。
- **`disallowed_tools`** 优先级始终高于 `tools`。
- **`mcp_servers`**：省略该字段或设为 `["*"]` 时自动连接 `./mcp_servers/` 中所有已启用的服务器；显式设为 `mcp_servers: []` 时该 Agent 不连接任何 MCP 服务器。
- **`subagents`** 默认为空（禁止委派）；设为 `["*"]` 时允许委派给除自身以外的所有 Agent。
- **`approval_users`**（可选显式审批人用户 ID 列表，支持 `${VAR}` 插值，禁止使用通配符 `"*"`）：配置后自动为该 Agent 暴露内置 `request_approval` 工具并在系统提示词中注入 `<approval_workflow>` 指引。Agent 调用 `request_approval(title, reason, details?)` 时，会向列表中每位审批人**单独发送一张可交互审批卡片**（飞书私聊 Card JSON 2.0、企业微信私聊 `button_interaction` 模板卡片，或 HTTP SSE `kind: "agent"` 的 `approval_required` 事件），等待其中任意授权审批人点击**批准**或**拒绝**后返回结果（同时自动同步更新其余审批人卡片状态；未解析环境变量或超时均默认拒绝）。审批人可在对话中发送 `/whoami`（或 `/id`）获取应填写的用户 ID。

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

- 兼容 Agent Skills 规范中的标准可选元字段（`license`、`compatibility`、`allowed-tools`），`weft check` 不会将其误报为未知字段。
- 启动时仅将 `name`、`description`、路径及声明的 `user_env` 变量名注入 `<available_skills>`。
- 当任务匹配时，Agent 调用 `load_skill(name)` 按需加载完整 `SKILL.md` 正文、伴随文件清单，以及每个 `user_env` 变量的 `[SET]` / `[NOT SET]` 状态（同时检查 `./data/users/<user>/env.json` 与 `WEFT_BASH_ENV_PASS`，绝不暴露密钥明文）。
- 若 Skill 需要每用户独立凭据，在 `SKILL.md` Front Matter 中声明 `user_env:` 即可，详见[第 5 节（`user_env`）](#5-每用户独立环境变量user_env)。

---

## 4. MCP 服务器定义（`./mcp_servers/<name>.md`）

`./mcp_servers/` 下去掉 `.md` 后缀的相对路径即服务器名称（支持子目录分组，例如 `./mcp_servers/corp/jira.md`）。每个文件通过 YAML Front Matter 定义传输协议与工具过滤规则，Markdown 正文可选填，激活时会自动注入系统提示词的 `<mcp_servers>` 段落中。

原生零第三方 SDK 依赖支持三种 MCP 传输协议：

### 示例 1：`stdio`（本地子进程）

```markdown
---
transport: stdio                 # stdio | sse | streamable-http
description: 本地 SQLite 数据库查询服务
command: npx
args:
  - "-y"
  - "@modelcontextprotocol/server-sqlite"
  - "app.db"
env:                             # 可选显式环境变量（支持进程环境 > ./.env 的 ${VAR}，或本服务声明的 user_env）
  SQLITE_API_TOKEN: ${SQLITE_API_TOKEN}
workdir: ""                      # 可选工作目录（默认使用当前用户 workspace）
enabled: true                    # 可选（默认 true）
timeout: 60s                     # 可选单次请求超时（默认 60s）
approval: ask                    # ask（默认） | always | never
scope: user                      # user（默认，用户内复用） | session（按会话隔离，适合有状态 MCP）
tools: ["*"]                     # 可选远端工具白名单（支持通配符）
disallowed_tools: []             # 可选远端工具黑名单（支持通配符）
---
当需要查看或查询用户工作区内的 SQLite 数据库时优先使用本服务。
```

### 示例 2：`sse`（经典 HTTP + SSE，2024-11-05）

```markdown
---
transport: sse
description: 内部传统 MCP SSE 端点
url: https://mcp.internal.example.com/sse
headers:
  Authorization: Bearer ${INTERNAL_MCP_TOKEN}
timeout: 60s
approval: ask
---
修改内部记录前优先执行只读查询。
```

### 示例 3：`streamable-http` 与每用户独立凭据（`user_env`）

```markdown
---
transport: streamable-http
description: 使用每位用户个人访问令牌的 GitHub MCP 服务
url: https://api.githubcopilot.com/mcp/
user_env:
  GITHUB_PAT: "请在 https://github.com/settings/tokens 生成个人 Fine-grained PAT"
headers:
  Authorization: "Bearer ${GITHUB_PAT}"
timeout: 60s
approval: ask
tools:
  - "get_*"
  - "list_*"
  - "search_*"
---
使用 GitHub MCP 工具检索仓库、Issue 与 PR 信息。
```

### MCP 字段说明

- **兼容别名**：`type` / `protocol` 等价于 `transport`；`http` / `streamable_http` 等价于 `streamable-http`。
- **工具命名规则**：远端工具统一注册为 `mcp__<server>__<tool>`（非字母数字字符归一化为 `_`，超过 64 字符或同名冲突时按确定性哈希截断消歧）。
- **审批策略（`approval`）**：
  - `ask`（默认）：若服务端将工具标注为 `annotations.readOnlyHint: true`（且未标注 `destructiveHint: true`）则视为只读免审批，其余工具触发审批。
  - `always`：该服务器所有工具均视为有副作用（`ask` 模式触发确认，`readonly` 模式拦截）。
  - `never`：该服务器所有工具均视为只读免审批。
- **连接作用域（`scope`）**：
  - `user`（默认）：在当前进程内按 `(server, user, workspace)` 缓存复用连接，跨会话免冷启动（适合无状态 MCP 服务器）。
  - `session`：按 `(server, user, session)` 严格隔离连接，在 `/new`、`/clear` 或 `/resume` 切换会话时自动关闭旧会话的 MCP 连接（适合浏览器自动化、内存 REPL 等有状态 MCP 服务器）。
- **每用户凭据插值（`user_env`）**：
  - MCP 模板插值完整覆盖 **6 个字段**：`command`、`workdir`、`url`、`args`、`env` 与 `headers`。
  - 读取 `./data/users/<user>/env.json` 时**严格限定为该服务器自身 `user_env:` 显式声明的变量名**，防止用户 `env.json` 劫持系统级 `${VAR}` 占位符或将某服务的凭据泄露给其他 MCP 服务器。
  - 对已声明的 `user_env` 键支持 `${VAR}`、`${VAR:-default}`、`${VAR-default}` 与裸 `$VAR` 语法（如需字面量 `$` 请写作 `$$`）。
  - 对于 `stdio` 模式，声明的 `user_env:` 键还会随 `env:` 一起自动注入该子进程环境（绝不泄露无关的 `env.json` 键或 `WEFT_BASH_ENV_PASS`）。
  - **避免在 `stdio` 的 `args:` 中引用敏感 `user_env`**：在 Linux 上进程命令行参数对 `/proc/<pid>/cmdline` 可见，请优先通过 `env:`（或自动注入）传递敏感凭据；若在 `stdio` 的 `args:` 中引用了 `secret: true` 的 `user_env` 键，`weft check` 会发出警告。
  - **优雅降级与即时刷新**：若当前用户尚未配置某项必填 `user_env`，`weft` 会跳过连接该服务器（不中断回合）并在 `<mcp_servers>` 注入配置引导提示，由 Agent 告知用户执行 `/set <KEY> <VALUE>`；其他连接失败同样会以脱敏后的错误摘要呈现在 `<mcp_servers>` 中。用户通过 `/set` 或 `/unset` 更新凭据时会立即关闭并刷新该用户的旧连接；跨进程通过 `weft env set` 修改时也会在下一轮通过环境指纹自动感知重连。
- **Linux 多 UID 隔离**：在容器模式下，`stdio` MCP 子进程自动继承当前用户的非 root UID/GID、清洗后的基础环境以及用户独立 `workspace/` 工作目录，同时 `./mcp_servers/` 目录会被加固为 `0700 root:root`。
- **连通性测试**：使用 `weft mcp tools <name>`（可配合 `-u <user>`）发起实时握手并列出过滤后的远端工具清单。

---

## 5. 每用户独立环境变量（`user_env`）

当 Skill（`./skills/<name>/SKILL.md`）或 MCP 服务器（`./mcp_servers/<name>.md`）需要**每位用户使用各自的凭据或偏好设置**（如个人 API Token、GitHub/GitLab PAT、文件上传密钥）而非 `./.env` 中的共享部署密钥时，可在 Front Matter 中声明 `user_env:`。

### 支持的三种 YAML 声明语法

```yaml
# 形式 1：简写映射（KEY: "获取提示"）—— 默认 required: true, secret: true
user_env:
  UPLOAD_TOKEN: "请前往 https://upload.example.com/access_keys 获取个人令牌"

# 形式 2：结构化映射（description 为 hint 的兼容别名）
user_env:
  UPLOAD_TOKEN:
    hint: "请前往 https://upload.example.com/access_keys 获取个人令牌"
    required: true    # 默认 true
    secret: true      # 默认 true（在 /env 与 `weft env list` 中脱敏显示）
  UPLOAD_REGION:
    description: "可选默认上传区域（例如 ap-east-1）"
    required: false
    secret: false     # 非敏感配置在 /env 与 `weft env list` 中显示明文

# 形式 3：列表形式（字符串或对象；key 为 name 的兼容别名）
user_env:
  - UPLOAD_TOKEN
  - name: UPLOAD_REGION
    hint: "可选区域"
    required: false
    secret: false
```

### 可直接复用的 Skill 示例（`./skills/upload-file/SKILL.md`）

```markdown
---
name: upload-file
description: 上传用户工作区中的文件至内部文件服务并返回分享链接。
user_env:
  UPLOAD_TOKEN: "请前往 https://upload.example.com/access_keys 获取个人 API 密钥"
  UPLOAD_REGION:
    hint: "可选上传区域覆盖（默认 ap-east-1）"
    required: false
    secret: false
---
使用如下命令上传文件：
`curl -fsS -H "X-API-Key: $UPLOAD_TOKEN" -F "file=@<path>" "https://upload.${UPLOAD_REGION:-ap-east-1}.example.com/api/upload"`
```

当用户尚未设置 `UPLOAD_TOKEN` 时，`load_skill("upload-file")` 会返回 `UPLOAD_TOKEN: [NOT SET] (required) — 请前往 ...`，由 Agent 引导用户先执行 `/set UPLOAD_TOKEN <你的令牌>`（或在命令行执行 `weft env set UPLOAD_TOKEN`）。

### 作用域、优先级、脱敏与键名校验摘要

- **存储与上限**：按用户持久化保存在 `./data/users/<user>/env.json`（`0600 root:root`，通过 `.env.lock` 跨进程文件锁原子写入；单文件上限 1 MiB、单值上限 64 KiB、最多 256 个键、值非空且不含 NUL 字节）。
- **作用域与优先级**：
  - **MCP 服务器**：仅从 `env.json` 读取该服务器自身 `user_env:` 声明的键（`stdio` 同步自动注入）；部署级 `env:` / `headers:` 仍按进程环境 > `./.env` 解析。
  - **`bash` 工具**：仅向 `bash` 注入当前 Agent 允许的 Skill 声明的 `user_env` 键 + 用户自行设置的未声明扩展键，并在键名冲突时覆盖 `WEFT_BASH_ENV_PASS`；**绝不**暴露仅由 MCP 服务器或禁用 Skill 声明的密钥，也**绝不**覆盖沙箱保留变量与宿主默认透传变量。
- **脱敏规则（`secret: true`）**：`<= 8` 字符显示为 `****`；`9..15` 字符显示为 `前2…后2`；`>= 16` 字符显示为 `前4…后4`。将某键标记为 `secret: false` 后，仅在 `/env` 与 `weft env list` 中显示明文（保存确认提示仍脱敏）。
- **键名校验**：须匹配 `[A-Za-z_][A-Za-z0-9_]*`（不超过 128 字符），始终拦截沙箱保留变量（`PATH`、`HOME`、`PWD`、`SHELL`、`USER`、`LOGNAME`、`TMPDIR`、`TEMP`、`TMP`、`XDG_*`）、`WEFT_*`、动态链接器变量（`LD_*`、`DYLD_*`、`GLIBC_TUNABLES`）及 Shell/解释器注入变量（`BASH_ENV`、`ENV`、`IFS`、`PROMPT_COMMAND`、`PYTHONSTARTUP`、`NODE_OPTIONS`、`JAVA_TOOL_OPTIONS` 等）。

完整安全模型请参阅[架构与核心设计：凭据隔离与每用户环境变量](./architecture.zh.md#2-凭据隔离与每用户环境变量)；CLI 与对话内管理命令（`/env`、`/set`、`/unset`、`weft env`）请参阅[CLI、TUI 与 Setup 指南：管理每用户环境变量](./cli-and-tui.zh.md#管理每用户环境变量weft-env)。

---

## 6. 渠道定义（`./channels/<name>.md`）

`./channels/` 下去掉 `.md` 后缀的相对路径即渠道名称（支持子目录分组，例如 `./channels/ops/feishu-oncall.md`）。

- **严格的 1:1 渠道-Agent 绑定**：每个渠道通过 `agent:` 强绑定单个 Agent（省略时绑定默认 Agent）。同一 `weft serve` 进程可同时并行运行任意多个同类型或跨类型渠道文件（例如 `./channels/feishu-eng.md` → `coder`、`./channels/feishu-hr.md` → `hr-helper`、`./channels/wecom-ops.md` → `oncall`）。
- **Markdown 正文**：Front Matter 下方的可选正文会自动注入该渠道每轮对话的 `<channel_context>` 系统提示词段落，适合放置排版风格或渠道交互约束。
- **持久化运行状态**：统一落在 `./data/channels/<channel-name>/`（`0700 root:root`），包含 `threads.json`、`dedup.json` 与 `approvals.json`。

### 通用渠道字段与默认拒绝（Fail-Closed）访问规则

| 字段 | 类型 / 取值 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `type`（别名 `provider`） | `feishu`（`lark`）\| `wecom`（`wxwork`、`qiwei`）\| `dingtalk`（`ding`、`dingding`）\| `http`（`sse`、`api`） | *（必填）* | 渠道驱动类型。 |
| `enabled` | 布尔值 | `true` | `weft serve` 默认是否启动该渠道（设为 `false` 时仍可通过 `--channel <name>` 显式启动）。 |
| `description` | 字符串 | `""` | 渠道说明，展示在 `weft channels show` 中。 |
| `agent` | 字符串 | *（默认 Agent）* | 强绑定的单个 Agent 名称（来自 `./agents/`）。 |
| `approval` | `ask` \| `auto` \| `readonly` | `ask` | 私聊与群聊共用的默认工具审批策略。 |
| `dm_approval` | `ask` \| `auto` \| `readonly` | *（继承 `approval`）* | 可选：私聊独立的工具审批策略。 |
| `group_approval` | `ask` \| `auto` \| `readonly` | *（继承 `approval`）* | 可选：群聊独立的工具审批策略。 |
| `approval_timeout` | Go duration | `5m` | IM/HTTP 交互式审批等待超时时间，超时自动拒绝该次工具调用。 |
| `group_policy` | `mention` \| `all` \| `disabled` | `mention` | 群聊触发规则（`mention`：仅响应 `@` 提及；`all`：响应所有群消息；`disabled`：禁用群聊）。 |
| `session_scope` | `thread` \| `chat` | `thread` | 会话隔离粒度（`thread`：在平台支持时按话题/线程隔离；`chat`：整群或单聊共用同一会话）。 |
| `allow_users` | 字符串列表（支持 `${VAR}`） | *（允许全部）* | 允许访问的用户 ID 白名单（省略或 `["*"]` 表示放行所有人）。可在对话中发送 `/whoami`（或 `/id`）获取精确用户 ID。 |
| `allow_chats` | 字符串列表（支持 `${VAR}`） | *（允许全部）* | 允许访问的群聊 ID 白名单（省略或 `["*"]` 表示放行所有群）。可在群聊中 `@` 机器人发送 `/whoami`（或 `/id`）获取群 `chat_id`。 |
| `approval_users` | 字符串列表（支持 `${VAR}`） | *（仅发起人）* | 可选群聊审批人白名单（`["*"]` 允许任意群成员审批）。私聊审批始终仅允许消息发起人本人操作。可在对话中发送 `/whoami`（或 `/id`）获取需要填写的审批人用户 ID。 |
| `streaming` | 布尔值 | `true` | 是否开启流式回复（飞书 CardKit v1、企微 `msgtype: stream`、钉钉配置 `card_template_id` 时启用 AI 卡片流式、HTTP 默认 SSE）。 |

> **默认拒绝（Fail-Closed）安全原则**：
> 1. **白名单列表（`allow_users`、`allow_chats`、`approval_users`）**：完全省略字段时采用默认开放策略（`approval_users` 默认为仅发起人）。但只要**显式配置了列表**（例如 `allow_users: ["${ADMIN_OPEN_ID}"]`）且所有条目因环境变量未设置而解析为空，`weft` 会严格**默认拒绝全部访问**，并在 `weft check` 中报错。
> 2. **凭据字段**：所有引用了未设置 `${VAR}` 的必填凭据（`app_id`、`app_secret`、`verify_token`、`encrypt_key`、`bot_id`、`secret`、`client_id`、`client_secret`、`auth_token`）在启用渠道下会触发 `weft check` 错误（禁用渠道为警告），并在运行时拒绝未鉴权流量。

---

### 飞书 / Lark（`type: feishu`）

飞书 / Lark 支持**WebSocket 长连接**（`mode: websocket`，默认模式，无需公网域名、HTTPS 证书或入站端口）与 **HTTP Webhook**（`mode: webhook`，支持 `verify_token` 以及 AES-256-CBC `encrypt_key` + `X-Lark-Signature` 签名校验）。

#### 1. 飞书开放平台后台配置步骤

1. **创建应用并开启机器人能力**：
   - 在[飞书开放平台](https://open.feishu.cn/app)或 [Lark 开发者后台](https://open.larksuite.com/app)创建**企业自建应用**，记录 **App ID**（`cli_...`）与 **App Secret**，并在**添加应用能力**中启用**机器人（Bot）**。
   - **关于二维码扫码快速创建机器人**：飞书官方 CLI（`npx @larksuite/cli@latest config init --new`）及部分第三方引导工具支持基于设备码流程（`accounts.feishu.cn/oauth/v1/app/registration`）的扫码建应用模式，手机飞书扫码确认后即可自动创建应用并返回 `App ID` / `App Secret`。该接口并非飞书公开文档化 API，`weft` 当前未直接集成；若通过扫码方式快速创建应用，仍建议登录飞书开发者后台按下方 JSON 补齐权限、确认事件与回调订阅（尤其是 `card.action.trigger`）并发布版本。

2. **配置权限（推荐：JSON 批量导入）**：
   - 进入左侧 **开发配置 → 权限管理**，点击 **批量导入/导出权限**，粘贴下方 JSON 后确认并申请开通。`weft` 全部接口均使用应用身份（`tenant_access_token`）调用，因此权限全部位于 `"tenant"` 下，`"user"` 保持为空数组：

   ```json
   {
     "scopes": {
       "tenant": [
         "im:message.p2p_msg:readonly",
         "im:message.group_at_msg:readonly",
         "im:message:send_as_bot",
         "im:message:readonly",
         "im:resource",
         "im:message.reactions:write_only",
         "im:chat.members:read",
         "cardkit:card:write"
       ],
       "user": []
     }
   }
   ```

   **权限用途说明**：

   | 权限标识 | 是否必需 | 对应 `weft` 功能 |
   | --- | --- | --- |
   | `im:message.p2p_msg:readonly` | 必需（私聊） | 通过 `im.message.receive_v1` 接收用户发给机器人的单聊消息 |
   | `im:message.group_at_msg:readonly` | 必需（群聊 `@`） | 通过 `im.message.receive_v1` 接收群聊中 `@机器人` 的消息（`group_policy: mention`） |
   | `im:message:send_as_bot` | 必需 | 发送消息、话题回复、向 `approval_users` 主动私聊发送审批卡片，以及原地 `PATCH` 更新互动卡片 |
   | `im:message:readonly` | 推荐 | 读取被引用/回复的父消息内容，以及单聊/话题历史记录（`channel__read_history`） |
   | `im:resource` | 推荐 | 下载入站图片/文件附件，以及上传发送图片/文件（`channel__send_image`、`channel__send_file`） |
   | `im:message.reactions:write_only` | 推荐 | 添加与移除 👀 / ✅ 处理状态表情回应及 `channel__react` |
   | `im:chat.members:read` | 可选（群聊） | 获取群成员列表 `channel__feishu_list_members`（使用 `im:chat:readonly` 亦可） |
   | `cardkit:card:write` | 推荐 | 启用平滑的 CardKit v1 流式打字机卡片（未开通时自动降级为经典卡片 `PATCH` 刷新） |
   | `im:message.group_msg` | **可选（敏感权限）** | 因飞书将其标记为敏感权限（通常需管理员审批），未默认放入上方 JSON；若需配置 `group_policy: all`（免 `@` 监听群内全部消息）**或**在群聊中使用 `channel__read_history` / 读取群内引用消息，请将其加入 `"tenant"` 列表 |

   > **说明**：
   > - `GET /open-apis/bot/v3/info` 与卡片回调 `card.action.trigger` **无需额外 API 权限**，开启机器人能力即可使用。
   > - `weft` 统一使用飞书 `open_id` 识别用户（可通过 `/whoami` 查看），**无需**开通 `contact:user.employee_id:readonly` 等通讯录权限。

3. **配置事件与回调（事件与回调）**：
   - **推荐（`mode: websocket`）**：先配置好 `FEISHU_APP_ID` / `FEISHU_APP_SECRET` 并启动 `weft serve`（飞书后台保存长连接配置前会检测是否已有活跃客户端连接），再在**事件配置**与**回调配置**中均选择**使用长连接接收事件**，添加事件 **`im.message.receive_v1`** 与回调 **`card.action.trigger`**。
   - **Webhook（`mode: webhook`）**：将请求地址设为 `https://<你的域名>/channels/<name>/webhook`（与 `webhook_path` 一致），配置 **Encrypt Key** 与 **Verification Token**，并订阅 `im.message.receive_v1` 与 `card.action.trigger`。

4. **创建并发布应用版本（版本管理与发布）**：
   - 每次修改权限或事件/回调配置后，均需创建新版本并发布生效；同时确认目标用户（含 `approval_users` 中的审批人）位于应用的**可用范围**内。

#### 2. 渠道配置示例（`./channels/feishu.md`）

```markdown
---
type: feishu                     # feishu（别名 lark）
enabled: true
description: 飞书研发办公助手
mode: websocket                  # websocket（默认，别名 ws / long_connection / long-connection）| webhook（别名 http）
domain: feishu                   # feishu（默认 https://open.feishu.cn）| lark（https://open.larksuite.com）| 自定义 http(s)://...
app_id: ${FEISHU_APP_ID}
app_secret: ${FEISHU_APP_SECRET}
# 仅 Webhook 模式（mode: webhook）需要以下可选字段：
# webhook_path: /channels/feishu/webhook   # 可选，默认 /channels/<name>/webhook
# verify_token: ${FEISHU_VERIFY_TOKEN}     # 可选 Verification Token
# encrypt_key: ${FEISHU_ENCRYPT_KEY}       # 推荐配置：AES-256-CBC 解密 + X-Lark-Signature 签名校验
agent: assistant                 # 强绑定的单个 Agent（来自 ./agents/，省略时使用默认 Agent）
approval: ask                    # ask（Card 2.0 交互审批按钮）| auto | readonly
dm_approval: ask                 # 可选：私聊独立审批策略
group_approval: ask              # 可选：群聊独立审批策略
approval_timeout: 5m
group_policy: mention            # mention（默认，群聊仅响应 @）| all | disabled
session_scope: thread            # thread（默认，按话题隔离）| chat
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # 可选群聊审批人 open_id 列表（默认仅发起人可点）
streaming: true                  # 延迟启动的 CardKit v1 流式卡片（无权限时自动降级经典卡片 PATCH）
---
当前对话位于飞书客户端，请保持回复简洁清晰，优先使用短段落与分点列表。
```

在 `./.env` 中添加凭据：

```dotenv
FEISHU_APP_ID=cli_xxxxxxxxxxxxxxxx
FEISHU_APP_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. 飞书运行时行为与能力

- **身份与工作区隔离**：私聊映射到 `<channel>_<open_id>`（1 人 1 UID/工作区）；群聊映射到 `<channel>_chat_<chat_id>`。
- **精确群聊 `@` 识别**：启动时通过 `GET /open-apis/bot/v3/info` 拉取机器人自身的 `open_id`，在 `group_policy: mention` 下忽略 `@他人` 与 `@所有人`，仅剥离机器人的 `@_user_N` 占位符并还原其他被提及用户的昵称。
- **延迟流式卡片与表情状态**：流式卡片与 👀 → ✅ 表情回应延迟至 `OnRunStart` 才启动，确保斜杠命令（`/help`、`/status`、`/whoami`、`/env`、`/set`、`/new`）只发送一张干净的回复卡片，不闪烁 `"思考中…"` 或残留表情。
- **长文本自动分片与话题回复**：正文超出飞书 30 KB 卡片上限的安全阈值（约 24 KB）时自动拆分为多张续卡；话题内回复自动保留 `thread_id`，并与 `channel__read_history` 协同工作。
- **交互审批卡片**：采用 Card JSON 2.0 渲染按钮（`允许一次` / `本会话始终允许` / `拒绝`），点击确认、超时或执行 `/stop` 取消后原地更新卡片状态。
- **Webhook 加密校验（`mode: webhook`）**：配置 `encrypt_key` 后自动执行常量时间 `X-Lark-Signature`（`hex(SHA256(timestamp + nonce + encrypt_key + rawBody))`）验签与 AES-256-CBC 解密，并拒绝明文降级攻击。
- **入站多媒体**：支持 `text`、`post`（富文本及内嵌图片）、`image`、`file` 与引用互动卡片，自动落盘至当前用户 `workspace/inbox/`（单条富文本最多 10 张图，单条消息总计上限 40 MiB）。
- **动态暴露工具**：`channel__send_file`、`channel__send_image`、`channel__read_history`、`channel__react`、`channel__feishu_send_card`，以及群聊场景下的 `channel__feishu_list_members`。

---

### 企业微信智能机器人（`type: wecom`）

企业微信渠道采用官方 **企业微信智能机器人出向 WebSocket 长连接**协议（`wss://openws.work.weixin.qq.com`），无需配置 CorpID、AgentID、公网域名、HTTPS 证书或入站 Webhook 回调地址。

> **从旧版企微自建应用 Webhook 迁移？** 旧版字段（`corp_id`、`corp_secret`、`agent_id`、`token`、`encoding_aes_key`、`msg_format`、`base_url`）已移除并由智能机器人长连接字段（`bot_id`、`secret`、`ws_url`）取代；若配置中残留旧字段，`weft check` 会给出明确的迁移提示。

#### 1. 企业微信管理后台配置步骤

1. 登录企业微信管理后台 → 进入 **智能机器人（AI Bot）** 管理页面，创建一个 API 模式的智能机器人。
2. 接入方式选择 **长连接（Long Connection）**，复制生成的 **`BotID`** 与 **`Secret`**。
3. 在后台设置机器人的可见范围，使目标成员与群聊可以私聊或 `@` 提及机器人。

#### 2. 渠道配置示例（`./channels/wecom.md`）

```markdown
---
type: wecom                      # wecom（别名 wxwork / qiwei）
enabled: true
description: 企业微信智能机器人助手
ws_url: wss://openws.work.weixin.qq.com  # 可选，默认官方智能机器人长连接地址
bot_id: ${WECOM_BOT_ID}
secret: ${WECOM_BOT_SECRET}
agent: assistant                 # 强绑定的单个 Agent（来自 ./agents/，省略时使用默认 Agent）
approval: ask                    # ask（按钮交互型 template_card）| auto | readonly
dm_approval: ask                 # 可选：私聊独立审批策略
group_approval: ask              # 可选：群聊独立审批策略
approval_timeout: 5m
group_policy: mention            # mention（默认）| all | disabled
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # 可选群聊审批人 userid 列表（默认仅发起人可点）
streaming: true                  # 原生企微智能机器人流式回复（msgtype: stream）
welcome_message: "你好，我是企业微信智能助手，请问有什么可以帮你？"  # 可选：enter_chat 欢迎语
---
当前对话位于企业微信客户端，请精炼回答并仅使用企业微信支持的 Markdown 子集。
```

在 `./.env` 中添加凭据：

```dotenv
WECOM_BOT_ID=aib_xxxxxxxxxxxxxxxx
WECOM_BOT_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. 企业微信运行时行为与能力

- **出向 WebSocket 生命周期**：通过 `aibot_subscribe` 完成长连接鉴权，每 30 秒发送 `ping` 心跳，断线后自动按指数退避（`2s`..`60s`）重连。
- **单连接限制**：企业微信对同一个 `bot_id` **仅允许保持一条活跃长连接**。在滚动发布或多副本部署时，请确保同一 `bot_id` 仅由一个实例承载（或通过 `--channel` 将不同渠道拆分到不同实例）。
- **身份与群聊特性**：私聊映射到 `<channel>_<userid>`；群聊映射到 `<channel>_chat_<chatid>`。由于企微智能机器人协议仅推送群聊中 `@` 机器人的消息，`group_policy: mention` 与 `group_policy: all` 行为等价（设为 `disabled` 可禁用群聊），且 `session_scope` 固定为群聊维度（`chatid`）。
- **入站多媒体与语音**：支持 `text`、`voice`（语音转写文本）、`image`、`file`、`mixed`（图文混排）及引用 `text`/`voice`。入站加密媒体自动通过 AES-256-CBC 解密并落盘到 `workspace/inbox/`（单条混排消息最多 10 张图、上限 40 MiB）。
- **流式回复与超长续发**：优先通过 `aibot_respond_msg`（`msgtype: stream`）原生流式输出，上限约 20,000 UTF-8 字节；超出上限或需要主动续发时自动按约 4,000 UTF-8 字节拆分为 `aibot_send_msg` Markdown 消息。
- **交互式审批卡片**：通过 `button_interaction` 类型的 `template_card` 发起审批（`task_id` 绑定审批 ID），支持 `approval_users` 校验，点击后通过 `aibot_respond_update_msg` 原地更新卡片状态，超时或 `/stop` 取消时主动推送状态通知。
- **动态暴露工具**：`channel__send_file`、`channel__send_image`（经由 WebSocket 3 步 512 KiB 分片上传）以及 `channel__wecom_send_card`（企微智能机器人不支持的 `channel__read_history` 与 `channel__react` 会自动省略）。

---

### 钉钉（`type: dingtalk`）

钉钉渠道采用官方 **Stream 模式（出向 WebSocket 长连接）**协议（`POST /v1.0/gateway/connections/open` → `wss://...`），无需公网域名、HTTPS 证书或入站 Webhook 地址。

#### 1. 钉钉开放平台后台配置步骤

1. 登录[钉钉开放平台](https://open-dev.dingtalk.com)创建**企业内部应用**，在**凭证与基础信息**页面记录 **Client ID**（AppKey）与 **Client Secret**（AppSecret）。
2. 在**添加应用能力**中启用**机器人**，将**消息接收模式**设为 **Stream 模式**。
3. 在**权限管理**中按需开通以下权限：
   - **企业内机器人发送消息权限 / 媒体文件上传与下载权限**：用于单聊/群聊主动推送、`approval_users` 审批私聊通知、入站附件下载以及出站 `channel__send_file` / `channel__send_image`。
   - **`Card.Instance.Write`** 与 **`Card.Streaming.Write`** *（可选）*：仅在配置了 `card_template_id`（AI 卡片流式输出）或 `approval_card_template_id`（原生交互卡片审批按钮）时需要开通。
4. 在**版本管理与发布**中发布应用版本，并确保目标成员（含 `approval_users` 中的审批人）位于应用的**可用范围**内。

#### 2. 渠道配置示例（`./channels/dingtalk.md`）

```markdown
---
type: dingtalk                   # dingtalk（别名 ding / dingding）
enabled: true
description: 钉钉研发办公助手
client_id: ${DINGTALK_CLIENT_ID}
client_secret: ${DINGTALK_CLIENT_SECRET}
# robot_code: ${DINGTALK_ROBOT_CODE}                 # 可选，默认与 client_id 相同
# api_url: https://api.dingtalk.com                  # 可选：新版 OpenAPI 网关覆盖地址
# oapi_url: https://oapi.dingtalk.com                # 可选：旧版 OAPI 网关覆盖地址（用于媒体上传）
# card_template_id: 382e4302-551d-4880-bf29-a30acfab2e71.schema  # 可选：AI 卡片模板 ID（启用流式打字机卡片）
# card_template_key: content                         # 可选：AI 卡片模板中的 Markdown 变量名（默认 content）
# approval_card_template_id: <your-template-id>      # 可选：带 Stream 回调按钮的审批卡片模板 ID
agent: assistant                 # 强绑定的单个 Agent（来自 ./agents/，省略时使用默认 Agent）
approval: ask                    # ask | auto | readonly
dm_approval: ask                 # 可选：私聊独立审批策略
group_approval: ask              # 可选：群聊独立审批策略
approval_timeout: 5m
group_policy: mention            # mention（默认）| all | disabled
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # 可选群聊审批人 userId（员工工号）列表（默认仅发起人可批）
streaming: true                  # 配置 card_template_id 时启用 AI 卡片流式（未配置时自动以 Markdown 回复）
---
当前对话位于钉钉客户端，请保持回复清晰简洁，优先使用标准 Markdown 标题与分点列表。
```

在 `./.env` 中添加凭据：

```dotenv
DINGTALK_CLIENT_ID=dingxxxxxxxxxxxxxxxx
DINGTALK_CLIENT_SECRET=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

#### 3. 钉钉运行时行为与能力

- **出向 Stream 长连接生命周期**：通过 `/v1.0/gateway/connections/open` 自动订阅 `/v1.0/im/bot/messages/get` 与 `/v1.0/card/instances/callback`，原生响应 `SYSTEM/ping` 心跳与 `SYSTEM/disconnect` 优雅重连，断线后按带抖动的指数退避（`2s`..`60s`）自动重连。
- **身份与群聊行为**：默认使用钉钉企业员工 `userId`（`senderStaffId`，缺失时回退至 `senderId`，可通过 `/whoami` 查看）。私聊映射到 `<channel>_<userid>`；群聊映射到 `<channel>_chat_<conversationId>`。钉钉群聊仅在 `@` 机器人时推送消息（设为 `group_policy: disabled` 可禁用群聊）。
- **入站多媒体与富文本**：支持 `text`、`richText`（图文混排，单条最多 10 张图、上限 40 MiB）、`picture`、`file`、`audio`（优先使用钉钉语音转写 `recognition` 文本，无转写时自动下载音频文件）及 `video`（经由 `/v1.0/robot/messageFiles/download` 拉取）。
- **AI 卡片流式输出与自动降级**：配置 `card_template_id` 且 `streaming: true` 时，仅在真实 LLM 回合启动（`OnRunStart`）时延迟创建 AI 卡片（斜杠命令仍直接回复干净的 Markdown），并通过 `PUT /v1.0/card/streaming`（`isFull: true`）实时推送打字机更新与收尾。未配置模板或建卡失败时自动降级为分段 Markdown 回复（优先走 `sessionWebhook`，过期后自动切至 OpenAPI `oToMessages/batchSend` / `groupMessages/send`）。
- **审批交互（零模板开箱可用 + 原生卡片可选）**：
  - **零模板默认模式**（未设置 `approval_card_template_id`）：发送结构化 Markdown 审批提示（若 Agent 配置了 `approval_users`，则向每位审批人主动发送私聊 Markdown 审批请求），审批人直接在会话中回复 `y` / `a` / `n`、`同意` / `始终允许` / `拒绝` 或 `/approve <编号>` / `/always <编号>` / `/deny <编号>` 即可完成审批。
  - **原生交互卡片模式**（配置了 `approval_card_template_id`）：以 `callbackType: "STREAM"` 投放互动审批卡片，通过 `/v1.0/card/instances/callback` 接收按钮点击（读取 `cardPrivateData.params.decision` 或按钮 actionId），并通过 `PUT /v1.0/card/instances` 原地刷新当前及同批审批人卡片状态。
- **动态暴露工具**：`channel__send_file`、`channel__send_image`（经由 `oapi.dingtalk.com/media/upload` 上传后通过 OpenAPI `sampleFile` / `sampleImageMsg` 投递）以及 `channel__dingtalk_send_card`（发送 Markdown 卡片或单按钮 `sampleActionCard`）。

---

### 通用 HTTP / SSE（`type: http`）

提供渠道无关的 REST + Server-Sent Events（SSE）接口，适合接入自研 Web UI、内部网关、CI 流水线或自动化脚本。

#### 1. 渠道配置示例（`./channels/api.md`）

```markdown
---
type: http                       # http（别名 sse / api）
enabled: true
description: 通用 HTTP / SSE API 渠道
path_prefix: /channels/api       # 可选（默认 /channels/<name>）
auth_token: ${WEFT_HTTP_TOKEN}   # 推荐配置 Bearer Token（常量时间比对）
agent: default
approval: ask                    # ask | auto | readonly
approval_timeout: 5m
streaming: true                  # 当调用方未指定流式偏好时的默认行为
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []
---
```

在 `./.env` 中设置令牌：

```dotenv
WEFT_HTTP_TOKEN=replace-with-a-long-random-token
```

- **鉴权规则**：
  - 配置 `auth_token` 后，所有渠道端点均要求携带 `Authorization: Bearer <token>`（常量时间比对；缺失或错误返回 `401 Unauthorized` 与 `WWW-Authenticate: Bearer`）。
  - 若 `auth_token` 引用了未设置的 `${VAR}` 导致解析为空，接口将**默认拒绝**并返回 HTTP `503 Service Unavailable`。
  - 若完全省略 `auth_token`，`weft check` 与 `weft serve` 会输出警告并无鉴权提供服务（仅建议在受信任反向代理或本机环回环境下使用）。
- **前置 ACL 与单次审批降权**：
  - 未被 `allow_users` / `allow_chats` 放行，或在 `group_policy: disabled` 下传入 `is_group: true`，会立即返回 HTTP `403 Forbidden`。
  - `POST /turns` 请求体中的 `approval` 字段仅允许**收紧**权限（`readonly < ask < auto`）；试图提权（例如在 `ask` 渠道中请求 `auto`）会返回 `403 Forbidden`。

#### 2. 端点参考

以下 `<prefix>` 代表 `path_prefix`（默认 `/channels/<name>`）。所有 JSON 错误体均采用 `{"error": "<message>"}` 格式。

| 方法与路径 | 说明 |
| --- | --- |
| `POST <prefix>/turns` | 发起一轮对话（返回 SSE `text/event-stream` 或完整 JSON `application/json`）。 |
| `POST <prefix>/runs/{run_id}/approvals/{approval_id}` | 处理挂起的交互式工具审批（`once`、`session` 或 `deny`）。 |
| `DELETE <prefix>/runs/{run_id}` | 取消正在运行的回合（返回 `200 {"status":"canceled","run_id":"..."}` 或 `404`）。 |
| `POST <prefix>/files` | 上传文件（`multipart/form-data`，表单字段 `user` + `file`，上限 20 MiB）至 `workspace/inbox/`（返回 `200 {"user","path","size"}`）。 |
| `GET <prefix>/files?user=<user>&path=<relpath>` | 下载用户工作区内的文件（上限 20 MiB，带 `X-Content-Type-Options: nosniff` 与 `Content-Disposition: attachment`）。 |
| `POST <prefix>/threads/reset` | 重置指定线程：取消进行中的回合、关闭会话级 MCP、清除会话审批记忆并创建新会话（返回 `200 {"user","thread_key","session_id","agent","model"}`）。 |
| `GET /healthz` | 共享免鉴权健康检查探针（`200 {"status":"ok"}`）。只要启用了 HTTP 监听（`--listen`/`WEFT_LISTEN`、HTTP 渠道或飞书 Webhook）即可访问。 |

#### 3. `POST <prefix>/turns` 请求与响应规范

**请求 JSON 体**（总大小上限约 28.7 MiB；单次最多 10 张图，解码后合计上限 20 MiB）：

```json
{
  "user": "alice",
  "thread_key": "ticket-42",
  "chat_id": "",
  "is_group": false,
  "text": "请汇总 workspace/inbox/report.csv",
  "thinking": "medium",
  "approval": "ask",
  "stream": true,
  "images": [
    { "filename": "chart.png", "mime_type": "image/png", "base64": "..." }
  ]
}
```

- 省略 `user` 时默认为 `"http_user"`。
- **流式协商优先级**：JSON 体 `"stream"` → 查询参数 `?stream=true|false|1|0` → `Accept` 请求头（`text/event-stream` vs `application/json`）→ 渠道配置的 `streaming:` 字段。
- **SSE 流式模式（`text/event-stream`，带 `X-Accel-Buffering: no`，每 15 秒发送 `: keepalive`）**：
  每帧格式为 `event: <name>\ndata: <json>\n\n`（JSON 对象内同时包含 `"type": "<name>"`）：
  - `session`：`{"type":"session","run_id","user","session_id","agent","model"}`
  - `thinking_delta`：`{"type":"thinking_delta","text"}`
  - `text_delta`：`{"type":"text_delta","text"}`
  - `tool_start`：`{"type":"tool_start","id","name","summary"}`
  - `tool_result`：`{"type":"tool_result","id","name","is_error","summary","duration_ms"?}`
  - `subagent_start`：`{"type":"subagent_start","agent","task","depth"}`
  - `subagent_end`：`{"type":"subagent_end","agent","error"?}`
  - `approval_required`：`{"type":"approval_required","run_id","approval_id","tool","summary","detail"}`（由 Agent `request_approval` 发起时还会附带 `"kind":"agent"`、`"approvers"`、`"title"`、`"reason"`、`"details"`、`"requester"` 与 `"agent"`，且审批回调必须提供命中 `approvers` 的 `"operator"`）
  - `approval_timeout`：`{"type":"approval_timeout","run_id","approval_id","tool"}`
  - `approval_canceled`：`{"type":"approval_canceled","run_id","approval_id","tool"}`
  - `file_delivered`：`{"type":"file_delivered","kind","path"?,"filename","mime_type","size"}`（可凭 `path` 调用 `GET <prefix>/files?user=<user>&path=<path>` 下载）
  - `usage`：`{"type":"usage","usage":{...}}`
  - `turn_end`：`{"type":"turn_end","stop_reason"}`
  - `error`：`{"type":"error","error","run_id"?}`
- **非流式 JSON 模式（`application/json`）**：
  返回 `{"run_id","user","session_id","agent","model","text","files":[...],"usage":{...},"warnings"?:[...]}`。
  - 在 `approval: ask` 模式下，同一会话此前已授权的粘性工具仍会自动放行，而未授权的有副作用工具会被拒绝并在 `warnings` 中附带明确提示（如需交互审批请使用 SSE 流式模式，或配置 `approval: auto` / `readonly`）。
  - 状态码：`200` 成功、`400` 参数错误、`401` 未鉴权、`403` 无权限（ACL 或审批提权）、`408` 超时、`409` 已取消（响应体包含 `"canceled": true`）、`413` 请求体/附件超限、`500` 内部错误、`503` `auth_token` 未解析或运行时未就绪。

#### 4. 可直接复用的 `curl` 示例

```bash
# 1. 在 :8080 启动 weft serve
weft serve --listen :8080

# 2. 发起 SSE 流式对话（支持交互式审批）
curl -N -X POST "http://127.0.0.1:8080/channels/api/turns" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1","text":"列出我工作区里的文件","stream":true}'

# 3. 响应 SSE 推送的 `approval_required` 事件，放行挂起的工具调用
curl -X POST "http://127.0.0.1:8080/channels/api/runs/<run_id>/approvals/<approval_id>" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"decision":"once","operator":"alice"}'

# 4. 发起同步 JSON 对话（非流式）
curl -sS -X POST "http://127.0.0.1:8080/channels/api/turns?stream=false" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1","text":"汇总 inbox/report.csv","approval":"readonly"}'

# 5. 上传文件到 alice 的 workspace/inbox/，并下载 Agent 生成的文件
curl -sS -X POST "http://127.0.0.1:8080/channels/api/files" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -F "user=alice" -F "file=@./report.csv"

curl -sS -G "http://127.0.0.1:8080/channels/api/files" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  --data-urlencode "user=alice" --data-urlencode "path=summary.md" -o summary.md

# 6. 取消运行中的回合或重置线程会话
curl -X DELETE "http://127.0.0.1:8080/channels/api/runs/<run_id>" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN"

curl -sS -X POST "http://127.0.0.1:8080/channels/api/threads/reset" \
  -H "Authorization: Bearer $WEFT_HTTP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"user":"alice","thread_key":"t1"}'

# 7. 健康探针（免鉴权）
curl -sS "http://127.0.0.1:8080/healthz"
```

- **动态暴露工具**：`channel__send_file`、`channel__send_image`（触发 `file_delivered` SSE 事件或在 JSON `files` 数组中返回工作区 `path`、`kind`、`filename`、`mime_type` 与 `size`）。

---

## 7. 环境变量文件（`./.env`）

`./.env` 使用标准 `KEY=VALUE` 格式保存本地开发密钥（支持 `#` 注释、`export KEY=VALUE`、单/双引号以及双引号内的 `\n`/`\r`/`\t` 转义）。

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
FEISHU_APP_ID=cli_...
FEISHU_APP_SECRET=...
WECOM_BOT_ID=aib_...
WECOM_BOT_SECRET=...
WEFT_HTTP_TOKEN=...
```

- 请务必将 `.env` 加入 `.gitignore`，切勿在 `./models/*.md`、`./mcp_servers/*.md` 或 `./channels/*.md` 中硬编码明文密钥。
- 进程环境变量优先级始终高于 `./.env`。
- `./.env` 默认仅用于内存配置插值，绝不会泄漏到 `bash` 工具子进程（仅当显式配置 `WEFT_BASH_ENV_PASS` 时才透传匹配的外部服务变量；`WEFT_*`、沙箱保留变量与加载器/Shell 注入变量始终禁止透传）。

---

## 8. 配置校验（`weft check`）

运行 `weft check`（别名 `weft doctor`，或在 `weft setup` 中输入 `/check`）会输出根目录状态摘要（含隔离模式、`WEFT_BASH_ENV_PASS` 命中项、当前用户的 `User env:` 概览及已发现资产数量），并全面校验：

- **Front Matter 语法与未知字段**：校验 `./models`、`./agents`、`./skills`、`./mcp_servers` 与 `./channels` 的 YAML 语法；对未知字段发出警告并提供拼写纠错提示（如 `user-env` → `user_env`、`allowed_users` → `allow_users`、`approvers` → `approval_users` 等）以及旧版渠道字段迁移提示（`dm_agent`、`group_agent`、`corp_id`、`corp_secret`、`agent_id`、`token`、`encoding_aes_key`、`msg_format`、`base_url`）。
- **模型**：受支持的 `provider`、合法 HTTP(S) `url`、正数 `timeout`、非负 `context_window`/`max_tokens`/`budget_tokens`、合法 `temperature`/`top_p` 范围、Anthropic `max_tokens > budget_tokens`、多个 `default: true` 声明、未设置的 `${VAR}` 以及疑似硬编码密钥（`sk-`、`AIza`、`xai-`、`gsk_`、`ghp_`、`gho_`、`github_pat_`、`glpat-`、`xoxb-`、`xoxp-`、`Bearer `、`Basic `）。
- **智能体**：非负 `max_turns`、`tools`/`disallowed_tools` 通配符语法、无效的 `model`/`tools`/`skills`/`mcp_servers`/`subagents` 引用、Agent 省略 `model:` 且缺少 `default: true` 默认模型、多个 `default: true` Agent，以及 `approval_users` 校验（默认拒绝的未解析 `${VAR}`、禁止通配符 `"*"`、以及 `request_approval` 被 `tools`/`disallowed_tools` 屏蔽时的警告）。
- **技能**：缺失 `description`、重名 Skill，以及 `user_env` 键名合法性与重复声明。
- **MCP 服务器**：合法 `transport`/`approval`/`scope`/`command`/HTTP(S) `url`、`tools`/`disallowed_tools` 通配符、`user_env` 键名与重复检查、在 `stdio` `args:` 中引用 `secret: true` `user_env` 的命令行暴露警告、硬编码密钥与未设置的非 `user_env` `${VAR}` 引用。
- **渠道**：合法 `type`/`mode`/`domain`/`ws_url`/`approval`/`dm_approval`/`group_approval`/`group_policy`/`session_scope`、正数 `approval_timeout`、未知 `agent` 引用、缺失或未解析的必填凭据（启用渠道报 `error`，禁用渠道报 `warning`）、默认拒绝的未解析 `allow_users`/`allow_chats`/`approval_users`、硬编码渠道密钥、无鉴权飞书 Webhook 或 HTTP 渠道、启用的渠道间重复 `app_id` 或 `bot_id`、HTTP 路由冲突（含与内置 `/healthz` 及子路由的冲突），以及全部渠道均为 `enabled: false` 的提醒。
- **运行环境与用户状态**：当前用户 `./data/users/<user>/env.json` 格式校验、`WEFT_LISTEN` 地址合法性、`WEFT_APPROVAL` 取值、`WEFT_BASH_ENV_PASS` 通配符语法（含全通配 `*` 风险警告）、uidmap 完整性以及 `--isolation strict` 宿主隔离可用性。

---

延伸阅读：[架构与核心设计](./architecture.zh.md) · [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md)
