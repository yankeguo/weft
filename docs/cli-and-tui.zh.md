# CLI、TUI 与 Setup 指南

[English](./cli-and-tui.md) | 简体中文 · [返回 README](../README.zh.md)

## 目录

- [1. CLI 子命令](#1-cli-子命令)
  - [常用参数与环境变量](#常用参数与环境变量)
  - [运行多渠道常驻守护进程（`weft serve`）](#运行多渠道常驻守护进程weft-serve)
  - [管理每用户环境变量（`weft env`）](#管理每用户环境变量weft-env)
  - [常用 CLI 示例](#常用-cli-示例)
- [2. 全屏终端 TUI](#2-全屏终端-tui)
  - [快捷键](#快捷键)
- [3. 交互式斜杠命令](#3-交互式斜杠命令)
  - [对话模式（`weft` / `weft chat`）](#对话模式weft--weft-chat)
  - [IM / 渠道模式（`weft serve`）](#im--渠道模式weft-serve)
  - [配置模式（`weft setup`）](#配置模式weft-setup)
- [4. 引导式 `weft setup` 流程](#4-引导式-weft-setup-流程)

---

## 1. CLI 子命令

所有命令均在 weft 根目录（包含 `./models`、`./agents`、`./skills`、`./mcp_servers` 或 `./channels`）下执行。

| 命令 | 说明 |
| --- | --- |
| `weft [chat] [flags]` | 启动交互式会话（TTY 下为全屏 TUI，管道下自动降级为行交互 REPL）。 |
| `weft run [flags] [prompt]` | 单次非交互执行（支持 stdin 管道、`--image` 图片输入与 `--output text\|json`）。 |
| `weft serve [flags]` | 以多用户常驻模式运行 `./channels/` 中配置的 IM 与 HTTP 渠道（支持 `--listen`、`--channel`、`--isolation`）。 |
| `weft setup` | 在当前目录初始化并进入引导式交互配置模式（不接受命令行参数）。 |
| `weft check`（别名 `doctor`） | 校验 `./models`、`./agents`、`./skills`、`./mcp_servers`、`./channels`、用户 `env.json` 及环境变量引用。 |
| `weft models [list\|show <name>]` | 列出所有模型（`*` 标记默认模型）或查看单个模型详情。 |
| `weft agents [list\|show <name>]` | 列出所有 Agent（`*` 标记默认 Agent）或查看单个 Agent 详情。 |
| `weft skills [list\|show <name>]` | 列出所有 Skill 或查看指定 Skill 的正文与伴随文件。 |
| `weft mcp [list\|show <name>\|tools <name>]`（别名 `mcp-servers`、`mcp_servers`） | 列出 MCP 服务器、查看详情（自动脱敏密钥），或实时握手并列出发现的远端工具（`test`/`inspect` 为 `tools` 别名；支持 `-u` 与 `--isolation`）。 |
| `weft channels [list\|show <name>]`（别名 `channel`） | 列出 `./channels/` 中的渠道配置（显示 `dm/group` 审批与解析后的默认 Agent）或查看详情（密钥脱敏、标注默认拒绝白名单）。 |
| `weft env [list\|status\|set\|unset]` | 查看、设置或删除 `./data/users/<user>/env.json` 中的每用户独立环境变量（`delete`/`rm` 为 `unset` 别名）。 |
| `weft sessions [list\|show <id>\|delete <id>]` | 管理 `./data/users/<user>/sessions/` 下的持久化会话（`--all-users` 查看全部用户；`rm` 为 `delete` 别名）。 |
| `weft version` / `-v` / `--version` | 打印 `weft` 版本号。 |
| `weft help [subcommand]` / `-h` / `--help` | 打印总帮助或指定子命令帮助（等价于 `weft <subcommand> --help`）。 |

### 常用参数与环境变量

`-u`/`--user`、`--isolation`、`--stdin` 等标志既可写在子命令动作词之前，也可写在之后（例如 `weft env set -u alice TOKEN --stdin` 与 `weft -u alice env set TOKEN --stdin` 均受支持）。

| 参数 | 环境变量 | 说明 |
| --- | --- | --- |
| `-u, --user <name>` | `WEFT_USER` | 用户标识，用于隔离工作区、`env.json` 与会话（默认 `cli`）；也支持写在子命令前（如 `weft -u alice sessions`）。 |
| `-a, --agent <name>` | — | 指定 `./agents/` 中的 Agent（默认选择标记 `default: true` 的 Agent）。 |
| `-s, --session <id\|last>` | — | 按会话 ID 或 `last` / `latest` 恢复已有会话。 |
| `--thinking <effort>` | — | 临时覆盖思考强度（`none\|minimal\|low\|medium\|high\|xhigh\|max`）。 |
| `--approval <mode>` | `WEFT_APPROVAL` | 有副作用工具审批策略：`ask \| auto \| readonly`。 |
| `--isolation <mode>` | `WEFT_ISOLATION` | Linux 多 UID 系统级隔离模式：`auto`（默认，Linux UID 0 下自动开启）\| `strict`（不可用时快速失败）\| `off`；也支持写在子命令前。（`os.OpenRoot` 工作区监禁与 `bash` 环境变量白名单始终生效。） |
| `--listen <addr>` | `WEFT_LISTEN` | （仅 `weft serve`）Webhook、HTTP/SSE 渠道与 `GET /healthz` 的监听地址（存在 HTTP 路由时默认 `:8080`；显式设置时也会为纯 WebSocket 进程开启 `/healthz` 探针）。 |
| `--channel <name>` | — | （仅 `weft serve`，可重复，自动去重）仅启动 `./channels/` 中的指定渠道；可用于显式启动标记为 `enabled: false` 的渠道。 |
| `--stdin` | — | （仅 `weft env set`）从标准输入读取变量值，避免凭据进入 Shell 历史记录。 |
| — | `WEFT_BASH_ENV_PASS` | 可选，逗号分隔的环境变量名或通配符模式（如 `GITHUB_TOKEN,JIRA_*`），用于显式放行特定外部服务密钥进入用户 `bash` 命令执行环境（进程环境 > `./.env`；`WEFT_*`、沙箱保留变量与加载器/Shell 注入变量始终禁止透传）。 |
| `-y, --yes` | — | 自动放行所有有副作用工具（等价于 `--approval auto`）。 |
| `--no-tui` | — | （仅 `weft` / `weft chat`）即使在 TTY 终端下也强制使用纯文本行交互 REPL。 |
| `-i, --image <path>` | — | （仅 `weft run`，可重复）附加本地图片文件。 |
| `--output <text\|json>` | — | （仅 `weft run`）输出可读文本或 NDJSON 事件流（`session`、`thinking_delta`、`text_delta`、`tool_start`、`tool_result`、`subagent_start`、`subagent_end`、`usage`、`turn_end`、`error`）。 |
| — | `NO_COLOR` | 非空时禁用非 TUI CLI 输出中的 ANSI 颜色（同时遵循 `TERM=dumb`）。 |

### 运行多渠道常驻守护进程（`weft serve`）

`weft serve` 在单个多用户守护进程中并行启动 `./channels/` 中所有已启用渠道（或仅启动通过 `--channel <name>` 指定的渠道）：

```bash
# 启动前先校验全部配置与凭据
weft check

# 启动所有已启用渠道（若包含 HTTP 或 Webhook 渠道，自动监听 :8080）
weft serve

# 即便只运行纯 WebSocket 渠道（飞书长连接 / 企微智能机器人），也可显式开启 :8080 暴露 /healthz 探针
weft serve --listen :8080

# 按实例拆分渠道，或显式启动标记为 enabled: false 的渠道
weft serve --channel feishu-eng --channel wecom-ops --isolation strict
```

运维要点：
- **启动摘要与警告提示**：启动时先执行配置校验（存在 `error` 时拒绝启动），将 `weft check` 的非致命 `warning` 打印到日志，并输出当前隔离状态、HTTP 监听地址（含 `/healthz`）以及每个渠道的类型、解析后的 `agent/model`、`dm/group` 审批策略与连接目标摘要。
- **状态持久化与损坏自愈**：每个渠道的有界状态均落在 `./data/channels/<channel-name>/`（`0700 root:root`）：`threads.json`（上限 10,000 条映射）、`dedup.json`（15 分钟 TTL，上限 4,096 条消息 ID）与 `approvals.json`（上限 10,000 个会话）。若磁盘上某个 JSON 状态文件意外损坏，`weft serve` 会自动将其隔离重命名为 `<file>.corrupt-<timestamp>` 并打印警告后干净恢复，避免进程卡死。
- **优雅停机**：收到 `SIGINT`（`Ctrl+C`）或 `SIGTERM` 后，停止接收新请求、等待进行中的回合优雅收尾（HTTP 服务关闭超时 10 秒）、关闭渠道驱动并清理 MCP 子进程。如遇阻塞，再按一次 `Ctrl+C` 可立即强制退出。
- **配置变更生效方式**：`weft serve` **不会**自动热重载磁盘上的配置文件；修改 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 或 `./channels/` 后请重启进程或容器。
- **IM 单连接约束**：企业微信智能机器人对同一 `bot_id` 仅允许一条活跃 WebSocket 长连接；请避免多个副本同时连接同一 `bot_id`，或使用 `--channel` 将不同渠道拆分到不同实例。

### 管理每用户环境变量（`weft env`）

`weft env` 用于管理 `./data/users/<user>/env.json`（`0600 root:root`）中的每用户环境变量，供声明了 `user_env:` 的 Skill 与 MCP 服务器使用（详见[配置参考手册：`user_env`](./configuration.zh.md#5-每用户独立环境变量user_env)）：

```bash
# 查看已声明的 user_env 规格、获取提示及当前脱敏状态
weft env list
weft env status -u alice

# 在 TTY 下通过隐藏输入安全录入密钥（推荐，绝不进入 Shell 历史）
weft env set GITHUB_PAT
weft env set -u alice UPLOAD_TOKEN

# 通过管道 / --stdin 录入（适合脚本、密码管理器与 CI）
printf '%s' "$MY_TOKEN" | weft env set UPLOAD_TOKEN --stdin
op read "op://Private/GitHub/pat" | weft env set -u alice GITHUB_PAT

# 行内赋值（支持 KEY VALUE 或 KEY=VALUE，适合非敏感偏好配置）
weft env set UPLOAD_REGION ap-east-1
weft env set UPLOAD_REGION=us-east-1

# 删除变量（别名：delete、rm）
weft env unset UPLOAD_TOKEN
weft env rm -u alice GITHUB_PAT
```

安全与体验细节：
- **隐藏输入与标准输入**：在 TTY 中省略 `VALUE` 时会自动开启无回显密钥输入提示；通过管道或 `--stdin` 传入时同样不会留存在 Shell 命令历史中。
- **拼写防呆提示**：若设置的变量名未在任何 Skill 或 MCP 服务器的 `user_env` 中声明，`weft env set` 仍会保存该变量（供用户 `bash` 命令使用），但会向 `stderr` 输出一条非致命提示，便于及时发现键名拼写错误。
- **杜绝错误回显泄漏**：键名校验失败时绝不原样回显用户输入，避免用户误把密钥贴在键名位置时在终端暴露。
- **常驻进程自动生效**：通过 `weft env set` / `unset` 修改后的变量会在用户在 `weft serve` 或 `weft chat` 的下一轮对话中自动生效（MCP 连接管理器通过环境指纹自动检测并刷新连接）。

### 常用 CLI 示例

```bash
# 使用指定 Agent 启动交互式 TUI
weft --agent reviewer

# 恢复最近一次会话并开启高强度思考
weft -s last --thinking high

# 管道输入 / 多模态图片 / NDJSON 输出
git diff | weft run -a reviewer --output json "审查这些改动"
weft run -i ./mockup.png "检查页面间距与对齐问题"

# 模拟第三方渠道用户隔离运行与资源检查
weft run --user feishu_ou_123 -y "在我的 workspace 里创建 summary.md"
weft mcp tools github -u alice
weft channels show feishu
weft sessions --all-users
```

---

## 2. 全屏终端 TUI

当标准输入与标准输出均为交互式 TTY（且未指定 `--no-tui`）时，`weft`（`chat`）与 `weft setup` 均会启动共享的 Bubble Tea 全屏终端界面：

- **自适应深/浅色主题**：先从环境（`COLORFGBG`）推断初始极性并自动响应终端背景色事件，同步适配 Glamour Markdown（标题、表格、列表、引用与 Chroma 语法高亮代码块）以及输入框配色，流式输出实时缓存无闪烁。
- **单行顶部状态栏**：展示模式徽章（`CHAT` 或橙色 `⚠ SETUP MODE`）、当前 Agent 与绑定模型、能力标签（`vision`、`think:<effort>`）、当前用户/配置标识以及**实时累加的 Token 用量**（`↑in ↓out`），窄屏下自动渐进裁剪不折行。
- **可滚动对话视口**：支持鼠标滚轮与键盘滚动、智能贴底、滚动百分比以及向上回看时的 `↓ New output (End)` 新输出提醒。
- **可折叠思考块与工具计时卡片**：思考块默认折叠并显示字数与耗时（`Ctrl+T` 随时展开/收起）；工具与子智能体执行期间显示动画 Spinner 与实时耗时。
- **内联审批卡片**：有副作用工具触发内联确认卡片，对 `edit_file` 差异预览进行均衡的红/绿着色、支持 `e` 展开/收起长详情，对 `bash` 高危命令使用醒目红色边框并要求显式按 `y` 确认（防止误敲回车），同时支持审批期间用 `↑`/`↓`/`PgUp`/`PgDn` 滚动回看上下文。
- **命令与参数双补全浮层**：输入 `/` 弹出可滚动 8 行命令菜单；输入 `/agent `、`/thinking `、`/skill `、`/set `（自动提示已声明与已设置的 `user_env` 键名）、`/unset `（提示当前已设置的键名）、`/resume ` 或 `/image ` 时自动弹出对应参数候选。在 `/set` 候选中按 `Tab` 或 `Enter` 会补全键名并附带尾随空格以便立即输入变量值，不会误提交不完整的 `/set KEY`。
- **密钥历史脱敏**：无论使用空格还是制表符分隔，所有 `/set` 命令均不会写入 `./data/users/<user>/.history`，且 TUI 系统卡片标题自动脱敏为 `/set`，防止密钥残留在磁盘或界面标题栏中。

### 快捷键

| 快捷键 | 功能 |
| --- | --- |
| `Enter` | 发送消息（或在补全浮层打开时补全/执行选中项；`/set <KEY>` 补全后自动追加空格） |
| `Shift+Enter` / `Ctrl+J` / `Alt+Enter` | 多行输入换行（输入框随行数与软换行自动增高，最高显示 6 行，总行数不限） |
| `Tab` | 补全当前高亮的斜杠命令或参数 |
| `↑` / `↓` | 在补全浮层上下选择、在首/末行浏览输入历史，或在生成/审批期间滚动对话 |
| `Ctrl+T` | 展开 / 收起思考块 |
| `PgUp` / `PgDn` / 鼠标滚轮 | 滚动对话视口（审批卡片打开时同样可用） |
| `Ctrl+U` | 输入框为空时向上半页滚动（输入文本时删除至行首） |
| `Home` / `End` | 跳至对话顶部 / 底部（输入框为空时生效） |
| `Ctrl+L` | 跳至底部并重绘布局 |
| `Esc` / `Ctrl+C` | 中断当前生成回合、关闭浮层、清空草稿，或连按两次 `Ctrl+C` 退出 |
| `Ctrl+D` | 空闲且输入为空时退出（生成或审批期间向下半页滚动） |

**内联审批卡片快捷键**：`y` 放行一次（非 `bash` 工具也支持 `Enter`；`bash` 需显式按 `y`）· `a` 本会话始终放行该工具 · `n` / `Esc` 拒绝 · `e` 展开/收起详情 · `↑`/`↓`/`PgUp`/`PgDn`/`Ctrl+U`/`Ctrl+D` 滚动查看上下文。

---

## 3. 交互式斜杠命令

### 对话模式（`weft` / `weft chat`）

| 命令 | 说明 |
| --- | --- |
| `/agent [name]` | 查看当前 Agent 与绑定模型详情，或切换至指定 Agent。 |
| `/thinking [effort]` | 查看或动态调整思考强度（`none\|minimal\|low\|medium\|high\|xhigh\|max`）。 |
| `/skills` | 列出当前 Agent 可用的全部 Skill。 |
| `/skill <name> [prompt]` | 加载指定 Skill，并可选立即附带提示词发起回合。 |
| `/tools` | 列出当前 Agent 可用的内置工具与已连接的 MCP 工具。 |
| `/mcp` | 列出已配置的 MCP 服务器及其在当前 Agent 下的实时状态（`connected (N tools)`、`idle`、`disabled`、`unbound`、`tools off`、`disconnected` 或 `missing user_env: <keys>`）。 |
| `/env` | 列出当前 Agent 关联 Skill/MCP 声明的 `user_env`（含获取提示与状态）及已设置的每用户环境变量（默认脱敏；`secret: false` 显示明文）。 |
| `/set <KEY> [VALUE]` | 保存当前用户的个人环境变量（支持 `/set KEY VALUE`、`/set KEY=VALUE`，在 `--no-tui` TTY 下省略 `VALUE` 会开启隐藏输入）；不写入 `session.jsonl` 与 `.history`，并立即刷新 MCP 连接缓存。 |
| `/unset <KEY>` | 删除已保存的个人环境变量，并刷新当前用户的 MCP 连接缓存。 |
| `/image <path> [prompt] \| clear` | 附加本地图片（附带提示词则立即发送，否则暂存供下一条消息携带），或 `clear` 清空暂存图片。 |
| `/reload` | 从启动根目录热重载 `./models`、`./agents`、`./skills`、`./mcp_servers`、`./channels` 与 `./.env`。 |
| `/user` | 查看根目录、当前用户、工作区路径、会话目录与图片资产数。 |
| `/whoami`（`/id`） | 查看当前用户 ID（若 `user.yaml` 中记录了渠道与外部 ID 也会一并显示）。 |
| `/sessions` | 列出当前用户已保存的会话。 |
| `/resume <id\|last>` | 恢复并切换至已有会话（同步还原历史记录与绑定 Agent，并关闭旧会话的会话级 MCP 连接）。 |
| `/new` / `/clear` | 清空暂存图片、关闭会话级 MCP 连接并开启全新会话。 |
| `/usage` | 查看当前会话累计 Token 用量（`in`、`out`、`thinking`、`cache_read`、`cache_write`）。 |
| `/prompt` | 查看当前完整装配后的 System Prompt（包含活跃 MCP 说明及 `UnavailableMCP` `user_env` 配置指引）。 |
| `/help`（`/h`） | 查看命令清单与快捷键说明。 |
| `/exit`（`/quit`、`/q`） | 退出 `weft`。 |

### IM / 渠道模式（`weft serve`）

在飞书、企业微信、钉钉与 HTTP 渠道的对话中，用户可直接发送以下斜杠命令（均在进入 LLM 之前拦截，确保凭据绝不进入 `session.jsonl` 或上游模型）：

| 命令 | 说明 |
| --- | --- |
| `/new`（`/reset`、`/clear`） | 为当前线程开启全新会话，关闭会话级 MCP 连接并清除该会话的粘性审批记忆。 |
| `/stop`（`/cancel`） | 立即中断当前线程正在进行的回复（无需等待线程锁排队）并取消挂起的审批卡片。 |
| `/env` | 列出当前工作区关联 Skill/MCP 声明的 `user_env`（含提示与状态）及已配置的变量（脱敏显示）。 |
| `/set <KEY> <VALUE>`（或 `/set <KEY>=<VALUE>`） | 保存环境变量至 `./data/users/<user>/env.json` 并立即刷新缓存的 MCP 连接。 |
| `/unset <KEY>` | 删除已保存的环境变量并刷新缓存的 MCP 连接。 |
| `/agent` | 查看当前渠道绑定的 Agent 与模型（只读；渠道与 Agent 为 1:1 强绑定）。 |
| `/status` | 查看渠道名称/类型、用户标识、当前会话 ID 与消息数、绑定 Agent/模型、生效审批策略与 Token 用量。 |
| `/whoami`（`/id`） | 查看当前发送者用户 ID（如飞书 `open_id`、企微 `userid`、钉钉 `userId` 或 HTTP `user`）、工作区用户、渠道与会话 `chat_id`，便于填写 `approval_users`、`allow_users` 与 `allow_chats`。 |
| `/help` | 查看渠道可用斜杠命令说明。 |

> **安全提醒 —— 群聊与 `/set`**：群聊会映射到共享工作区（`<channel>_chat_<chat_id>`）。请**切勿在群聊中使用 `/set` 提交个人令牌**（消息既会被群成员看到，也会写入群共享工作区）；个人凭据请务必在机器人**单聊（私聊）**中配置，如在群内误发请立即撤回。

### 配置模式（`weft setup`）

| 命令 | 说明 |
| --- | --- |
| `/fix [note]` | 将当前 `weft check` 发现的全部问题（可附带补充要求）注入对话上下文，交由助手协助修复。 |
| `/check` | 重新校验 `./models`、`./agents`、`./skills`、`./mcp_servers`、`./channels` 与环境变量（在 TUI 中渲染结构化诊断卡片）。 |
| `/models` | 列出 `./models/` 中已配置的模型（默认模型置顶）。 |
| `/agents` | 列出 `./agents/` 中已配置的 Agent。 |
| `/skills` | 列出 `./skills/` 中已配置的 Skill。 |
| `/mcp` | 列出 `./mcp_servers/` 中已配置的 MCP 服务器。 |
| `/channels` | 列出 `./channels/` 中已配置的渠道。 |
| `/clear` | 清空当前 Setup 内存对话历史。 |
| `/usage` | 查看本次 Setup 会话的累计 Token 用量。 |
| `/help`（`/h`） | 查看 Setup 命令与快捷键。 |
| `/exit`（`/quit`、`/q`） | 退出配置模式。 |

---

## 4. 引导式 `weft setup` 流程

在空目录或已有 weft 根目录直接执行 `weft setup`，会依次完成以下 4 个阶段：

1. **目录引导初始化**：确保 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 与 `./channels/` 五个目录全部存在；当五者均为空时，自动生成 `.gitignore`、`.dockerignore`（忽略 `.git`、`.gitignore`、`.env`、`data/` 等）、multi-stage `Dockerfile` 示例（复制全部 5 个配置目录，并附带注释好的 `WEFT_ISOLATION=strict`、`WEFT_BASH_ENV_PASS` 与 `WEFT_LISTEN=:8080` / `CMD ["serve"]` 模板）以及默认 `./agents/default.md`（保留 `./models/`、`./skills/`、`./mcp_servers/` 与 `./channels/` 为空，且绝不覆盖已有文件）。
2. **统一模型选择器与 `models.dev` 向导**：
   - 列出已有模型并将 `default: true` 模型置顶（缺失密钥的模型会标注 `⚠ unset key`），底部常驻 `+ Configure a new model (models.dev wizard)` 入口。
   - 进入向导后实时拉取 `models.dev` 模型目录（拉取失败时自动降级为构建期内嵌的离线快照；若未内嵌则降级为 Custom / Manual 手动配置），支持模糊检索服务商与模型、调整协议/URL/默认标记/视觉/思考强度并在保存前实时预览生成的 Markdown 文件。在最后的 API Key 步骤，若所选服务商在 `models.dev` 中声明的环境变量已在进程环境或 `./.env` 中就绪，向导会直接提示来源与脱敏预览并聚焦保存按钮，不再展示空白密钥输入框要求重复填写（对 `./.env` 中的已有密钥可按 `r` 显式替换）；若尚未配置，则提示录入可选 API Key（以 `0600` 权限原子写入 `./.env`，绝不写入 `.md`）。
   - 官方容器镜像在构建期通过 `go generate ./internal/modelsdev` 自动内嵌一份压缩后的 `models.dev` 快照（该快照文件已加入 `.gitignore`，不会提交到代码仓库）。
3. **启动前自动诊断**：进入 Setup 对话前自动扫描配置问题，若有错误或警告立即展示诊断卡片。
4. **隔离式 Setup TUI**：以醒目的橙色外框与 `⚠ SETUP MODE` 标识直接在 weft 根目录运行，仅加载内置 `weft-setup-guide` 规范 Skill 与 `search_models_dev` 检索工具（不加载用户工作区 Skill、不启用 `delegate_agent`，也不在 `./data/users/` 下创建持久化会话）。

---

延伸阅读：[架构与核心设计](./architecture.zh.md) · [配置参考手册](./configuration.zh.md)
