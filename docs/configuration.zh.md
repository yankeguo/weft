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
tools:                           # 可选工具白名单；省略或 ["*"] 表示允许全部工具（支持如 mcp__github__* 通配符）
  - "*"
disallowed_tools: []             # 可选工具黑名单（在 tools 之后生效，支持通配符）
skills:                          # 可选 Skill 白名单；省略或 ["*"] 表示可见全部 Skill
  - "*"
mcp_servers:                     # 可选 MCP 服务器白名单；省略或 ["*"] 表示连接全部已启用服务器；[] 表示禁用全部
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
- **工具名与通配符**（可用于 `tools` / `disallowed_tools`）：内置工具 `read_file`、`write_file`、`edit_file`、`glob`、`grep`、`bash`、`load_skill`、`delegate_agent`、`*`，以及匹配 MCP 工具（`mcp__<server>__<tool>`，如 `mcp__github__*`）与渠道工具（`channel__*`，如 `channel__send_file`、`channel__feishu_*`）的通配符。
- **`disallowed_tools`** 优先级始终高于 `tools`。
- **`mcp_servers`**：省略该字段或设为 `["*"]` 时自动连接 `./mcp_servers/` 中所有已启用的服务器；显式设为 `mcp_servers: []` 时该 Agent 不连接任何 MCP 服务器。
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

启动时仅将 `name`、`description`、路径及声明的 `user_env` 变量名注入 `<available_skills>`；当任务匹配时，Agent 通过 `load_skill(name)` 按需加载完整 `SKILL.md` 正文、伴随文件清单以及每个 `user_env` 变量的 `[SET]` / `[NOT SET]` 状态（绝不暴露密钥明文）。

### Skill 级每用户独立环境变量（`user_env`）

当 Skill 需要每位用户使用自己的外部服务凭据时，可在 `SKILL.md` 的 Front Matter 中声明 `user_env`（支持简写 `KEY: "提示语"`、详细对象 `{hint, required, secret}` 或列表形式）：

```markdown
---
name: upload-file
description: 上传本地文件至内部文件服务并返回分享链接
user_env:
  UPLOAD_TOKEN: 请前往内部网站 https://upload-manager.example.com/access_keys 获取个人令牌
---
使用如下命令上传文件：
`curl -H "X-API-Key: $UPLOAD_TOKEN" -F "file=@<path>" https://upload.example.com/api/upload`
```

- 若当前用户尚未配置 `UPLOAD_TOKEN`，`load_skill` 会将该变量的 `hint` 返回给 Agent，引导用户先执行 `/set UPLOAD_TOKEN <你的令牌>`；
- `/set` 会在进入 LLM 之前被拦截（绝不写入 `session.jsonl` 也不发送给模型），按用户持久化保存在 `./data/users/<user>/env.json`（`0600 root:root`），并自动追加到该用户的 `bash` 沙箱环境中（沙箱保留变量 `PATH`/`HOME` 等、`LD_*`/`DYLD_*`/`BASH_ENV` 与 `WEFT_*` 始终禁止覆盖）。

---

## 4. MCP 服务器定义（`./mcp_servers/<name>.md`）

`./mcp_servers/` 下去掉 `.md` 后缀的相对路径即服务器名称（支持子目录分组，例如 `./mcp_servers/corp/jira.md`）。每个文件通过 YAML Front Matter 定义传输协议与工具过滤规则，Markdown 正文可选填，激活时会自动注入系统提示词的 `<mcp_servers>` 段落中。

原生零第三方依赖支持三种 MCP 传输协议：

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
env:                             # 可选显式环境变量（支持 ${VAR}，按进程环境 > ./.env 解析）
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

### 示例 3：`streamable-http`（现代 Streamable HTTP，2025-03-26 / 2025-06-18）

```markdown
---
transport: streamable-http
description: GitHub MCP 服务
url: https://api.githubcopilot.com/mcp/
headers:
  Authorization: Bearer ${GITHUB_MCP_TOKEN}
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
  - `always`：该服务器所有工具均视为有副作用（`ask` 模式弹窗确认，`readonly` 模式拦截）。
  - `never`：该服务器所有工具均视为只读免审批。
- **连接作用域（`scope`）**：
  - `user`（默认）：在当前进程内按 `(server, user, workspace)` 缓存复用连接，跨会话免冷启动（适合无状态 MCP 服务器）。
  - `session`：按 `(server, user, session)` 严格隔离连接，在 `/new`、`/clear` 或 `/resume` 切换会话时自动关闭旧会话的 MCP 连接（适合浏览器自动化、内存 REPL 等有状态 MCP 服务器）。
