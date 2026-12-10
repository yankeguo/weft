# CLI、TUI 与 Setup 指南

[English](./cli-and-tui.md) | 简体中文 · [返回 README](../README.zh.md)

---

## 1. CLI 子命令

所有命令均在 weft 根目录（包含 `./models`、`./agents`、`./skills`、`./mcp_servers` 或 `./channels`）下执行。

| 命令 | 说明 |
| --- | --- |
| `weft [chat] [flags]` | 启动交互式会话（TTY 下为全屏 TUI，管道下自动降级为行交互 REPL）。 |
| `weft run [flags] [prompt]` | 单次非交互执行（支持 stdin 管道、`--image` 图片输入与 `--output json`）。 |
| `weft serve [flags]` | 以多用户常驻模式运行 `./channels/` 中配置的 IM 与 HTTP 渠道（支持 `--listen`、`--channel`、`--isolation`）。 |
| `weft setup` | 在当前目录初始化并进入引导式交互配置模式（不接受命令行参数）。 |
| `weft check`（别名 `doctor`） | 校验 `./models`、`./agents`、`./skills`、`./mcp_servers`、`./channels` 及环境变量引用。 |
| `weft models [show <name>]` | 列出所有模型（`*` 标记默认模型）或查看单个模型详情。 |
| `weft agents [show <name>]` | 列出所有 Agent（`*` 标记默认 Agent）或查看单个 Agent 详情。 |
| `weft skills [show <name>]` | 列出所有 Skill 或查看指定 Skill 的正文与伴随文件。 |
| `weft mcp [list\|show <name>\|tools <name>]` | 列出 `./mcp_servers/` 中的 MCP 服务器、查看详情（自动脱敏密钥），或实时握手并列出发现的远端工具（`test` 为 `tools` 别名）。 |
| `weft channels [list\|show <name>]` | 列出 `./channels/` 中的渠道配置或查看详情（自动脱敏密钥）。 |
| `weft env [list\|set\|unset]` | 查看、设置或删除 `./data/users/<user>/env.json` 中的每用户独立环境变量（供 Skill 与 MCP 复用）。 |
| `weft sessions [list\|show <id>\|delete <id>]` | 管理 `./data/users/<user>/sessions/` 下的持久化会话（`--all-users` 查看全部用户；`rm` 为 `delete` 别名）。 |
| `weft version` / `-v` / `--version` | 打印 `weft` 版本号。 |
| `weft help` / `-h` / `--help` | 打印帮助信息（任意子命令后加 `--help` 可查看对应说明）。 |

### 常用参数与环境变量

| 参数 | 环境变量 | 说明 |
| --- | --- | --- |
| `-u, --user <name>` | `WEFT_USER` | 用户标识，用于隔离工作区与会话（默认 `cli`）；也支持写在子命令前（如 `weft -u alice sessions`）。 |
| `-a, --agent <name>` | — | 指定 `./agents/` 中的 Agent（默认选择标记 `default: true` 的 Agent）。 |
| `-s, --session <id\|last>` | — | 按会话 ID 或 `last` / `latest` 恢复已有会话。 |
| `--thinking <effort>` | — | 临时覆盖思考强度（`none\|minimal\|low\|medium\|high\|xhigh\|max`）。 |
| `--approval <mode>` | `WEFT_APPROVAL` | 有副作用工具审批策略：`ask \| auto \| readonly`。 |
| `--isolation <mode>` | `WEFT_ISOLATION` | Linux 多 UID 系统级隔离模式：`auto`（默认，Linux UID 0 下自动开启）\| `strict`（不可用时快速失败）\| `off`；也支持写在子命令前。（`os.OpenRoot` 工作区监禁与 `bash` 环境变量白名单始终生效。） |
| `--listen <addr>` | `WEFT_LISTEN` | （仅 `weft serve`）Webhook 与 HTTP/SSE 渠道的监听地址（存在 HTTP 路由时默认 `:8080`）。 |
| `--channel <name>` | — | （仅 `weft serve`，可重复）仅启动 `./channels/` 中的指定渠道。 |
| — | `WEFT_BASH_ENV_PASS` | 可选，逗号分隔的环境变量名或通配符模式（如 `GITHUB_TOKEN,JIRA_*`），用于显式放行特定外部服务密钥进入用户 `bash` 命令执行环境（优先读进程环境变量，回退读 `./.env`；`WEFT_*`、沙箱保留变量与加载器/Shell 注入变量始终禁止透传），适合 Skill 脚本访问外部服务。 |
| `-y, --yes` | — | 自动放行所有有副作用工具（等价于 `--approval auto`）。 |
| `--no-tui` | — | （仅 `weft` / `weft chat`）即使在 TTY 终端下也强制使用纯文本行交互 REPL。 |
| `-i, --image <path>` | — | （仅 `weft run`）附加本地图片文件，可重复传入多次。 |
| `--output <text\|json>` | — | （仅 `weft run`）输出可读文本或 NDJSON 事件流（`session`、`thinking_delta`、`text_delta`、`tool_start`、`tool_result`、`subagent_start`、`subagent_end`、`usage`、`turn_end`、`error`）。 |
| — | `NO_COLOR` | 非空时禁用非 TUI CLI 输出中的 ANSI 颜色（同时遵循 `TERM=dumb`）。 |

### 常用示例

