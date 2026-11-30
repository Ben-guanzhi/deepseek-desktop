# DeepSeek Desktop vs OpenCode：差异分析与完善计划

> 调研日期：2026-11-09（OpenCode 侧事实全部来自其官方文档与仓库，每条附 URL）。
> **2026-11-12 状态修订**：下文「差距清单」写于转型之前，其中第 1/2/3/4/5/6/8/9/10 项此后均已落地
> （压缩 P0-2、权限 P3-1、AGENTS.md+模板 P3-3、diff/undo P1-4/P2-2/P5-3、并行 P4、usage P0-4、
> 钩子 P5-1、MCP local P5-2、签名 P5-5、Light 主题 P5-6、Skills P29）；B1 Code Mode（P46）
> **B2a 单层 subagent（P47）、B2b agent 团队（P48）、B3 项目级 config.jsonc（P49）、B4 schedule（P50）、C2 外部插件（P51）、C1 远程 MCP（P52）** 也已落地。仍开放的只有：
> 25+ formatter、外部签名证书与发布渠道、真实第三方远程 server 联调。
> 详见 ROADMAP 与 ANALYSIS §P0–P52。
>> 本项目侧事实**以当前工作区源码为准**（98 个根 Go 文件、51 个测试文件 / 551 个测试函数、
> 142 个 Wails 绑定方法 / 74 个 Model / 19 个事件、42 个前端 TS/TSX 文件（不含 bindings），
> `go vet` / `go test ./...` / `go test -race ./...` / `tsc --noEmit` / vitest 46 / vite build / `go build` 全通过），
> 不以 README/ANALYSIS 的自述为准。
> 下表的「本项目」列已于 **2026-11-10** 更新为转型补全后的**当前状态**；OpenCode 列仍是调研当日的记录。
> 各阶段补全顺序与验收见 [ROADMAP.md](ROADMAP.md)（P0-1 会话树 → P0-2 压缩 → P0-3 事件 →
> P1-1/P1-4 队列与 diff → P2-2 快照/undo → P3 权限 → P4 并行 → P5-1 钩子 → P5-2 MCP → P5-3 撤销栈）。
>
> **定位变更（2026-11-09）**：本项目已重新定位为 **AI Coding Agent**，
> 交付物是**对代码库的实际改动**（必须可 diff 评审、可 undo、可并行多 agent），
> 不再是「一段对话文本」。
>
> 配套文档：[ROADMAP.md](ROADMAP.md)（转型实施计划与验收标准）、
> [PI_COMPARISON.md](PI_COMPARISON.md)（与 Pi 的差异分析）。

---

## 0. 一句话结论

**改定位后，两者是同类产品：都是 AI Coding Agent。差距不在「有没有 agent」，而在四个支柱的成熟度。**

| | DeepSeek Desktop（本项目） | OpenCode |
|---|---|---|
| 定位 | AI Coding Agent（Windows 桌面 GUI，单 exe 26.3 MB） | AI Coding Agent 平台（CLI/TUI + Desktop + Web + Mobile + SDK），一个 agent 内核多端复用 |
| 核心对象 | 会话树 + 消息（**可分支**，`entry_type` + `parent_id` + `context_edit` 投影） | 会话 + 步骤/Part + Agent + 工具 + 权限 + 快照（**可分支**） |
| **交付物** | **代码库改动**：diff 逐行评审 + 快照 `/undo`/`/redo` + 撤销栈时间线 + 多会话并行 | 代码库改动，**可 diff 逐行评论、可 undo、可并行多 agent** |
| 支柱① 能改代码 | ✅ 7 内置 + `powershell` + MCP 动态工具 + 25 轮循环 + 三态确认 | ✅ 20+ 工具 + Code Mode + browser |
| 支柱② 可 diff 评审 | ✅ 行级 diff 视图（`DiffView`，红/绿行 + 行号 + 分组）随消息持久化 | ✅ `@pierre/diffs` 逐行评论 + 内置浏览器 |
| 支柱③ 可 undo | ✅ 文件快照 + `/undo`/`/redo`（文件+对话一起回滚）+ **撤销栈时间线（P5-3）** | ✅ snapshots + `/undo`/`/redo`（文件+对话一起回滚） |
| 支柱④ 可并行 | ✅ 每会话 run 注册表（多会话同时生成，上限 3；同会话严格串行）+ **Git worktree 文件系统隔离（P5-4）** + **后台单层 subagent（B2a/P47：spawn/status/result，子代理默认 worktree 隔离，侧栏 ↳ 徽标）** | ✅ 多 tab 并行 agent + 前台/后台 subagent + worktree |
| 扩展方式 | Go 编译期 Service + `AppContext` + **内部钩子体系（P5-1）+ 外部插件（C2/P51：任意语言 stdio JSONL，可 block/rewrite）** + **MCP local（P5-2）** | `opencode.jsonc` 声明式配置 + 进程内 TS 插件（四部件）+ MCP | 本项目无 Node 依赖（单 exe），插件表达力较低（无 SDK 对象）但能力等价 |
| 规模 | 单进程 Wails，~14.5k 行 Go（实现）+ 27 个前端文件 | Bun monorepo，Electron + Hono + Effect + Solid，多端 |

**结论（调研当日，2026-11-09）**：本项目在「① 能改代码」上已经及格（工具语义甚至直接移植自 Pi），
但**②③④ 三个支柱全缺**——这正是定位变更后必须补的部分。
「完善」不是照抄 OpenCode 全部功能，而是补齐这三个支柱中
**与 Wails v3 + Go + React 架构相容、且能形成信任链**的部分。第 3 节给出取舍。