- **每用户独立凭据（`user_env`）**：MCP 服务器同样支持在 Front Matter 中声明 `user_env` 与获取提示，并在 `headers`、`env`、`url`、`args` 中使用 `${MY_MCP_TOKEN}` 或 `$MY_MCP_TOKEN` 占位（例如 `Authorization: "Bearer $MY_MCP_TOKEN"`；`stdio` 模式还会自动将本服务器声明的 `user_env` 注入其子进程环境，且绝不泄露其他 Skill 的无关用户密钥）。当用户尚未设置某项必填 `user_env` 时，`weft` 会优雅跳过该 MCP 连接（不中断对话），并向 Agent 注入提示引导用户执行 `/set <KEY> <VALUE>`；用户执行 `/set` 或 `/unset` 后会自动失效该用户的旧连接并在下一轮按新凭据重连。
- **Linux 多 UID 隔离**：在容器模式下，`stdio` MCP 子进程自动继承当前用户的非 root UID/GID、清洗后的基础环境（仅叠加配置中显式声明的 `env:` 与本服务器声明的 `user_env:`）以及用户独立 `workspace/` 工作目录，且 `./mcp_servers/` 目录会被加固为 `0700 root:root`。
- **连通性测试**：使用 `weft mcp tools <name>` 可发起实时握手并列出过滤后的远端工具清单。

---

## 5. 渠道定义（`./channels/<name>.md`）

`./channels/` 下去掉 `.md` 后缀的相对路径即渠道名称（支持子目录分组）。每个渠道**强绑定单个 Agent**（通过 `agent:` 指定，省略时绑定默认 Agent），同时支持在同一个 `weft serve` 进程中并行运行任意多个同类型或跨类型渠道实例（例如 `./channels/feishu-1.md → agent1`、`./channels/feishu-2.md → agent2`、`./channels/wecom-1.md → agent3`）。

每个渠道的运行时持久化状态（`threads.json` 线程会话映射、`dedup.json` 消息去重记录、`approvals.json` 会话级工具审批记忆）统一落在 `./data/channels/<channel-name>/`（`0700 root:root`），容器重启后自动恢复。

### 示例 1：飞书 / Lark（`type: feishu`，WebSocket 长连接）

```markdown
---
type: feishu                     # feishu（别名 lark）
enabled: true
description: 飞书内部办公助手
mode: websocket                  # websocket（默认，免公网域名）| webhook
domain: feishu                   # feishu（默认）| lark | 自定义 http(s)://...
app_id: ${FEISHU_APP_ID}
app_secret: ${FEISHU_APP_SECRET}
agent: assistant                 # 强绑定的单个 Agent（来自 ./agents/，省略时使用默认 Agent）
approval: ask                    # ask（交互审批按钮卡片）| auto | readonly
group_approval: ask              # 可选：群聊独立的审批策略
group_policy: mention            # mention（默认，群聊仅响应@）| all | disabled
session_scope: thread            # thread（默认，群聊按话题隔离）| chat
allow_users: ["*"]
allow_chats: ["*"]
approval_users: []               # 可选群聊审批人白名单（默认仅发起人可点）
streaming: true                  # CardKit v1 流式打字机卡片（无权限时自动降级经典卡片）
---
当前对话位于飞书客户端，请保持回复简洁清晰，优先使用短段落与分点列表。
```

- **动态暴露工具**：`channel__send_file`、`channel__send_image`、`channel__read_history`、`channel__react`、`channel__feishu_send_card`，以及群聊场景下的 `channel__feishu_list_members`。
- **多用户隔离**：私聊映射到 `<channel>_<open_id>`（1 人 1 UID/工作区）；群聊映射到 `<channel>_chat_<chat_id>`（群共享会话与工作区）。

### 示例 2：企业微信智能机器人（`type: wecom`，WebSocket 长连接）