```bash
# 使用指定 Agent 启动交互式 TUI
weft --agent reviewer

# 恢复最近一次会话并开启高强度思考
weft -s last --thinking high

# 管道输入 / 多模态图片 / NDJSON 输出
git diff | weft run -a reviewer --output json "审查这些改动"
weft run -i ./mockup.png "检查页面间距与对齐问题"

# 模拟第三方渠道用户隔离运行
weft run --user feishu_ou_123 -y "在我的 workspace 里创建 summary.md"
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
- **命令与参数双补全浮层**：输入 `/` 弹出可滚动 8 行命令菜单；输入 `/agent `、`/thinking `、`/skill `、`/resume ` 或 `/image ` 时自动弹出对应参数候选。

### 快捷键

| 快捷键 | 功能 |
| --- | --- |
| `Enter` | 发送消息（或在补全浮层打开时补全/执行选中项） |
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
| `/mcp` | 列出已配置的 MCP 服务器及其在当前 Agent 下的实时连接状态（`connected`、`idle`、`disabled`、`not allowed`）与工具数。 |
| `/env` | 列出当前 Agent 关联 Skill/MCP 声明的 `user_env`（含获取提示与状态）及已设置的每用户环境变量（脱敏显示）。 |
| `/set <KEY> <VALUE>` | 保存当前用户的个人环境变量（亦支持 `/set KEY=VALUE`）；不写入 `session.jsonl` 与 TUI 输入历史。 |
| `/unset <KEY>` | 删除已保存的个人环境变量，并刷新当前用户的 MCP 连接缓存。 |
| `/image <path> [prompt] \| clear` | 附加本地图片（附带提示词则立即发送，否则暂存供下一条消息携带），或 `clear` 清空暂存图片。 |
| `/reload` | 从启动根目录热重载 `./models`、`./agents`、`./skills`、`./mcp_servers` 与 `./.env`。 |
| `/user` | 查看根目录、当前用户、工作区路径、会话目录与图片资产数。 |
| `/sessions` | 列出当前用户已保存的会话。 |
| `/resume <id\|last>` | 恢复并切换至已有会话（同步还原历史记录与绑定 Agent）。 |
| `/new` / `/clear` | 清空暂存图片并开启全新会话。 |
| `/usage` | 查看当前会话累计 Token 用量（`in`、`out`、`thinking`、`cache_read`、`cache_write`）。 |
| `/prompt` | 查看当前完整装配后的 System Prompt。 |
| `/help` | 查看命令清单与快捷键说明。 |
| `/exit`（`/quit`、`/q`） | 退出 `weft`。 |

### 配置模式（`weft setup`）

| 命令 | 说明 |
| --- | --- |
| `/fix [note]` | 将当前 `weft check` 发现的全部问题（可附带补充要求）注入对话上下文，交由助手协助修复。 |
| `/check` | 重新校验 `./models`、`./agents`、`./skills`、`./mcp_servers` 与环境变量（在 TUI 中渲染结构化诊断卡片）。 |
| `/models` | 列出 `./models/` 中已配置的模型（默认模型置顶）。 |
| `/agents` | 列出 `./agents/` 中已配置的 Agent。 |
| `/skills` | 列出 `./skills/` 中已配置的 Skill。 |
| `/mcp` | 列出 `./mcp_servers/` 中已配置的 MCP 服务器。 |
| `/clear` | 清空当前 Setup 内存对话历史。 |
| `/usage` | 查看本次 Setup 会话的累计 Token 用量。 |
| `/help` | 查看 Setup 命令与快捷键。 |
| `/exit`（`/quit`、`/q`） | 退出配置模式。 |

---

## 4. 引导式 `weft setup` 流程

在空目录或已有 weft 根目录直接执行 `weft setup`，会依次完成以下 4 个阶段：

1. **目录引导初始化**：确保 `./models/`、`./agents/`、`./skills/`、`./mcp_servers/` 存在；当四者均为空时，自动生成 `.gitignore`、`.dockerignore`（忽略 `.git`、`.gitignore`、`.env`、`data/` 等）、multi-stage `Dockerfile` 示例与默认 `./agents/default.md`（保留 `./models/`、`./skills/`、`./mcp_servers/` 为空，且绝不覆盖已有文件）。
2. **统一模型选择器与 `models.dev` 向导**：
   - 列出已有模型并将 `default: true` 模型置顶（缺失密钥的模型会标注 `⚠ unset key`），底部常驻 `+ Configure a new model (models.dev wizard)` 入口。
   - 进入向导后实时拉取 `models.dev` 模型目录（拉取失败时自动降级为构建期内嵌的离线快照；若未内嵌则降级为 Custom / Manual 手动配置），支持模糊检索服务商与模型、调整协议/URL/默认标记/视觉/思考强度并在保存前实时预览生成的 Markdown 文件。在最后的 API Key 步骤，若所选服务商在 `models.dev` 中声明的环境变量已在进程环境或 `./.env` 中就绪，向导会直接提示来源与脱敏预览并聚焦保存按钮，不再展示空白密钥输入框要求重复填写（对 `./.env` 中的已有密钥可按 `r` 显式替换）；若尚未配置，则提示录入可选 API Key（以 `0600` 权限原子写入 `./.env`，绝不写入 `.md`）。
   - 官方容器镜像在构建期通过 `go generate ./internal/modelsdev` 自动内嵌一份压缩后的 `models.dev` 快照（该快照文件已加入 `.gitignore`，不会提交到代码仓库）。
3. **启动前自动诊断**：进入 Setup 对话前自动扫描配置问题，若有错误或警告立即展示诊断卡片。
4. **隔离式 Setup TUI**：以醒目的橙色外框与 `⚠ SETUP MODE` 标识直接在 weft 根目录运行，仅加载内置 `weft-setup-guide` 规范 Skill 与 `search_models_dev` 检索工具（不加载用户工作区 Skill、不启用 `delegate_agent`，也不在 `./data/users/` 下创建持久化会话）。

---

延伸阅读：[架构与核心设计](./architecture.zh.md) · [配置参考手册](./configuration.zh.md)