> **现状（2026-11-10 补全后）**：①②③④ 四个支柱均已落地（见 §0 上表与
> [ROADMAP.md](ROADMAP.md) 阶段终态）：② 由 `DiffView` 逐行评审、③ 由 P2-2 快照/`undo`/`redo`
> 与 P5-3 撤销栈时间线、④ 由 P4 每会话 run 注册表（多会话并行）。
> 本文后续章节仍是调研当日的分析记录（含当时的取舍判断），未逐行重写。

---

## 1. OpenCode 可核验事实（按主题，附来源）

### 1.1 技术栈与整体架构

- 仓库 `anomalyco/opencode`（MIT），`dev` 分支 v2.2.5（官网 changelog 已到 v2.2.6）；
  Bun 1.4.4 + TypeScript monorepo，workspaces 覆盖 `packages/*`、`packages/plugins/*`、`services/*`。
  UI 用 **SolidJS**（`@solidjs/router/start/meta`、`@opentui/*` 终端 UI），
  服务端 **Hono 4.13** + **Effect 4.1** + **Drizzle ORM + SQLite**（`@effect/sql-sqlite-*`），
  桌面端 **Electron 44.9.1**（`packages/desktop`：electron-vite + electron-builder 26 + electron-updater 6.8），
  diff 审阅用 `@pierre/diffs`，代码高亮 `shiki`，终端用 `ghostty-web`/`@lydell/node-pty`。
  — [root package.json](https://raw.githubusercontent.com/anomalyco/opencode/dev/package.json)、
  [desktop package.json](https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/desktop/package.json)、
  [app package.json](https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/app/package.json)
- **明确没有 LSP 集成（V2）**：官方 [migrate-v1](https://opencode.ai/docs/migrate-v1/) 原文
  「V2 accepts and preserves `lsp` configuration, but it **does not run language servers, expose LSP tools,
  or produce LSP diagnostics**」；[permissions](https://opencode.ai/docs/permissions/) 亦写
  「`doom_loop` and `lsp` are **not current V2 Core permission actions**」。替代方案是 formatter +
  lint/typecheck/compiler 命令。→ **不要把 LSP 列为对标项**。
- **主题属于终端客户端，不是桌面/服务端配置**：[themes](https://opencode.ai/docs/themes/) 明确
  「Themes belong to the **terminal client**. Put theme selection in `cli.json`, not `opencode.json`」，
  约 30 个内置主题 + 自定义 JSON 主题树。桌面端只有 GUI 插件 API 的「appearance mode」与
  TUI 侧的 `theme.{name,mode}`，**不是 `opencode.json` 的项目级配置**。
- `packages/` 目录（V2）含 `ai, app, cli, client, codemode, core, desktop, gui-plugins, plugin,
  plugin-browser, protocol, schema, sdk, server, session-ui, theme, tui, ui, web` 等，**无 `packages/opencode`**。
  — [GitHub contents API](https://api.github.com/repos/anomalyco/opencode/contents/packages?ref=dev)
- **客户端/服务端分离**：CLI 与后台服务之间走本地 HTTP；`opencode api get /api/info` 是健康检查，
  `opencode service start/set env/restart` 管理后台服务；桌面/Web/终端/手机都连接到同一个 server。
  — [network](https://opencode.ai/docs/network/)、[docs intro](https://opencode.ai/docs)
- **多端**：Desktop（macOS/Windows/Linux，含 x64 + ARM64）、Terminal、Mobile、SDK、
  Web（`opencode pair` 一次性 5 分钟链接）。— [product](https://opencode.ai/product/)、[desktop](https://opencode.ai/desktop/)
- **桌面特性**：多 agent 并行、每个会话一个 tab、逐行 diff 评审与评论、内置浏览器查看改动、
  插件可在侧边栏提供自己的 UI、Inbox 未读分组、失败运行标记。
  — [desktop](https://opencode.ai/desktop/)

### 1.2 配置模型（最重要的架构差异）

- `opencode.json` / `opencode.jsonc`（支持注释/尾逗号），`$schema: https://opencode.ai/config.json`
  提供编辑器校验与补全。— [config](https://opencode.ai/docs/config/)
- **四级配置合并**：系统级（`%ProgramData%\opencode` / `/etc/opencode`，最高优先级，MDM 可下发）、
  全局（`~/.config/opencode/`）、项目根、项目内 `.opencode/`；从当前目录向根目录逐层合并，
  低优先级先加载，高优先级覆盖同名键，不冲突的键保留。
  — [config](https://opencode.ai/docs/config/)
- 顶层键（节选）：`model`、`default_agent`、`agents`、`permissions`、`policies`、`snapshots`、
  `watcher.ignore`、`formatter`、`media.image`、`tool_output.{max_lines,max_bytes}`、`websearch`、
  `mcp`、`compaction`、`warming`、`skills`、`commands`、`instructions`、`references`、`worktrees`、
  `plugins`、`providers`、`variables`、`experimental.background_compaction`、`todos`、子 agent 深度等。
  — [config](https://opencode.ai/docs/config/)
- 配置文件变更**自动热重载**（`watcher`），无需重启。
  — [plugins](https://opencode.ai/docs/plugins/)

### 1.3 Agent / 权限 / 策略

- **Agent = 命名的助手档案**：系统提示 + 模型偏好 + 权限 + 展示信息。Markdown（`.opencode/agents/*.md`，
  frontmatter 为配置、正文为 system prompt）或 JSONC 定义；`mode`: `primary` / `subagent` / `all`。
  内置 `build`（全权限）、`plan`（只读、可写 plan 文件）、`general`（研究型子 agent）、`explore`（只搜读），
  隐藏的 `compaction`/`title`/`summary` 做维护。`Tab` 键切换主 agent。
  — [agents](https://opencode.ai/docs/agents/)、[README](https://raw.githubusercontent.com/anomalyco/opencode/dev/README.md)
- **权限 = 有序规则表**：`{action, resource, effect}`，effect 为 `allow`/`ask`/`deny`，
  **最后一条匹配生效**；通配符 `*` 与 `?`，Windows 上路径规范化且大小写不敏感；无匹配默认 `ask`。
  动作覆盖 `read`/`edit`/`glob`/`grep`/`shell`/`subagent`/`skill`/`webfetch`/`websearch`/
  `external_directory`/`execute`/`<server>_<tool>`（MCP）。
  — [permissions](https://opencode.ai/docs/permissions/)
- **交互式审批三态**：`once`（仅本次）、`always`（保存为项目级持久 allow 规则）、`reject`（连带拒绝本会话其它待审批）。
  shell 审批会保存命令前缀；`deny` 永不被保存覆盖。
  — [permissions](https://opencode.ai/docs/permissions/)
- **Shell 扫描器**：内建 Bash/Zsh/sh/PowerShell 语法扫描，把复合命令拆成子命令逐条匹配；
  语法畸形或动态求值无法安全分析时**返回扫描错误而不是执行**。
  — [permissions](https://opencode.ai/docs/permissions/)
- **Policies**（组织级硬约束）：`provider.use`、`tool.use`、`mcp`、`skill`、`plugin` 等；
  全局/Console 下发的 policy 覆盖项目配置，只能把 `allow`/`ask` 变成 `deny`，永不授权。
  两个内建插件 `opencode.config.policy`、`opencode.provider.opencode` 不可被仓库禁用。
  — [policies 概览见 config/permissions](https://opencode.ai/docs/permissions/)

### 1.4 工具目录与 Code Mode

- **内置工具**（远多于本项目 7 个）：`read`（含 PNG/JPEG/GIF/WebP/PDF，最大 20 MiB，2000 行/50 KiB 分页）、
  `glob`、`grep`、`edit`、`write`、`patch`（多文件增删移，GPT 模型）、`shell`（支持 `workdir`/`timeout`/
  `background`，大输出落到托管文件）、`webfetch`、`websearch`、`experimental_image_generate`、
  `question`（结构化多问题交互表单）、`skill`（按需加载技能）、`subagent`（前台/后台子会话）、
  `execute`（**Code Mode**：在沙箱 JS 里编排多个工具、并行调用、处理中间结果而不灌进模型上下文）、
  `opencode` 命名空间（`session_rename`/`session_move`/`worktree_create|list|remove`）、
  `browser` 命名空间（tab/导航/快照/点击/表单/截图/console/network/性能/Lighthouse）。
  — [tools](https://opencode.ai/docs/tools/)
- **Code Mode**：运行时无直接文件系统访问、无 import/无 timer，只提供 `fetch` 与工具目录；
  MCP 工具默认经 `execute` 暴露（可设 `codemode: false` 直接列出）；嵌套的内置/MCP 工具仍各自执行权限检查。
  — [tools](https://opencode.ai/docs/tools/)
- **MCP**：`mcp.servers.<name>` 支持 `local`（stdio，`command`/`cwd`/`environment`/`timeout`/`pool`/
  `protocol`）与 `remote`（Streamable HTTP + OAuth PKCE/CIMD/DCR、headers、`{env:NAME}` 替换）；
  默认超时 startup/catalog 30s、execution 12h；工具暴露 tools/prompts/resources/instructions。
  — [mcp-servers](https://opencode.ai/docs/mcp-servers/)

### 1.5 上下文工程（本项目最缺的一层）

- **Compaction**：接近模型上下文上限时，把较早对话压缩成结构化摘要
  （`## Objective` / `## Next Move` …），同时保留最近约 `keep.tokens: 15000` 的原文；
  `buffer: "15%"` 为窗口预留空间；`compaction.auto` 默认开；`agents.compaction.model` 可指定摘要模型；
  支持 provider 原生 compaction（OpenAI Responses 的加密 checkpoint）、后台预生成摘要（实验性）；
  手动 `opencode api post /api/session/<id>/compact`，带 `id` 可幂等重试；
  「too long」被拒时自动压缩并重试一次。— [compaction](https://opencode.ai/docs/compaction/)
- **Instructions**：`AGENTS.md`（V2 仅认它，不回退 `CLAUDE.md`）从全局 + 当前目录向项目根逐层加载并合并；
  嵌套目录的 `AGENTS.md` 在 agent 探索到该目录时**按需发现**、去重注入；文件变更在下次模型请求前
  以「instruction update」形式注入；`instructions` 配置可加 glob/URL（5s 超时）；
  指令值对客户端是**特权内容**（客户端只知哪些源变了，看不到正文）。
  组装顺序：agent/provider system → Code Mode 工具指引 → MCP/reference/skill 指引 → AGENTS.md +
  configured instructions → 日期/环境上下文 → API 注入的会话级指令。
  — [instructions](https://opencode.ai/docs/instructions/)
- **Skills**：`.opencode/skills/<id>/SKILL.md`（frontmatter `name`/`description`/
  `metadata.opencode/autoinvoke`），可带 `scripts/`、`references/` 等附属文件；
  每步只向模型广告 ID/name/description，模型用 `skill` 工具按 ID 加载，注入正文 + 基目录 +
  最多 10 个附属路径样本；来源含全局、`.claude/skills`、`.agents/skills` 兼容目录、HTTP catalog
  （`index.json` + `version` 缓存）；权限动作 `skill`。
  — [skills](https://opencode.ai/docs/skills/)
- **Commands（斜杠命令）**：`.opencode/commands/review.md` → `/review`，`$ARGUMENTS`/`$1..$n` 占位、
  `` !`shell` `` 输出注入、frontmatter `agent`/`model`/`subagent`，JSONC 亦可定义；
  自动热重载，项目覆盖全局。— [commands](https://opencode.ai/docs/commands/)
- **Snapshots / undo**：每个 model step 前后各取一次文件系统快照（Git worktree 内、跟踪文件 +
  ≤2 MiB 非忽略未跟踪文件），助手消息记录两次快照间变更路径；`/undo` 暂存回滚、恢复文件、
  把被移除的 prompt 放回 composer，`/redo` 取消；快照存在独立内部 Git 对象库，不创建 commit、
  不动分支/index。明确声明这是便利功能**不是事务/备份**（shell 副作用、外部进程、数据库不可回滚）。
  `snapshots: false` 可关闭。— [snapshots](https://opencode.ai/docs/snapshots/)
- **Formatters**：`formatter: true` 后 `write`/`edit`/`patch` 改动的文件自动格式化；
  内置 25+ 个（gofmt、prettier、biome、ruff、rustfmt、clang-format…），按扩展名匹配、
  注册顺序尝试、首个成功即停；可自定义 `command`（`$FILE` 占位）与 `extensions`。
  — [formatters](https://opencode.ai/docs/formatters/)

### 1.6 扩展体系

- **插件 = 一个 npm 包，最多四个 part**：`./server`（`Plugin.define` + `setup(ctx)` 返回 cleanup）、
  `./tui`、`./gui-experimental`（桌面窗口 setup + Electron 主进程 main，可加 panels/commands/settings/
  slots/link handlers/styles）、`./rpc`（类型化契约）。统一依赖 `@opencode/plugin`；
  `ctx` 是 server 客户端 + 插件专有能力。GUI part 必须是单个预构建 CJS 文件，
  跨进程用 Effect Schema 定义 `Ipc`/`Contract`/`Registry`。
  — [build/plugins](https://opencode.ai/docs/build/plugins/)、[build/plugins/gui](https://opencode.ai/docs/build/plugins/gui/)
- **Server 插件 API（对本项目最有借鉴价值）**：
  - 域 transform：`ctx.agent/provider/model/command/integration/mcp/reference/worktree/websearch/vcs`
    的 `transform(editor)` + `reload()`；注册/移除/reload 后 registry 按注册顺序**重放所有活跃 transform**
    重建，已读到的值永不被后续重建修改（不可变快照）。`registration.dispose()` 撤销注册。
  - **Hooks 清单**（P4-2 设计插件扩展点时的直接参考）：会话类 `prompt`（准入前改写 text/files/
    skills/metadata/delivery）、`context`（模型调用前改 system/messages/tools/options）、`compaction`、
    `generate`、`title`、`model.request`、`http.request`/`http.response`（`event.kind`）、
    `experimental.ws.*`、`retry`；权限类 `permission.hook("evaluate")`；shell 类
    `shell.hook("create.before")`；工具类 `tool.hook("execute.before"|"execute.after")`；
    `ctx.event.subscribe({types})` 订阅服务端公共事件流（live-only、无重放）。
  - `ctx.permission.assert`（主动申请权限、可弹 always allow）、`ctx.experimental.generate.*`、
    `ctx.session.{create,get,list,context,prompt,switchAgent,switchModel,update}`。
  - `setup` 可返回 cleanup；`ctx.options` 读配置；`ctx.location` 含 directory/workspaceID/project 元数据。
  — [build/plugins/server](https://opencode.ai/docs/build/plugins/server/)
- 插件可用 `-id`/`*`/前缀禁用，桌面端 Settings > Extensions > Plugins 列出并可单独关 GUI/Reload；
  配置目录变更自动重载。— [plugins](https://opencode.ai/docs/plugins/)
- **Providers / models.dev**：目录来自 [models.dev](https://models.dev)；`/connect` 登录、
  `/models` 选择；自定义 provider 字段 `name/env/package/canonical/compatibility/settings/headers/body/models`；
  `settings.{baseURL,headerTimeout,chunkTimeout,timeout,encoding,transport}`；
  24 个内置 runtime 包（openai/anthropic/google/azure/bedrock/openrouter/xai…）；
  本地 Ollama/LM Studio/vLLM 自动发现；WebSocket 传输（连续步骤复用请求前缀）；
  model variant（`provider/model#high`）、`capabilities.reasoning`、`compatibility.*`
  （`reasoningField`/`cacheFormat`/`streamUsage` 等）、prompt cache 断点。
  — [providers](https://opencode.ai/docs/providers/)、[models](https://opencode.ai/docs/models/)
- **Policies（第二层权限，易与 permissions 混淆）**：`policies[]` 是**二值硬拒、永不弹窗、只收紧**；
  action 含 `provider.use`/`tool.use`/`integration.connect|use`/`mcp.use`/`skill.use`/`plugin.use`/
  `websearch.use`；匹配「最后一条胜出、无 specificity」；**优先级反转**（更宽的配置层后评估并覆盖
  更窄层，MDM/系统级最高）；`tool.use` 的 `allow` **从不授权**，只解除前面更宽的 deny 后交回
  agent 规则；被 deny 的 provider 从目录消失、MCP/skill 被移除、plugin 不加载。
  — [policies](https://opencode.ai/docs/policies/)

### 1.7 桌面产品能力

- **并行 agent + session tab**：想开几个开几个，完成时跳转；tab 菜单支持 close-other-tabs /
  close-after；Inbox 未读分组、tab 失败运行标记。— [desktop](https://opencode.ai/desktop/)
- **Diff review**：把每处改动作为 diff 展示，可对任意行评论；内置浏览器并排查看应用改动。
  — [desktop](https://opencode.ai/desktop/)
- **跨设备**：在手机起会话、桌面/终端/手机继续；MCP OAuth 登录支持粘贴回调 URL。
  — [desktop](https://opencode.ai/desktop/)
- **快捷键体系**：`⌘⌥O`/`Ctrl+Alt+O` 选 worktree、`Ctrl+Alt+B` 选 base branch、
  `Ctrl+Shift+X` 切换 shell mode；`Ctrl+Enter` 只发送选中的 quote+comment。
  — [desktop changelog](https://opencode.ai/desktop/)
- **更新/分发**：`update: disable|notify|auto`（默认 notify，仅全局配置生效）；
  Electron + electron-updater + NSIS/DMG/AppImage/RPM/DEB 全平台签名分发。
  — [config](https://opencode.ai/docs/config/)、[package.json](https://raw.githubusercontent.com/anomalyco/opencode/dev/package.json)

---

## 2. 与本项目逐项对比（当前源码为准）

### 2.1 架构对比矩阵

| 维度 | DeepSeek Desktop | OpenCode | 差异性质 |
|---|---|---|---|
| 进程模型 | 单进程 Wails，Go 后端 + WebView2 | 后台 server（Hono）+ 多客户端（Electron/TUI/Web/Mobile/SDK）经本地 HTTP | **结构性**；多端/并行 agent 的前提 |
| 平台 | 仅 Windows（`README.md:3`） | Win/mac/Linux + Terminal + Mobile + Web + SDK | 分发面 |
| 前端 | React 18 + Vite 8 + TS | SolidJS + Vite + Astro 站点 + OpenTUI | 不影响能力 |
| 持久化 | `modernc.org/sqlite` 纯 Go，单库 `sessions.db` | Drizzle ORM + SQLite（`@effect/sql-sqlite-*`） | 同构，量级不同 |
| 配置 | ~~单一 `config.json`~~ **已补齐（P49）**：`config.json` + 项目级 `.deepseek-desktop/config.jsonc`（白名单子集、JSONC、`$schema` 随应用分发）+ 目录式资源（AGENTS.md/Prompt 模板/Skills/permissions）。合并顺序 default ← global ← project ← request-override | 四级 JSONC 合并 + `$schema` + 目录式 agents/commands/skills/plugins + 热重载 | 剩余：多级目录向根合并、热重载（刻意不做，每轮重读等价） |
| 组件模型 | `AppContext`（Set/Register/Intercept/Isolate/依赖拓扑 Close，含 `CycleError` 永久失活） | Effect + 插件 transform registry（声明式、可重建、可撤销注册） | 本项目理论味更重，OpenCode 工程味更重 |
| 会话模型 | `Session{ID,Title,Pinned,WorkspaceID,Archived,CreatedAt,UpdatedAt}` + `StoredMessage{Role,Content,Reasoning,Attachments}` | Session + 步骤/Part + agent + model + 权限 + 快照 + 压缩点 | **结构性** |
| 工具目录 | 7 内置（read/write/edit/bash/ls/grep/find）+ `powershell` + **MCP 动态工具（P5-2）** + **条件准入工具（question/todo/exit_plan_mode/codemode/spawn_agent/agent_status/agent_result/team_create/team_status/team_results/team_cancel）**，`tools.go:87-145` | 20+ 内置 + Code Mode + MCP + browser + worktree + image/question/skill/subagent | 能力面：核心工具已对齐，仍缺 browser / image / 远程 MCP |
| 权限 | ~~每次弹 confirm~~ **已对齐（P3-1）**：有序规则表 + once/always/reject 持久审批 + shell 子命令扫描 + deny 语义检查 | 有序 `permissions` 规则 + `once/always/reject` + 持久审批 + shell 扫描 + 组织 policy | **结构性**：交互成本与安全性差距最大 |
| 沙箱 | 工作区 containment + 符号链接复验（`checkToolPath`）+ **worktree 文件系统隔离（P5-4）** | Location + `external_directory` 规则 + worktree 边界 | 本项目更硬，OpenCode 更可配置 |
| 上下文管理 | 结构化压缩（P0-2：阈值 + 切点绝不落 tool result + 累计文件追踪）+ 会话树 `context_edit` 投影（P0-1） | 自动/手动 compaction、结构化摘要、keep.tokens、buffer、provider 原生 | 本项目已补齐压缩与分支树 |
| 项目指引 | ~~固定 system prompt~~ **已对齐（P3-3）**：AGENTS.md 分层发现（nearest-first、≤5 个）+ 每轮重读 | `AGENTS.md` 分层发现 + 按需注入 + 热更新 + `instructions` glob/URL | **结构性** |
| 技能/命令 | ~~无~~ **已对齐（P3-3/P29）**：Prompt 模板（Pi 语法 $1/$@/默认值）+ Skills（agentskills.io 规范、项目级需信任、/skill 按需加载） | Skills 目录/HTTP catalog + 斜杠命令 + `$ARGUMENTS` + shell 注入 | 功能面 |
| 撤销/快照 | **文件快照 + `/undo`/`/redo`（文件+对话一起回滚，P2-2）+ 撤销栈时间线（P5-3）**；`SnapshotRecorder` 写入前同临界区捕获前像 | 文件系统快照 + `/undo`/`/redo` 把对话与文件一起回滚 | **本项目已补齐**：自建快照（不依赖 Git）+ 比 OpenCode 单步 undo 更直观的时间线视图 |
| Agent/子 agent | ~~单一对话流~~ **B2a/P47 单层 + B2b/P48 团队均已补齐**：`spawn_agent`/`agent_status`/`agent_result` 派生后台子会话；`team_create`/`team_status`/`team_results`/`team_cancel` 让 N 个子代理共享目标并行、按任务顺序确定性汇总。**单层约束**（成员不再派生） | primary/subagent agents、后台子会话、`@general`、并行多 agent | 剩余：agent 间消息传递 / 共享黑板（刻意不做） |
| MCP | **local stdio（P5-2）+ 远程 Streamable HTTP + OAuth PKCE（C1/P52）均已补齐**：`<server>_<tool>` + P3 权限门禁 + 会话管理 + Resources/Prompts 可选暴露 | 一等公民，local/remote + OAuth + 工具/资源/提示 | 剩余：resource 订阅/sampling（刻意不做）。**已与官方参考实现完成互操作联调（P53）** |
| LSP/格式化 | 无 | **V2 明确没有 LSP**（migrate-v1：不运行 language server、不暴露 LSP 工具、不产生诊断；permissions：`lsp` 非 V2 action）；有 26 个外部命令式 formatter | 事实澄清：LSP 不是对标项；formatter 的「抽象」值得抄 |
| 模型/供应商 | DeepSeek 直连 + DSH 网关目录（333 模型）+ 推理档位 + 账号池只读展示 | 多家 provider + models.dev + variant + Console 订阅 | 本项目已借 DSH 网关补齐大半 |
| 用量/费用 | **每请求 usage + 估算费用**（P0-4 + 定价表）：消息脚注 `1663 in · 69 out ≈$0.000969`、composer `Σ` 累计金额；单价来自本地可改的 `pricing.json`，匹配不到价格则不显示金额（不编造）。另只读展示 DSH `.codearts-usage.json` 7 天聚合 | 模型 `cost` 字段可被插件 transform 用于预算策略；无明确「每请求 UI 计价」文档 | **本项目反超**：OpenCode 只有模型级 `cost` 字段、无 UI 展示；本项目做到每请求金额 + 会话累计 |
| 插件 | DSH 插件市场 + **内部钩子体系（P5-1，六个 Pi 命名横切点）** + **MCP local（P5-2）**；TS 外部插件仍无 | TS 四部件插件 + hooks + transform + RPC + GUI 面板 | **结构性** |
| 附件 | 图片 base64 + 文本内联（schema v4） | read 工具支持图片/PDF ≤20MiB；`media.image` 自动缩放；附件经 composer | 本项目更窄 |
| 主题 | ~~单一暗色~~ **已对齐（P5-6）**：dark/light/system 三态，同一套 CSS 令牌换值 | **主题属于终端客户端**：`cli.json` 的 `theme.{name,mode}`，约 30 个内置 + 自定义 JSON token 树；桌面端不是 `opencode.json` 配置 | 事实澄清：本项目做 Light 只需自己的 CSS 变量组，不必对标其 TUI 主题系统 |
| 更新 | **P5-5 清单签名机制已完成**（Ed25519 签名清单 + 公钥内置 + 产物 SHA-256 + Authenticode 校验；证书与发布渠道属外部依赖，默认关闭） | `update: notify/auto` + electron-updater 全渠道 | 机制已补齐，渠道待外部 |
| 托盘/快捷键 | 已补：托盘隐藏 + `Ctrl+Alt+D` + Ctrl+N/K/,/Esc | worktree/shell/quote 等业务快捷键 | 本项目偏窗口级 |
| 测试 | **453 个测试函数**（448 PASS + 3 SKIP + 2 bench）+ race + 31 前端 vitest + 26 条实机脚本断言 | 未核验（monorepo 用 turbo/oxlint/ast-grep/fast-check） | 本项目可验证性强 |

### 2.2 本项目**已经领先/相当**的地方（不必改）

1. **可组合性理论落地**：`AppContext` 的 revertible effects、Σiso/Σinter、依赖拓扑关闭、
   `CycleError` 永久失活，有 24 个定理级单测与 `COMPOSABILITY.md` 追溯文档。OpenCode 的
   transform registry 是工程等价物，但没有这种形式化追溯。
2. **本地-first 数据治理**：SQLite WAL/FTS5 trigram 中文子串搜索、备份/恢复/导入导出闭环、
   自动备份、DB 监控（WAL/连接池）、原子写、竞态检测通过。OpenCode 文档没有同等细粒度的
   存储运维 UI 描述。
3. **DSH 生态整合**：网关模型目录、插件市场、账号池、签到/用量只读展示——这些是本项目
   作为 DSH 配套客户端的**独特价值**，OpenCode 没有对应物。
4. **安全默认值**：每次工具都确认（虽笨但保守）、工作区硬 containment、符号链接复验、
   `bash` 整树终止、恢复路径校验、备份文件名校验。OpenCode 默认权限是 `allow`（除 `.env` 询问），
   本项目默认更严格。
5. **Windows 单文件轻量分发**：Wails 单 exe 26.3 MB，无 Electron 运行时。

### 2.3 本项目**明显落后**的地方（按价值排序，**调研当日基线**）

> 下表为 2026-11-09 转型启动时的差距清单。截至 2026-11-10，第 1/2/3/4/5/6/7 项已在
> `ROADMAP.md` 中落地（P0-1 会话树、P0-2 压缩、P1-1/P1-4 队列与 diff、P2-2 快照/undo、
> P3 权限、P4 并行、P5-1 钩子、P5-2 MCP local、P5-3 撤销栈时间线）；
> 第 8/9/10 项部分完成或属外部依赖。

| 排名 | 差距 | 影响 | 与现有架构相容性 |
|---|---|---|---|
| 1 | **无上下文压缩/无 token 预算**：长会话把全部历史整段重发，必然超窗口、费用失控 | 可用性硬上限 | 高：只需在 `chat.go` 加一层 `buildConversation`（**P0-2 已完成**） |
| 2 | **权限模型原始**：每次都弹 confirm，无规则表/allow-always/shell 扫描 | 高频操作体验差、且无法表达「允许 git status 但拒绝 git push」 | 高：`ConfirmFuncCtx` 已是切入点 |
| 3 | ~~无项目级配置与 AGENTS.md~~ **已补齐**：AGENTS.md 分层指引（P3-3）、instruction globs（P41）、项目级 config.jsonc 白名单合并（P49） | 模型不了解项目约定，工具提示只能靠一段硬编码 system prompt | 中：需新增 config 服务 |
| 4 | **无文件改动 diff/快照/undo**：工具改了文件，用户看不到改了什么、无法整体撤销 | coding 场景不可信 | 中：需 Git 或自建快照（**P1-4 diff + P2-2 快照/undo + P5-3 撤销栈时间线已完成**） |
| 5 | **无会话内 tab / 并行 agent**：`streaming` 全局 CAS 一次只能一轮 | 不能「一边跑长任务一边问问题」 | 低：需会话运行时重构 |
| 6 | **无每请求 usage/费用**：只有 DSH 外部 7 天聚合 | 无法判断单次成本 | 高：`stream_options.include_usage` + 事件 |
| 7 | **插件无扩展点**：只能装 DSH 插件，Go 侧不能加工具/钩子 | 生态封闭 | 中：Go 插件需重新设计 |
| 8 | **远程 MCP OAuth / 资源 / 提示未做**（local stdio 子集已完成，P5-2）；~~skills / commands / subagent 仍无~~ **skills/commands（P29）、Code Mode（B1/P46）、单层 subagent（B2a/P47）均已补齐**，B2b agent 团队（P48）已补齐 | 能力面窄 | 低-中 |
| 9 | **单平台 + 无自动更新/签名** | 分发 | 低（外部依赖） |
| 10 | **单一暗色主题、无 Light** | 观感 | 高 |

---

## 3. 取舍：什么该抄，什么不该抄

**该抄（高价值 / 低风险 / 与架构相容）**：
- 上下文压缩（compaction）与 token 预算 —— 这是「从 demo 到可用」的分水岭。
- 声明式权限规则 + `once/always/reject` + 持久审批 —— 把「每次弹窗」升级为「可表达的策略」。
- `AGENTS.md` 分层指引 + 项目级 `deepseek-desktop.jsonc` 配置 —— 让工作区真正成为「项目」而非「目录」。
- 每请求 usage/费用显示 —— 成本可见是本地客户端的基本责任。
- 文件改动 diff 视图 + 轻量快照/undo —— 与上一轮做的 revertible effects 理论**天然呼应**，
  是本项目最能把理论变现的地方。
- Slash commands（低成本）：复用现有 composer，无需新运行时。
- Light 主题、代码签名/自动更新（外部条件具备时）。

**不该抄（成本 > 收益 / 架构冲突）**：
- 客户端/服务端 Hono 分离 + 多端（Mobile/Web/SDK）：会把单进程 Wails 优势拆掉，
  且与「仅 Windows 本地客户端」定位不符。
- Electron + Bun monorepo + Effect：整体重写，无收益。
- 并行多 agent / 后台子会话：需要会话运行时重构（`streaming` 全局 CAS、`runCancel` 单槽），
  回归面大，建议放到最后阶段。
- 完整 MCP OAuth/CIMD/DCR：可先做 local stdio 子集，远程 OAuth 属后台服务范畴。
- 内置浏览器 + Lighthouse：WebView2 内做浏览器自动化，投入产出比低。
- 25+ 内置 formatter：可先做「可配置 post-edit 命令」一个抽象，不逐个适配。

---

## 4. 转型计划总览（详见 ROADMAP.md）

定位变更为 AI Coding Agent 后，按「四个支柱」重排优先级：

| 阶段 | 名称 | 支柱 | 核心交付 | 依赖 | 风险 |
|---|---|---|---|---|---|
| **P0** | 让长会话可行 | 前置 | 会话树 + `context_edit`（append-only）、compaction（Pi 算法）、`agent_settled` 等事件、每请求 usage | 无 | 低 |
| **P1** | 让改动安全 | ① | 每文件 mutation queue + 同轮工具**并行**、`powershell` 工具、`tool_output` 可配 | P0 事件 | 中 |
| **P2** | **让改动可评审/可回滚** | **②③** | Diff 生成 + `DiffView` 逐处评审、SQLite 快照 + `/undo`/`/redo` | P1 队列 | 中高 |
| **P3** | 信任与项目化 | ②③ 支撑 | 权限规则表 + `once/always/reject` + shell 扫描、项目信任、`AGENTS.md` 分层、Prompt 模板 | P1 | 中 |
| **P4** | **让工作可并行** | **④** | 每会话 run 句柄（替换全局 `streaming` 互斥）、会话 tab、并发上限 | P0+P1+P2 | 高 |
| P5 | 生态与形态 | — | 内部钩子（P5-1 ✅）、MCP local 子集（P5-2 ✅）、worktree 隔离（P5-4 ✅）、撤销栈时间线（P5-3 ✅）、Light 主题（P5-6 ✅）、自动更新清单签名（P5-5 ✅ 机制，证书/渠道待外部） | 全部 | 高（建议独立评估） |

**关键路径**：会话树 → 每文件队列 → diff 评审 → 快照/undo → 并行多 agent，
即「改动可见 → 可审 → 可逆 → 多任务不互踩」的信任链。

每个阶段在 [ROADMAP.md](ROADMAP.md) 中给出：目标、验收标准、涉及文件与行号、
新增数据结构与 schema 版本、新增 Wails 绑定与事件、测试用例名、边界条件与「明确不做」。

---

## 5. 事实来源清单

| 主题 | URL |
|---|---|
| 仓库/技术栈 | https://raw.githubusercontent.com/anomalyco/opencode/dev/package.json |
| README（agents / 安装 / 多端） | https://raw.githubusercontent.com/anomalyco/opencode/dev/README.md |
| 文档索引 / 多端 / providers | https://opencode.ai/docs |
| Desktop 产品页 | https://opencode.ai/desktop/ |
| Product 页 | https://opencode.ai/product/ |
| Config | https://opencode.ai/docs/config/ |
| Agents | https://opencode.ai/docs/agents/ |
| Permissions | https://opencode.ai/docs/permissions/ |
| Tools / Code Mode | https://opencode.ai/docs/tools/ |
| MCP servers | https://opencode.ai/docs/mcp-servers/ |
| Skills | https://opencode.ai/docs/skills/ |
| Commands | https://opencode.ai/docs/commands/ |
| Instructions (AGENTS.md) | https://opencode.ai/docs/instructions/ |
| Compaction | https://opencode.ai/docs/compaction/ |
| Snapshots / undo | https://opencode.ai/docs/snapshots/ |
| Formatters | https://opencode.ai/docs/formatters/ |
| Plugins（配置） | https://opencode.ai/docs/plugins/ |
| Plugins（构建概述） | https://opencode.ai/docs/build/plugins/ |
| Plugins（Server API/hooks/transforms） | https://opencode.ai/docs/build/plugins/server/ |
| Network（client/server） | https://opencode.ai/docs/network/ |
| Providers | https://opencode.ai/docs/providers/ |
| Models / variants / compatibility | https://opencode.ai/docs/models/ |
| Policies | https://opencode.ai/docs/policies/ |
| Themes（TUI，非桌面配置） | https://opencode.ai/docs/themes/ |
| Attachments / media | https://opencode.ai/docs/attachments/ |
| References | https://opencode.ai/docs/references/ |
| Migrate V1→V2（LSP 结论） | https://opencode.ai/docs/migrate-v1/ |
| Plugins GUI part | https://opencode.ai/docs/build/plugins/gui/ |
| Client / SDK / Web UI | https://opencode.ai/docs/build/client/ 、https://opencode.ai/docs/build/sdk/ 、https://opencode.ai/docs/cli/web/ |
| Browse（真实浏览器扩展） | https://opencode.ai/product/browse |
| desktop/app/desktop 包 manifests | https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/desktop/package.json 、https://raw.githubusercontent.com/anomalyco/opencode/dev/packages/app/package.json |

> **核验结论与边界**：
> - LSP 已**证伪**（不是「未能核验」）：[migrate-v1](https://opencode.ai/docs/migrate-v1/) 明确
>   「V2 accepts and preserves `lsp` configuration, but it does not run language servers, expose LSP tools,
>   or produce LSP diagnostics」；[permissions](https://opencode.ai/docs/permissions/) 明确
>   「`doom_loop` and `lsp` are not current V2 Core permission actions」。→ 本计划不把 LSP 列为对标项。
> - 主题已**定性**：属于 TUI `cli.json`，不是桌面/项目级 `opencode.json` 配置。
> - 抓取失败/截断（已用替代源补齐，不做推测）：`packages/opencode/package.json` 404（V2 无此包）；
>   `/docs/lsp/` 与 `/docs/lsp.md` 跨域重定向未跟随；`/docs/api.md` 404；
>   部分 HTML 页被工具截断，已补抓官方 `.md` 全文（config/providers/policies/product/browse/
>   build-plugins-server/gui）；GitHub 递归 tree 被截断，改用 `contents/packages` API。
> - 未逐一核验：OpenCode 测试覆盖率、MCP 内部实现、GUI 插件 API 全部签名。
>   实施到 P4-2 前需再查 [build/plugins/gui](https://opencode.ai/docs/build/plugins/gui/) 全文。
