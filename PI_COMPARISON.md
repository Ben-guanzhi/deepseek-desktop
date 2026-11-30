# DeepSeek Desktop vs Pi：差异分析

> 调研日期：2026-11-09（2026-11-11 修订：会话分支 §P26、自动重试 §P27、排队 steering §P28、Skills §P29，均已落地）。Pi 侧事实全部来自其官方仓库与文档（每条附 URL）；
> 本项目侧事实**以当前工作区源码为准**（76 个 Go 文件（39 实现 + 37 测试：根 36+34、`internal/update` 2+2、`cmd/updater-sign` 1+1）/ 410 个测试 /
> 97 个 Wails 绑定方法，
> `go test ./...` 通过），不以文档自述为准。
>
> 配套：[OPENCODE_COMPARISON.md](OPENCODE_COMPARISON.md)（与 OpenCode 的差异）、
> [ROADMAP.md](ROADMAP.md)（转型为 AI Coding Agent 的实施计划）。

---

## 0. 最重要的一句话

**本项目的工具层本来就是 Pi 的移植，但产品形态不是 Pi。**

`README.md` 明确写「内置 coding 工具（移植自 [earendil-works/pi](https://github.com/earendil-works/pi)）」，
`tools.go:17-21` 记录「移植自 earendil-works/pi 的 coding-agent 工具集」，
`edit` 采用 Pi 的精确替换语义（`{path, edits:[{oldText,newText}]}`，每个 `oldText` 必须唯一且不互不重叠，
基于原文匹配，保留 BOM 与 CRLF/LF），工具名 `read/write/edit/bash/ls/grep/find` 与 Pi 的内置集高度重合。

**但两者的差异不在工具，而在「谁掌管一个会话的生命周期」**：

| | 本项目（现状） | Pi |
|---|---|---|
| 形态 | Wails 单进程 GUI（WebView2 + React） | Node/Bun 进程，TUI + 打印/JSON/RPC/SDK 四种接口 |
| 会话存储 | SQLite（`sessions.db`，扁平 messages 表，FTS5） | **JSONL 树**（`id`/`parentId`，可原地分支，`/tree` `/fork` `/clone`） |
| 上下文管理 | **无**（整段 messages 全量重发） | **完整压缩体系**（阈值触发、结构化摘要、`keepRecentTokens`、分支摘要、`context_edit`） |
| 交付物 | 一段对话文本（可带工具调用） | **代码库的实际改动**（工具改文件 + 完整会话树 + 可回滚边界） |
| 扩展 | Go 编译期 Service + DSH 插件市场 | **TS 扩展**（jiti 加载，事件拦截、注册工具/命令/Provider/MCP） |
| 权限 | 逐次 `window.confirm`（60s 超时拒绝） | **无内置权限系统**（README 明示）；靠容器化 + 扩展「permission gates」 |
| 撤销 | 仅会话级 trim / 编辑单条消息 | **无内置 undo**（扩展用例「Git checkpointing」自行实现） |
| 并行 | `streaming atomic.Bool` 全局互斥，一次一轮 | **工具调用默认并行**（`withFileMutationQueue` 做每文件串行化） |

---

## 1. Pi 可核验事实

### 1.1 定位与形态

- README 原文：**「Pi is a minimal, extensible agent harness that you can make your own.」**
  「Adapt Pi to your workflows, not the other way around.」
  「Pi ships with powerful defaults but **skips features like sub-agents and plan mode**.」
  — [README](https://raw.githubusercontent.com/earendil-works/pi/main/README.md)
- 仓库：`earendil-works/pi`，MIT，TypeScript，**120,915 stars / 15,574 forks**（2026-11-09 数据），
  Node.js **22.19+**，npm 包 `@earendil-works/pi-coding-agent`。
  — [repo API](https://api.github.com/repos/earendil-works/pi)
- **7 个包**（monorepo）：`chord`（跨进程对象运行时：契约/文档/存储/链接/热重载插件/HTTP/workers/web+terminal 客户端）、
  `pi-telemetry`、`pi-ai`（统一多 provider LLM API）、`pi-durable`（持久化会话/任务/文档运行时）、
  `pi-agent-core`（agent 运行时 + 工具调用 + 状态）、`pi-coding-agent`（CLI）、`pi-tui`（差分渲染终端 UI）。
  — [README Packages 表](https://raw.githubusercontent.com/earendil-works/pi/main/README.md)
- **四种接口，同一套 agent/session 机制**：交互 TUI、`--print`（一次性）、`--mode json`（JSONL 事件流）、
  `--mode rpc`（stdin JSONL 命令 + stdout 响应/事件）、TypeScript SDK（进程内）。
  — [cli.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/cli.md)、
  [how-pi-works.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/how-pi-works.md)

### 1.2 明确「不做」的（对定位判断最关键）

README 与文档明确或可证的缺失，**这几条直接决定本项目不该盲目对齐**：

| 缺失项 | 证据 |
|---|---|
| **无内置权限系统** | README 原文：「Pi **does not include a built-in permission system** for restricting filesystem, process, network, or credential access. By default, it runs with the permissions of the user and process that launched it.」→ 建议容器化（[README](https://raw.githubusercontent.com/earendil-works/pi/main/README.md)、[security.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/security.md)） |
| **无 sub-agents / plan mode** | README 明示「skips features like sub-agents and plan mode」 |
| **无内置 undo / 快照** | docs 目录中**没有** `undo.md`/`snapshots.md`；扩展用例把「Git checkpointing (stash at each turn, restore on branch)」列为**扩展**场景（[extensions.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/extensions.md)、[docs 目录](https://api.github.com/repos/earendil-works/pi/contents/packages/coding-agent/docs)） |
| **无 diff 评审 UI** | 无 `diff.md`；交付面是 TUI + JSON 事件流 + `/export` HTML/JSONL，不是逐行评论的 diff review |
| **无 LSP** | docs 目录无 `lsp.md`；诊断靠外部命令 |
| **无并行多 agent** | 单 session 单 agent；「parallel」出现在**工具调用**层（`codemode` 的 `Promise.allSettled`、`withFileMutationQueue` 提示「tool calls run in parallel by default」） |

> 这解释了为什么 Pi 的「安全」策略是**容器化**而不是权限规则：
> [containerization.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/containerization.md)
> 给出三种模式（Gondolin 扩展：host 保留 pi 与 provider 凭据、内置工具路由进本地 Linux micro-VM；
> 纯 Docker；OpenShell 策略沙箱）。

### 1.3 工具层（与本项目最直接可比）

内置 8 个工具（`cli.md` 表）：`read`（文本 + 受支持图片）、`bash`、**`powershell`**（Windows 专用）、
`edit`（精确文本替换）、`write`、`grep`、`find`、`ls`。
内置扩展再加两个（默认关）：`codemode`（QuickJS 沙箱里跑 JS 调用其它工具，`Promise.allSettled` 并行、
`tools.<name>(args)`、只有脚本输出进模型）、`tool_search`（搜索未声明工具并为其声明下一次调用）。
**默认启用**：`read`, `bash`, `edit`, `write`。
— [cli.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/cli.md)、
[settings.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/settings.md)

**并发安全的设计细节（值得直接借鉴）**：
自定义工具若改文件必须用 `withFileMutationQueue()` 加入与内置 `edit`/`write` 相同的**每文件队列**，
因为「**tool calls run in parallel by default**」；否则两个工具读到同一旧内容、各自计算、
后写覆盖先写。队列对已存在文件通过 `realpath()` 规范化（符号链接别名共享一个队列），
新文件回退到解析后的绝对路径；必须把**整个 read-modify-write 窗口**入队。
— [extensions.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/extensions.md)

工具参数校验：JSON Schema，用 `@earendil-works/pi-schema`；校验前**宽松强制转换**（数字字符串→数字、
`"true"`→`true`、单值→单元素数组、可选属性中的 `null` 丢弃）；TypeBox 的 `Refine`/`BigInt`/`Undefined`/`Void`/
自定义 Format 不生效；错误消息形如 `- limit: expected number, got string`。
— [extensions.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/extensions.md)

### 1.4 会话模型（与 OpenCode、本项目三方差异最大处）

- **JSONL 文件，每行一个 JSON 对象，`type` 字段区分**；条目通过 `id`/`parentId` 形成**树**，
  支持**原地分支**不新建文件。路径：`~/.pi/agent/sessions/--<path>--/<timestamp>_<session-id>.jsonl`。
  — [session-format.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/session-format.md)
- **版本**：v1 线性（载入时自动迁移）、v2 树结构、v3 把 `hookMessage` 角色改名 `custom`；
  现有会话载入时自动迁移到 v3。
- **12 种条目类型**：`session`（头）、`message`、`model_change`、`thinking_level_change`、`usage`、
  `compaction`、`context_edit`、`branch_summary`、`custom`（不进上下文）、`custom_message`（进上下文）、
  `label`、`session_info`。
- **`context_edit` 是 append-only 的上下文改写**：只改未来模型上下文，目标条目在原始历史/UI/导出/计费里不变；
  `replacement: null` 即从上下文省略；多次编辑同一目标以活动分支上最新一次为准；**分支相对**（导航到编辑点之前会还原）。
- **系统提示也是条目**：首个请求持久化一条带全部 prompt section + 工具声明的 system 消息，
  后续变更作为「按名字 patch `sections`、列 `toolsAdded`/`toolsRemoved`」的 system 消息，
  重放即得到当前 prompt 与工具——**没有独立的 prompt 状态条目**。
- **上下文重建**：`buildContextEntries()` 从当前 leaf 走到 root → 取最新 `compaction` →
  保留 `firstKeptEntryId` 起的非 system 条目 → `buildSessionProjection()` 应用最新 `context_edit` → `buildSessionContext()`。
  被省略的原始条目**仍然存储**，只是不发给模型。
- **三种分支方式**：`/tree`（同一文件内换分支）、`/fork`（从更早的用户消息新建会话）、
  `/clone`（复制活动分支到新会话）；离开分支时可用 LLM 生成 **branch summary** 挂到进入的分支上。
  — [sessions.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/sessions.md)

### 1.5 压缩（Context Compaction）

- 触发：`contextTokens > contextWindow - reserveTokens`，默认 **`reserveTokens=16384`**、
  **`keepRecentTokens=20000`**（`~/.pi/agent/settings.json` 或 `.pi/settings.json` 可配，支持 `modelOverrides` 按模型覆盖）。
  — [compaction.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/compaction.md)
- 时机：多轮 run 中「工具执行完、结果追加后、下一条 assistant 响应前」检查（`prepareNextTurn`）；
  新用户 prompt 前也检查；provider 上下文溢出或提前 `stopReason:"length"` 可触发**一次** compact-and-retry。
- 算法：从末尾向前累积 token 估计直到 `keepRecentTokens` → 取上一个保留边界到切点的消息 →
  LLM 生成结构化摘要（带上一次摘要作迭代上下文）→ 追加 `CompactionEntry` → 重建上下文。
- **切点规则**：可切在 user / assistant / BashExecution / custom 消息上，**绝不切在 tool result**
  （必须与 tool call 同留）。当单个 user-message span 超预算时切在 assistant 上（**split span**），
  生成「历史摘要 + span 前缀摘要」两份再合并。
- **摘要格式**（直接可抄）：
  `## Goal` / `## Constraints & Preferences` / `## Progress`（Done / In Progress / Blocked）/
  `## Key Decisions` / `## Next Steps` / `## Critical Context`，末尾附
  `<read-files>` 与 `<modified-files>` 文件清单；**累计文件追踪**跨多次压缩与嵌套分支摘要累积。
- 序列化：`serializeConversation()` 把消息转成 `[User]:` / `[Assistant]:` / `[Assistant tool calls]:` /
  `[Tool result]:` 纯文本，避免模型误以为是待续对话；**thinking block 省略**；
  tool result **截断到 2000 字符**并标注截断量。
- 摘要请求**禁用 prompt-cache 写入**（一次性 prompt 不会被复用）。
- 扩展钩子：`session_before_compact`（可 cancel 或提供自定义 summary/usage/details）、
  `session_compact`、`session_compact_failed`、`session_before_tree`。
- 相关设置：`retry.{enabled,maxRetries,baseDelayMs,maxAgentDelayMs}`、`cacheWarming`
  （`off`/`streaming`/`idle`，仅在模型声明缓存寿命且预计节省 ≥$0.05 时运行）。

### 1.6 扩展体系（本项目 Go 侧完全缺失的能力）

- **TS 模块**，通过 [jiti](https://github.com/unjs/jiti) 加载（无需编译）。位置：
  `~/.pi/agent/extensions/*.ts|js`（全局）、`~/.pi/agent/extensions/*/index.ts` 或带 `pi.extensions` 的
  `package.json`（子目录）、`.pi/extensions/...`（项目级，**须项目信任后才加载**）。
  `pi -e ./path.ts` 仅用于临时测试；自动发现位置支持 `/reload` 热重载。
  — [extensions.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/extensions.md)
- **扩展以 Pi 进程同权限运行**，能读 prompt、工具调用、文件、凭据、会话历史 → 文档反复警告只装可信来源。
- **能力**：`pi.registerTool`（自定义工具，含 `promptSnippet`/`promptGuidelines`）、
  `registerCommand`（`/name`，同名多扩展自动加 `:1` `:2` 后缀）、`registerShortcut`、`registerFlag`、
  `registerProvider`/`unregisterProvider`/`registerVirtualModel`、`registerMcpServer`、
  `registerMessageRenderer`/`registerEntryRenderer`/`registerMarkdownTransformer`/`registerToolRenderer`、
  `ctx.ui`（select/confirm/input/notify/custom 全屏 TUI 组件）、`pi.appendEntry`（持久化自定义条目）、
  `pi.exec`、`pi.getActiveTools/setActiveTools`、`pi.setModel`/`getThinkingLevel`/`setThinkingLevel`、`pi.events` 事件总线。
- **事件清单（本项目设计插件钩子时的直接参考）**：
  - 生命周期：`project_trust`、`session_start`（reason: startup/reload/new/resume/fork）、
    `session_shutdown`、`resources_discover`、`session_before_switch`、`session_before_fork`、
    `session_info_changed`、`mcp_servers_change`
  - 输入：`input`（可拦截/改写/消费）、`user_bash`（可拦截 `!`/`!!`）
  - agent 循环：`before_agent_start`、`agent_start`、`turn_start`、`turn_end`（可追加条目并请求续跑）、
    `agent_end`、`agent_before_settle`、`agent_settled`（**真正空闲信号**）
  - 模型请求：`context`、`context_with_system`、`before_provider_headers`、`before_provider_request`、
    `after_provider_response`、`provider_stream_event`
  - 消息：`message_start`/`message_update`/`message_end`；工具：`tool_execution_start`、
    `tool_call`（**可 block 或改写 input**）、`tool_execution_update`、`tool_result`（可改结果）、`tool_execution_end`
  - 其它：`session_before_compact`/`session_compact`/`session_compact_failed`、`session_before_tree`/`session_tree`、
    `thinking_level_select`、`ui_prompt_start`/`ui_prompt_end`、`cache_warming_decision`
- **处理器组合语义**（设计自己的钩子时必须照抄的细节）：按扩展加载顺序 + 注册顺序执行；
  分五类——通知（返回值忽略）、**就地修改**（后续处理器看到改动）、**链式变换**（后续收到前一个的返回值）、
  **门禁**（拦截即停止正常回退路径）、**最后覆盖**。
  文档明确要求：流式事件的通知处理器不要做慢操作；变换处理器要保留自己不拥有的字段；
  **门禁处理器在无法做出安全判断时必须 fail closed**。
- **官方列出的扩展用例**（正好是本项目想做的功能，说明它们「不是内建」）：
  Permission gates（`rm -rf`/`sudo` 前确认）、**Git checkpointing（每轮 stash、按分支恢复）**、
  Path protection（拦 `.env`/`node_modules` 写入）、自定义压缩、交互式工具、有状态工具、外部集成。
- **Bash 命令块与项目信任**：`!`/`!!` 触发的 `user_bash` 事件可被拦截；
  项目 `.pi/*`（settings/mcp/extensions/skills/prompts/themes/SYSTEM.md/APPEND_SYSTEM.md/`.agents/skills`）
  全部要求信任；`trust.json` 保存按规范化目录的决策，`defaultProjectTrust: ask|always|never`。
  **信任不是启动边界**：`sessionDir` 在信任解析前就会被读。

### 1.7 事件流协议（本项目可直接对齐的 JSONL 契约）

`--mode json` 每条记录一行 JSON（严格 LF 分帧，不能用 Node `readline`，因为它也认 Unicode 行分隔符），
stdout 只放协议、诊断走 stderr。事件：
- 运行：`agent_start` / `turn_start` / `turn_end`（`message` + `toolResults`）/ `agent_end`（`messages`, `willRetry`）/
  **`agent_settled`（`aborted`，唯一「不会自动继续」的信号）**
- 消息：`message_start` / `message_update` / `message_end`；`assistantMessageEvent` 细分
  `start`/`text_start|delta|end`/`thinking_start|delta|end`/`toolcall_start|delta|end`/`done`/`error`，
  用 `contentIndex` 定位块；线上版**去掉了累积快照**（`partial`）以保持流大小线性，靠 `*_end` 或 `message_end` 替换。
- 工具：`tool_execution_start` / `tool_execution_update`（`partialResult`）/ `tool_execution_end`
  （`result`, `isError`, `durationMs`）
- 其它：`queue_update`（`steering`/`followUp` 全量）、`entry_appended`、`session_info_changed`、
  `thinking_level_changed`、`compaction_start`/`compaction_end`（`reason` manual/threshold/overflow）、
  `auto_retry_start`/`auto_retry_end`、`summarization_retry_*`、`extension_error`
— [json.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/json.md)

**投递语义**：`steer`（当前 assistant 轮次及其工具调用结束后进入）、`followUp`（等所有待办结束）；
非流式时立即触发新一轮；流式中不带 `deliverAs` 直接**拒绝**而不是猜。
Abort 会停止当前 run 并把排队消息退回编辑器。
— [sdk.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/sdk.md)

### 1.8 资源体系：Skills / Prompt Templates / Packages / Themes

- **Skills**（实现 [agentskills.io 规范](https://agentskills.io/specification)）：目录 + `SKILL.md`，
  frontmatter `name`/`description`/`license`/`compatibility`/`metadata`/`allowed-tools`/
  `disable-model-invocation`；启动时只把 name+description+path 放进系统提示，匹配时才读正文；
  `/skill:name` 可强制加载（参数追加为用户请求）；支持 `~/.agents/skills/`、`.agents/skills/` 兼容位置；
  畸形或缺 description 的技能不加载，同名保留先发现的并警告。
  — [skills.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/skills.md)
- **Prompt Templates**：`~/.pi/agent/prompts/review.md` → `/review`，frontmatter
  `description`/`argument-hint`；替换语法 `$1`/`$2`、`$@`、`$ARGUMENTS`、`${1:-default}`、
  `${@:-default}`、`${@:N}`、`${@:N:L}`；shell 式引号分组（`"API compatibility"` 一个参数；
  词内撇号保留；未闭合引号保留为文本）。
  — [prompt-templates.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/prompt-templates.md)
- **Pi Packages**：普通目录或 npm 包，约定目录 `extensions/ skills/ prompts/ themes/`，
  或用 `package.json` 的 `pi` 清单显式声明（支持 glob 与排除）；`npm:` / `git:` / 本地路径；
  `pi install|list|remove|update --extensions`；`--local` 写项目设置；
  启动时安装失败只警告并跳过、下次重试；npm 版本与 git tag/commit 固定；
  **host 提供的包**（`pi-ai`/`pi-agent-core`/`pi-coding-agent`/`pi-tui`/`typebox`）必须放
  `peerDependencies: "*"` 且**不得**进 `dependencies`（物理副本会绕过模块映射、产生重复类与注册表）。
  — [packages.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/packages.md)
- **Themes**：JSON，`~/.pi/agent/themes/` 或 `.pi/themes/`，`pi --theme`/`--use-theme`。

### 1.9 其它值得注意的工程细节

- **供应链硬化**（README 专节）：直接外部依赖钉死精确版本；`.npmrc` `save-exact=true` +
  `min-release-age=2`；`package-lock.json` 为唯一真相，pre-commit 阻止意外提交锁文件（需 `PI_ALLOW_LOCKFILE_CHANGE=1`）；
  installer 从 `install-lock/` 安装以钉死传递依赖；CI `npm ci --ignore-scripts` + 定时 `npm audit signatures`；
  **生命周期脚本依赖有显式 allowlist，新脚本依赖未审查即失败**。
- **Pi 能给自己写扩展**：extensions.md 开头「Pi can create extensions. Ask it to build one for your use case.」
- **会话分享/上报**：`/export`（HTML/JSONL）、`/share`（Radius artifact 或私有 gist）、`/bug`；
  文档反复提醒导出物含 prompt、模型响应、工具参数、命令输出、文件内容。
- **会话目录归属**：会话记录其创建时的工作目录且**永不改变**；`--continue` 用当前目录，
  `--resume`/`--session` 用会话自己的工作目录，`--fork` 用当前目录新建会话。
- 模型/思考：`--model sonnet:high`、`--thinking off|minimal|low|medium|high|xhigh|max`、
  `thinkingBudgets`、`virtual models`（路由到物理模型并记录实际模型）、
  `transport: auto|sse|websocket|websocket-cached`。

---

## 2. 三方对比矩阵：本项目 vs Pi vs OpenCode

| 维度 | 本项目（现状） | Pi | OpenCode | 本项目应学的 |
|---|---|---|---|---|
| 产品形态 | Wails GUI | TUI + JSON/RPC/SDK | Server + 多端 GUI | **保持 GUI**，但把 JSON 事件流契约做成内部协议 |
| 交付物 | 文本对话 | 代码改动 + 会话树 | 代码改动 + diff 评审 + undo + 并行 + worktree 隔离 | **转向「代码改动」** |
| 自动更新 | 无 | 无（Pi 靠包管理器/用户自更新） | `update: notify/auto` + electron-updater 全渠道 | **P5-5 清单签名机制已完成**（证书与发布渠道待外部） |
| 自动重试 | **无**（仅溢出压缩重试） | `retry.{enabled,maxRetries,baseDelayMs,maxAgentDelayMs}` | — | **✅ 2026-11-11 已对齐**（429/5xx/建连失败，指数退避；工具执行过不重试） |
| 排队消息 | **无**（流式中发送被丢弃） | `steer` / `followUp`（`deliverAs`） | — | **✅ 2026-11-11 已对齐**（排队 → 本轮结束自动发；中止退回编辑器） |
| 会话存储 | SQLite 扁平 | **JSONL 树（id/parentId）** | Drizzle/SQLite + Part | **引入分支树**（可存 SQLite，不必换 JSONL） |
| 会话分支 | ~~无~~ **2026-11-11 已做**（活动叶子 + `/tree` 面板 + `/fork` + `/clone` + LLM branch summary） | `/tree` `/fork` `/clone` + branch summary | Revert / 快照 | ✅ **已完全对齐** |
| 上下文压缩 | **无** | 阈值 + 结构化摘要 + split span + 累计文件追踪 | `keep.tokens` + buffer + native checkpoint | **抄 Pi 的摘要格式与切点规则** |
| 工具 | 7 个（移植自 Pi） | 8 个（多 `powershell`）+ codemode + tool_search | 20+ + Code Mode + browser | 补 `powershell`；考虑 codemode |
| 工具并行 | **全局互斥**（一次一轮） | **工具调用默认并行** + `withFileMutationQueue` | Code Mode 并行 | **每文件队列 + 并行工具调用** |
| 权限 | 逐次 confirm | **无内置**（容器化 + 扩展 permission gates） | 有序规则表 + once/always/reject + shell 扫描 | **抄 OpenCode 的规则表**（比 Pi 与现状都好） |
| 撤销 | 仅消息级 | **无内置**（扩展 Git checkpointing） | 文件快照 + `/undo`/`/redo` | **自建快照**（OpenCode 思路，不依赖 Git），**P5-3 再加撤销栈时间线**（比 OpenCode 单步 undo 更直观） |
| 扩展 | Go 编译期 + DSH 插件 | **TS 扩展 + 完整事件 + 注册工具/Provider/MCP** | TS 四部件插件 + hooks + transform | **P5-1 内部钩子已完成**（`hooks.go`，六个 Pi 事件命名横切点）；**P5-2 MCP local stdio 子集已完成**（`mcp.go`，`<server>_<tool>` + P3 权限）；外部插件仍后置 |
| 项目指引 | 一段硬编码 system prompt | `AGENTS.md` + `CLAUDE.md`（可用 `-nc` 关） | `AGENTS.md` 分层发现 | **`AGENTS.md` 分层** |
| 技能/模板 | 无 | Skills + Prompt Templates | Skills + Commands | **Prompt Templates 先做**（成本最低）→ ✅ 两者均已落地（模板 P3-3、Skills P29） |
| 事件协议 | 5 个 Wails 事件 | 20+ JSONL 事件，**语义完备**（含 `agent_settled`） | SSE + 事件 | **补 `agent_settled` 等生命周期语义**（✅ 已补 `agent:settled`/`tool:*`/`compaction:*`/`chat:retry`，共 14 个） |
| 信任模型 | 无 | **项目信任**（`.pi/*` 需批准，`trust.json`） | external_directory + policies | **项目信任**（对 GUI 尤其重要） |
| 安全边界 | 工作区 containment（硬） | 进程同权限 + 容器化建议 | 规则表 + policies + 外部目录 | 本项目已有 containment，**保留并加强** |
| 分发 | 单 exe 26.3 MB | npm / 安装脚本 / Nix / 单二进制 | Electron 全平台 | 保持单 exe 优势 |

---

## 3. 结论：向 Pi 学什么、不学什么

### 该学（按价值排序）

1. **会话树 + 分支**（`id`/`parentId`、`/tree`/`/fork`、branch summary）——这是「交付代码改动」的前提：
   改错了要能回到分叉点继续，而不是覆盖历史。**可以继续用 SQLite**，只需给 `messages` 加
   `id`/`parent_id`/`entry_type` 列，不必换 JSONL 文件。
   → **2026-11-11 已落地**：活动叶子持久化 + `BranchTree` + `ForkSession` + 分支面板
   （`/clone` 与 LLM 生成的 branch summary 未做）。树结构见 `ANALYSIS.md` §P26。
2. **`context_edit` 的 append-only 语义**——只改未来上下文、原始历史不动。这正好解决本项目
   「编辑消息后历史被永久改写」的问题，也是「可 diff 评审」的基础。
3. **压缩算法与摘要格式**——`reserveTokens`/`keepRecentTokens`、切点规则（绝不切 tool result）、
   split span 双摘要、Goal/Progress/Decisions/Next Steps/Critical Context + 文件清单、tool result 截断 2000 字符。
4. **每文件 mutation queue**——本项目现在是全局 `streaming` 互斥；学 Pi 的「工具并行 + 每文件串行」，
   是所有后续并行能力（工具并行、多会话、多 agent）的地基。
5. **`agent_settled` 这种「真正空闲」语义**——本项目现在只有 `chat:done`，无法区分「本轮结束」与
   「还有重试/排队」。补齐后前端状态机才能可靠。
6. **项目信任模型**——本项目现在只要打开一个工作区就把该目录当成工具根；Pi 的
   「`.pi/*` 需批准 + `trust.json` + `defaultProjectTrust`」是 GUI 场景更该有的护栏。
7. **Prompt Templates**——最低成本的「可复用命令」，本项目 composer 已支持 `/` 前缀扩展。
8. **`powershell` 工具**——本项目是 Windows-only，`bash` 走 `cmd /c`，补 `powershell` 才能覆盖
   PS 脚本与 PSRemoting 场景（Pi 专门为此设了工具）。
9. **扩展的事件清单**——即便不做 TS 插件，也应按这套事件命名设计 Go 侧钩子，
   未来对接 Pi/OpenCode 生态时语义一致。

### 不该学

1. **换语言/换运行时**（TS + Bun + Node 22.19 依赖）——本项目单 exe 26.3 MB、无 Node 依赖是核心优势。
2. **JSONL 文件存储**——SQLite + WAL + FTS5 中文搜索 + 备份/恢复/导入导出已远超 JSONL；
   只需借它的**树结构**，不必借文件格式。
3. **「无权限系统」**——Pi 靠在容器里跑；本项目是桌面 GUI，用户不会为此开容器。
   **应抄 OpenCode 的规则表**（Pi 自己也没有，只能靠扩展实现）。
4. **「无 undo」**——Pi 把它推给扩展；本项目应自建（P3）。
5. **TUI 差分渲染 / 主题体系**——GUI 场景不适用。
6. **放弃内置工具去用 `codemode`**——QuickJS 沙箱在 Go/Wails 里要额外嵌入引擎（goja/quickjs），
   收益不确定；**先做工具并行**，codemode 留作可选。

---

## 4. 事实来源清单

| 主题 | URL |
|---|---|
| 仓库元数据（stars/forks/license/language） | https://api.github.com/repos/earendil-works/pi |
| README（定位、7 包、无权限系统、skips sub-agents） | https://raw.githubusercontent.com/earendil-works/pi/main/README.md |
| docs 目录清单（证明无 undo/snapshots/diff/lsp/permissions 文档） | https://api.github.com/repos/earendil-works/pi/contents/packages/coding-agent/docs |
| 工具清单 / CLI / 模式 / codemode / tool_search | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/cli.md |
| 会话文件格式（12 种条目、树、context_edit、重建） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/session-format.md |
| 会话与分支（/tree /fork /clone、export/share） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/sessions.md |
| 压缩（阈值、切点、split span、摘要格式、钩子） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/compaction.md |
| JSON 事件流（全部事件与语义） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/json.md |
| 扩展（事件全集、注册 API、withFileMutationQueue、扩展用例） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/extensions.md |
| Skills（agentskills.io 规范） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/skills.md |
| Prompt Templates（$1/${1:-default} 语法） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/prompt-templates.md |
| Packages（pi 清单、peerDependencies 规则） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/packages.md |
| Settings（defaultTools、compaction、retry、trust） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/settings.md |
| Security（项目信任、容器化、非边界声明） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/security.md |
| How Pi Works（agent loop / context / 接口） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/how-pi-works.md |
| SDK（createAgentSession、steer/followUp、SessionManager） | https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/sdk.md |

> **未能核验**：`tools.md` 不存在（404），工具 schema 的精确 JSON 定义需读源码
> `packages/coding-agent/src/`；`containerization.md`、`codemode.md`、`mcp.md`、`themes.md`、
> `message-types.md` 仅确认存在与用途，未逐字取全文；Pi 的测试覆盖率未核验。
> 上述「缺失项」结论基于 README 明示 + docs 目录清单 + extensions.md 的「扩展用例」表述三者交叉，
> 而非单一文档缺页推断。