```markdown
---
type: wecom                      # wecom（别名 wxwork / qiwei）
enabled: true
description: 企业微信智能机器人助手
ws_url: wss://openws.work.weixin.qq.com # 可选，默认官方智能机器人长连接地址
bot_id: ${WECOM_BOT_ID}
secret: ${WECOM_BOT_SECRET}
agent: assistant
approval: ask                    # ask（按钮交互型 template_card）| auto | readonly
group_approval: ask              # 可选：群聊独立的审批策略
group_policy: mention            # mention（默认，群聊仅响应@）| all | disabled
allow_users: ["*"]
allow_chats: ["*"]
streaming: true                  # 原生企微智能机器人流式回复（msgtype: stream）
welcome_message: "你好，我是企业微信智能助手，请问有什么可以帮你？" # 可选：enter_chat 欢迎语
---
当前对话位于企业微信客户端，请精炼回答并仅使用企业微信支持的 Markdown 子集。
```

- **动态暴露工具**：`channel__send_file`、`channel__send_image`、`channel__wecom_send_card`（自动省略企微不支持的 `channel__read_history` 与 `channel__react`）。
- **平台说明**：采用出向 WebSocket 长连接（`aibot_subscribe` + 30s 心跳），无需公网域名与 Webhook 回调配置；原生支持单聊与群聊 `@` 提及、流式回复（`aibot_respond_msg`）、入站图片/文件 AES-256-CBC 自动解密、WebSocket 分片媒体上传与 `template_card_event` 审批交互。同一 `bot_id` 同时仅允许保持一条长连接。

### 示例 3：通用 HTTP / SSE 渠道（`type: http`）

```markdown
---
type: http                       # http（别名 sse / api）
enabled: true
description: 通用 HTTP/SSE 渠道入口
path_prefix: /channels/api
auth_token: ${WEFT_HTTP_TOKEN}
agent: default
approval: ask
streaming: true
---
```

- **端点**：`POST <prefix>/turns`（SSE 流式或 JSON）、`POST <prefix>/runs/{run_id}/approvals/{approval_id}`、`DELETE <prefix>/runs/{run_id}`、`POST/GET <prefix>/files`、`POST <prefix>/threads/reset`，以及共享探针 `GET /healthz`。
- **动态暴露工具**：`channel__send_file`、`channel__send_image`（触发 `file_delivered` SSE 事件）。

---

## 6. 环境变量文件（`./.env`）

`./.env` 使用标准 `KEY=VALUE` 格式保存本地开发密钥（支持 `#` 注释、`export KEY=VALUE`、单/双引号以及双引号内的 `\n`/`\r`/`\t` 转义）。

```dotenv
ANTHROPIC_API_KEY=sk-ant-...
OPENAI_API_KEY=sk-...
GEMINI_API_KEY=AIza...
```

- 请务必将 `.env` 加入 `.gitignore`，切勿在 `./models/*.md` 中硬编码明文密钥。
- 进程环境变量优先级始终高于 `./.env`。
- `./.env` 默认仅用于内存配置插值，绝不会泄漏到 `bash` 工具子进程（仅当显式配置 `WEFT_BASH_ENV_PASS` 时才透传匹配的外部服务变量；`WEFT_*`、沙箱保留变量与加载器/Shell 注入变量始终禁止透传）。

---

## 7. 配置校验（`weft check`）

运行 `weft check`（或在 `weft setup` 中输入 `/check`）会自动检查：

- YAML Front Matter 语法、受支持的 `provider` 协议、合法的 HTTP(S) `url`，MCP 的 `transport` / `approval` / `scope` / `command` / `url`，以及渠道的 `type` / `mode` / `approval` / `group_policy` 与 HTTP 路由冲突。
- `./models/*.md`、`./mcp_servers/*.md` 与 `./channels/*.md` 中未设置的 `${VAR}` 环境变量引用及疑似硬编码密钥。
- `timeout` 为正时长、`context_window`/`max_tokens`/`max_turns`/`budget_tokens` 非负、`temperature`/`top_p` 范围合法，以及 Anthropic `max_tokens > budget_tokens`。
- Agent 未指定 `model:` 且缺少 `default: true` 默认模型、多个 `default: true` 声明、`tools`/`disallowed_tools` 通配符语法，以及无效的 `model`、`tools`、`skills`、`mcp_servers`、`subagents` 引用。
- Skill 缺失 `description` 字段或存在重名 Skill。
- `WEFT_BASH_ENV_PASS` 通配符语法、`WEFT_APPROVAL` 取值与 `--isolation strict` 宿主隔离可用性（`weft check`）。

---

延伸阅读：[架构与核心设计](./architecture.zh.md) · [CLI、TUI 与 Setup 指南](./cli-and-tui.zh.md)
