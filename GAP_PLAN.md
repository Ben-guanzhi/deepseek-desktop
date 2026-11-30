# 修补计划：对齐 OpenCode 的剩余差距

> 基于 2026-11-12 对 [OPENCODE_COMPARISON.md](OPENCODE_COMPARISON.md) 矩阵的逐行核实（已更新）。
> 前提：四支柱（能改代码/可 diff/可 undo/可并行）与 Pi 对齐项已全部落地（ANALYSIS §P0–P36）。
> 本计划只覆盖**仍开放的差距**，按「价值 ÷ 成本 × 架构相容性」排序，并明确标注**不做什么**。

---

## 0. 差距全景（核实后）

| 类别 | 已对齐 | 仍缺 |
|---|---|---|
| 支柱①②③④ | ✅ 全部 | — |
| 权限/信任 | ✅ 规则表+三态+shell 扫描+项目信任 | 组织级 policy（多机器统一策略） |
| 项目指引 | ✅ AGENTS.md 分层 | `instructions` glob/URL、热更新 |
| 技能/命令 | ✅ Prompt 模板 + Skills | HTTP catalog（远程技能分发） |
| 上下文管理 | ✅ 压缩+context_edit+分支 | — |
| 撤销/快照 | ✅ 快照+undo/redo+时间线 | — |
| 并行 | ✅ 多会话+worktree | **subagent（后台子会话）** |
| 工具面 | ✅ 8 内置+MCP local | **Code Mode、browser、image/question** |
| 用量/费用 | ✅ 每请求+定价表 | — |
| 主题 | ✅ dark/light/system | — |
| 更新 | ✅ 签名机制 | 渠道与证书（外部） |
| 生态 | ✅ MCP local stdio | **远程 MCP（OAuth/资源/提示）、TS 外部插件** |
| 附件 | 图片+文本内联 | read 工具读 PDF、大图缩放 |
| 多端 | Windows 桌面 | CLI/TUI/Mobile/Web/SDK（**结构性，不做**） |

---

## 阶段 A：高频价值，低成本（建议立即做）

### A1. ✅ `question` 工具 —— 让模型能主动问用户（**已完成 2026-11-12**）

**差距**：OpenCode 有 `question` 工具；本项目模型只能「在回复文本里问」，用户答完还要手动粘贴。
项目已有**三态确认模态 + FIFO 队列**（`ConfirmDialog` + `confirmQueueRef`），
这正是「模型 ↔ 用户」双向交互的现成基础设施。

**设计**：
- 新增内置工具 `question`：
  ```json
  { "question": "选哪个方案？", "choices": ["A：乐观锁", "B：分布式锁"] }
  ```
- Go 侧：`executeTool` 命中 `question` 时走确认通道（复用 `tool:confirm` 队列，action=`question`），
  用户的**选择**作为 tool result 返回模型——模型据此继续，**不中断轮次**。
- 前端：`ConfirmDialog` 按 `action==='question'` 渲染为**按钮组**而非 allow/reject。
- 权限：`question` 永不弹权限框（它是模型问用户，不是危险操作），但**计入确认队列串行**。

**验收（实机完成）**：
- 工具注册（`ToolDefinition`）与分派（`executeToolCtx`）就位；`sessionID` 穿透 `executeToolBatch`/`runSingleTool`（事件路由用）
- 前端 `QuestionDialog`：选择按钮组 + 开放回答 + 倒计时 + 跳过；与 ConfirmDialog **互斥渲染**（先答确认再答问题）
- 实机（真实网关）：模型按指令调用 question → 弹窗渲染三个选择按钮 + 倒计时；用户未点击时 **240s 超时降级生效**——
  模型在后续 reasoning 中明确收到并理解「用户没在 240 秒内回答…工具说请基于已有信息继续」，随即自行发起新工具调用继续本轮
- 未点击场景下 DB 无新 assistant 消息是**正确行为**（append-only：工具结果不落 messages 表）
- 测试 `toolquestion_test.go` 7 例：无 UI 降级、已取消降级、空问题、choices 数组/字符串、注册表回填、降级不伪装回答
- 绑定：`question:ask` / `question:answer` 事件（16 个事件）、`RespondQuestionAnswer`（107 Methods）'

### A2. ✅ 附件扩展：PDF 文本提取 + 大图缩放（**已完成 2026-11-12**）

**差距**：OpenCode 的 read 支持 PDF ≤20MiB、图片自动缩放；本项目附件只有图片 base64 + 文本内联。

**设计**：
- PDF：纯 Go 提取文本（`github.com/ledongthuc/pdf`，无 CGO），>20MiB 拒绝并提示。
  提取文本走**附件内联**路径（与 .txt 同），不改 read 工具签名。
- 大图：>4MiB 的图片附件在**写入附件前**缩放（Go `image` 标准库 + golang.org/x/image/draw，
  长边 2048px），避免 base64 撑爆上下文。
- 验收：带 PDF 附件提问内容；>4MiB 图被自动压缩且可正常问答。

### A3. ✅ `instructions` glob（**已完成 2026-11-12**）

**差距**：OpenCode 的 AGENTS.md 支持 glob 与远程 URL 注入；本项目只有固定文件名分层发现。

**设计**：`settings.go` 增 `instructionGlobs []string`（项目级 `.deepseek-desktop/config.jsonc` 或全局
config 均可配）；`agentsGuidance` 在分层发现之后按 glob 追加命中文件（同样 ≤5 个上限、≤2MiB）。
URL 注入**不做**（需网络拉取+缓存+信任问题，价值低于风险）。

---

## 阶段 B：高价值，中成本（下一个迭代）

### B1. ✅ Code Mode —— JS 沙箱聚合工具调用（**已完成 2026-11-12**，见 ANALYSIS §P46）

**差距**：OpenCode 有 Code Mode（QuickJS 跑 JS，`Promise.allSettled` 并行调工具）；
Pi 有 `codemode`（默认关）。价值：模型一次写一段脚本完成「10 个文件的批量重构」，
而不是 10 轮工具调用——**轮数与 token 都省一个量级**。

**设计**：
- 引擎：**goja**（纯 Go、无 CGO、MIT、维护活跃）。沙箱边界：不注入 `fs`/`net`/`process`，
  只注入 `tools.call(name, args)` 与 `log()`；脚本超时（默认 60s）与输出上限（复用 `spillToolOutput`）。
- 工具定义：`codemode`（默认关，settings 开关），脚本结果作为 tool result 回填。
- 与 P1-1 每文件队列**天然协同**：goja 是单线程，但 `tools.call` 内部走既有 mutation queue——
  并行安全由现有层保证，沙箱层无需重复设计。
- 安全：脚本明文随消息持久化（审计）；`tool_call` 钩子对 codemode 内部的每次工具调用同样生效
  （需在 `tools.call` 实现里穿过 hook dispatcher）。

**风险**：goja 的 ES6 支持有限（`Promise` 有，部分新语法无）——文档明确「支持子集」即可，
Pi 的 codemode 也只是 QuickJS 子集。

### B2. ✅ subagent + agent teams —— 后台子会话（**B2a 单层 + B2b 团队均已完成 2026-11-12**）

**差距**：OpenCode 有 primary/subagent 与后台子会话；Pi 明确不做（README「skips sub-agents」）。
**判断**：这是四支柱④「可并行」的自然延伸——现在只能「多会话并行」，还不能「一个会话派生
子任务后台跑」。做它是**从「多会话并行」到「真并行 agent」的最后一步**。

**设计**：
- 数据：subagent = 一个**真实会话**（复用全部现有基础设施：树/压缩/undo/权限），外加
  `sessions.parent_session_id`（schema v13）。`status` 是运行时状态，**不落 DB**（见验收段）。
- 运行时：`RunRegistry` 已按会话隔离、上限 3——subagent 直接占用配额，无需新运行时。
- 工具：`spawn_agent(prompt, worktree?: bool)`：创建子会话、注入 prompt、启动 run、
  立即返回子会话 ID；父会话可继续对话。`agent_status(id)` 查询、`agent_result(id)` 取结果
  （阻塞至 settle，带超时）。
- worktree：subagent 默认启用隔离（P5-4 现成）——「并行改文件互不覆盖」的承诺由它兑现。
- UI：侧栏 subagent 会话带「↳」徽标 + 面板查看父子关系；完成后父会话收到 `agent:settled` 转发的通知。

**风险**：父会话模型可能滥派 subagent（token 成本）——上限沿用 MaxConcurrentRuns + 每轮 spawn 上限（2）。

**B2a 验收（代码 + 测试完成）**：
- 数据：`sessions.parent_session_id`（**schema v13**）+ v12→v13 渐进迁移；`Session.ParentSessionID`
  从一开始就同步 **Export/Import**（P36 教训的直接应用，回归测试 `TestSubagentParentSurvivesExportImport`）
- 运行时：子代理 = 真实会话，复用 `RunRegistry` / worktree / 压缩 / 权限；`SpawnSubagent` 立即返回 childID，
  后台 goroutine 跑 `streamChat`；`SubagentStatus` / `SubagentResult` / `ListSubagents` / `CancelSubagent` 绑定
- 工具：`spawn_agent(prompt, worktree?)` / `agent_status(id)` / `agent_result(id)`，
  条件准入（设置 `subagentEnabled`，默认关）；设置面板开关 + 侧栏「↳」徽标
- **单层约束**：`streamChat` 读 DB 的 `parent_session_id`，子会话不发 subagent 三件套
  （重启后仍生效）——测试用 mock 网关截获请求体，验证父含 spawn_agent、子不含但仍有普通工具
- 通知：`subagent:settled`（18 个事件）→ 父会话收到完成/失败/取消提示
- **三个实测坑**：① `streamChat` 只发事件不落库 assistant（前端 finalizeStream 才落），
  子代理没有前端 → 必须自己收 `chat:delta` 并补落库；② Wails `Event.Emit` **异步分发**，
  退订/排空都必须在 goroutine 内、`streamChat` 返回之后做（放外层 defer 会从「偶发失败」变「必失败」）；
  ③ `getSubagent` 必须返回**值副本**而非指针，否则与 `setSubagentState` 构成数据竞争（`-race` 实测捕获）
- 配额闸门：每父会话同时最多 2 个运行中（`maxRunningSubagentsPerParent`），超限在建会话**之前**拒绝（不留孤儿会话）；`RunRegistry` 全局 3 是第二道闸
- 13 个测试（`subagent_test.go`）：迁移、导出/导入、单层、端到端、失败、取消、事件、参数校验、列举、配额
- 全量门禁：`go vet` / `go test ./...` / `go test -race ./...` / bindings(122 Methods/70 Models/18 Events) /
  `tsc --noEmit` / vitest 46 / vite build / `go build` 全部通过

**B2a 偏离设计文档的决策（如实记录）**：
- `agent_result` 做成**非阻塞轮询**（文档写「阻塞至 settle，带超时」）。理由：对话是流式可中断的，
  阻塞式 API 会让「取结果」变成不可取消的操作；轮询 + 状态可见更安全，模型可自行决定何时再查。
- 单层约束用 **DB 父子关系**判定而非内存标记：重启后约束依然成立，且不需要引入新的全局状态。

#### B2b agent teams 验收（代码 + 测试完成）

**设计**：团队 = 调度器 + N 个**真实子会话**（复用 B2a 全部基础设施），**零 schema 变更**。
团队是运行时概念（重启后「某团队正在跑」没有意义），成员本体在 DB 里、
父子关系 `parent_session_id` 保留了历史——因此沿用 B2a 的内存注册表 + 终态钩子，
不新增表，也就不用为导出/导入保真再打补丁（P36 的教训）。

- 工具：`team_create(goal, tasks[])` / `team_status(id)` / `team_results(id)` /
  `team_cancel(id)`，条件准入（设置 `teamEnabled`，默认关）；设置面板开关 + `TeamPanel`。
- **共享目标注入**：每个成员 prompt = goal + 自己的 task + 「只专注自己的任务」说明；
  **不**把其它成员的结果互相注入（避免 N² 上下文与互相等待），汇总由调度器做。
- **有界并发**：一次最多 8 个成员、同时最多 2 个运行；成员 settle 后放行下一个。
  自己限流而不依赖 `RunRegistry` 的排队（槽位排队会让团队失去顺序控制）。
- **汇总确定性**：结果按任务 Seq 排序，与完成先后无关（测试用慢/快请求验证）。
  全部成功 → `done`，有失败 → `partial` + `failedCount`。
- **单层约束**：团队成员是子代理（`parent_session_id` 非空），自动继承 B2a 约束——
  看不到 `spawn_agent` / `team_create`（测试截获请求体的 `tools` 字段验证）。
- **通知收敛**：成员不逐个发 `subagent:settled`（`Notify=false`），由 `team:settled`
  统一通知父会话（bounded output：载荷只带计数与终态，明细走 `team_results`）。
- **终态 first-wins**：取消与 goroutine 失败路径会竞争（取消同步、失败要等 ≥120ms
  排空 delta），`finalizeSubagent` 改为「只有非终态才改写」，让取消稳定胜出。
- 13 个测试（`team_test.go`）：参数解析、目标注入、端到端、汇总确定性、部分失败、
  取消、单层约束、上限、first-wins、事件、工具校验、bounded output。
- 全量门禁：`go vet` / `go test ./...` / `go test -race ./...`（团队测试 `-count=5 -race`
  另跑）/ bindings（127 Methods / 72 Models / 19 Events）/ `tsc --noEmit` /
  vitest 46 / vite build / `go build` 全部通过。

**B2b 偏离 DSH 的决策**：
- 不做 agent 之间的消息传递 / 共享黑板：每个成员独立工作，结果由调度器汇总。
  DSH 的 `experimental-agent-team` 有更深协作语义；本项目以「可并行 + 确定性汇总」
  为边界，避免把 N² 上下文与互相等待引入桌面单进程。
- 汇总**只在内存**做，不写父会话历史（保持 append-only）。
### B3. ✅ 项目级 `config.jsonc`（**已完成 2026-11-12**）

**差距**：项目级目前只有**目录式资源**（AGENTS.md/prompts/skills/permissions），
没有统一的项目配置文件（instructionGlobs、默认模型覆盖、tool 开关等项目级表达）。

**实现（已完成）**：
- **状态**：`sessions.plan_mode`（schema v12），随会话持久化（重启/导出导入都保住——
  P36 的教训直接应用：导出/导入从一开始就带上该字段并有回归测试）。
- **开关**：`/plan`（进入）/ `/plan off`（退出）+ composer 徽标按钮。
- **指引注入**：开启时每个模型请求注入「只调研与规划、不得改动」的指引，
  明确列出**允许**的动作（读/搜索/只读命令/提问）——否则模型会把
  「不做改动」理解成「什么都不做」。
- **`exit_plan_mode` 工具**（条件加入工具集）：计划须为 markdown 且以 `# 标题` 开头；
  提交后前端弹审阅窗 → 批准 = 退出计划模式并开始执行；保留 = 带反馈回到模型修订。
- **与 DSH 的差异**：DSH 用会话日志投影（projection），本项目用一列 DB 状态——
  语义等价、实现更轻。

**验证**：
- ✅ 实机闭环：`/plan` → 徽标出现 → 提交计划 → 审阅窗渲染（标题取自 `#` 标题）
  → 批准 → `plan_mode=0` **且徽标立即消失**；重启后状态正确恢复。
- ✅ 9 个 Go 测试：迁移、往返、**导出/导入保真**、指引注入、参数校验、
  非计划模式拒绝、工具条件准入、标题提取、审阅回填通道。
- 🐛 **实机抓到并修复**：批准后端已关闭，但前端徽标没更新（只调了后端没更新本地状态）
  —— 典型的「状态双写只写了一边」。

**设计**：`.deepseek-desktop/config.jsonc`'——字段是 `Settings` 的**子集**（白名单：
instructionGlobs / toolOutput / retry / compaction / model），全局 config 与项目 config **浅合并**
（项目覆盖全局）；需项目信任才生效（与 `.agents/*` 一致）。`$schema` 文件随 exe 分发。
热重载**不做**（每轮重读已等价，P3-3 已验证该取舍）。
**B3b 验收（代码 + 测试完成）**：
- 文件：`<工作区>/.deepseek-desktop/config.jsonc`，JSONC（行/块注释；字符串里的
  `http://` 与 `//` 正确保留——手写状态机而非正则；未闭合块注释吞到尾；换行保留使错误行号不漂移）。
- **白名单在类型系统里可见**：`projectConfig` 结构体刻意不复用 `Settings`——
  「从 Settings 挑字段」会让未来新增的敏感字段默认漏进项目配置。
  白名单内：model / instructionGlobs / toolOutput / retry / compaction /
  subagentEnabled / teamEnabled / codeModeEnabled。
  **白名单外（测试逐一断言）**：apiKey / baseURL / useGateway / mcpServers /
  sandboxAclEnabled / persistentShellEnabled / useTools——恶意仓库不能借
  config.jsonc 把请求打到自己的服务器，也不能静默关沙箱。
- **信任门槛**：未信任工作区里别人提交的配置不生效（与 prompts/skills/permissions 一致），
  degrade-not-block 不报错。数值钳制与全局 SaveSettings 同规则（0/负数/超限）。
- **合并顺序**：default ← global ← project ← request-override。
  实现方式：`wrapProjectSettings` 在 scoped override 存在时把项目层插到 scoped 的
  **base 之内**（第一版包在外面的顺序是错的，测试抓到后修正）。
- **P32 缺陷在包装层复发并修复**：`resolveChatEndpointFor` 对 `*scopedSettings`
  的硬类型断言在包装后失效，`ScopedBaseURL` 丢失会让网关探测覆盖用户的临时地址；
  改为 `scopedBaseURLMarker` 接口 + 包装层透传，回归测试覆盖。
- **`$schema` 随前端分发**（`schemas/project-config.schema.jsonc`），编辑器有补全。
- 11 个测试（`projectconfig_test.go`）：注释剥除、解析钳制、浅合并无副作用、
  信任门槛、解析失败降级、文件不存在、白名单硬边界、合并顺序（override 赢项目）、
  P32 回归、端到端（真实 streamChat 请求体带项目模型名）。
- 全量门禁全过（vet / test / race / bindings / tsc / vitest 46 / vite / build）。

---

### B4. ✅ schedule / jobs —— 定时任务（**已完成 2026-11-12**）

**差距**：DSH 有 `dsh-schedule`（cron 式调度，模型可创建）与 `dsh-jobs`（长任务后台化）。
本项目 RunRegistry + subagent/team 已覆盖「长任务后台跑」，B4 只补「到点触发」。

**B4 验收（代码 + 测试完成）**：
- 数据：`scheduled_jobs` 表（**schema v15**）—— 作业必须**重启后仍生效**
  （与 subagent/team 的内存注册表相反：定时任务的全部意义就是「人不在时也跑」）。
  这是 §P34「状态归属」判别式的第三次应用（todos 表 → subagent/team 内存 → 本项回 DB）。
- 触发类型三种：`once`（Unix 毫秒时间戳或 delayMinutes）/ `daily`（HH:MM）/ `interval`（每 N 分钟）。
  **cron 表达式刻意不做**（攻击面与测试面，三种类型已覆盖「每天检查构建」「每 30 分钟巡检」；
  有真实需求再评估）。`dsh-jobs` 长任务后台化由 RunRegistry + B2a/B2b 覆盖，不重复造。
- 到点行为：prompt 作为一条**用户消息**落库到 owner 会话 + 跑一轮 streamChat ——
  复用权限确认/压缩/快照/usage 全部基础设施，结果就是普通会话历史。
  先推进 DB（last_run/next_run/run_count）再异步执行（at-most-once，崩溃不重跑）。
- **错过补跑**：应用关闭期间错过的触发只补最近 24h 内的一次性作业
  （防 stampede：关 3 天不补 3 天的 daily，daily/interval 只推进 next_run）。
- **max_runs 用完立即停用**：不能等下次到点才查——interval 作业的 next_run 在
  一分钟后，等下次才查会让「用完即停」晚一整轮（测试抓到的第一版缺陷）。
- 工具：`schedule_create / schedule_list / schedule_cancel / schedule_resume / schedule_delete`，
  条件准入（`jobEnabled` 默认关）；列表只回本会话名下（bounded output，prompt 全文不回显）。
- 会话删除级联删作业（owner 没了作业只会永远失败）。
- **三个实测抓出的问题**：① 补跑窗口比较用 `time.Duration`（纳秒）对毫秒时间戳——
  差 10⁶ 倍，永远不停用（debug 日志抓到）；② `Scheduler.Stop` 未启动路径双重解锁
  （`sync: unlock of unlocked mutex` panic）；③ `clampInt(99,0,23,9)` 钳到 23 不是 9
  （测试预期写错——99 越界钳到上界而非默认值）。
- 11 个测试（`scheduler_test.go`）：参数校验、nextRun 计算（跨天/缺省/钳制）、
  持久化往返、级联、端到端（真实 tick 触发 + 结果落库）、max_runs、过期窗口、
  **重启后作业仍在**、工具校验与 bounded output、Stop 幂等。
- 全量门禁全过（vet / test / race / bindings 140 Methods / tsc / vitest / vite / build）。

**B4 偏离 DSH 的决策**：不做 cron 表达式（三类型够用）；不做 jobs 后台化（已有）；
触发即「发一条消息」而非独立进程——安全模型简单（一切走既有权限门禁）。
## 阶段 C：生态扩展，依赖外部或较大改动（排期视需求）

### C1. ✅ 远程 MCP（Streamable HTTP + OAuth PKCE + Resources/Prompts）（**已完成 2026-11-13**）

MCP local stdio 已完成。远程补三块：Streamable HTTP 传输 + OAuth（PKCE）令牌管理 +
Resources/Prompts 两类能力面。**依赖**：需要一个真实远程 MCP server 做验证（可自建）。
**暂缓决策（2026-11-12）**：OAuth(PKCE) 需要浏览器回调 loop（桌面应用里要起本地
redirect server），且 Streamable HTTP + Resources/Prompts 都需要一个**真实的远程
MCP server** 才能验证——C1 自标「依赖外部验证环境」。与 C3 同一逻辑：
**无法闭环验证的功能不做**，避免「写了但没人能确认它能用」。C2（外部插件）
用 Go 编译的 mock 插件即可全链路自测，所以先做 C2。C1 待有真实远程 server
（或决定自建一个常驻测试 server）再启动。
**C1 验收（2026-11-13 完成——「暂缓」的前提被解决）**：
此前暂缓的理由是「需要一个真实远程 MCP server 验证」。破局方式：
**mock 远程 server + mock OAuth AS 全部用 httptest 实现**——PKCE 的
verifier/challenge、state、回环回调、token 刷新、会话过期、SSE 响应形态
全部可断言（与 B2a mock SSE 网关、C2 mock 插件同一策略：外部依赖用
协议对等物替代，验证客户端侧行为）。

- **传输**：`mcphttp.go`——Streamable HTTP（MCP 2025-03-26）：
  POST + `Mcp-Session-Id` 会话头；响应可为 application/json 或 SSE 帧序列
  （取第一个带 result/error 的 data 帧，心跳/通知跳过）；
  通知 = POST 无 id + 202 Accepted；**404 会话过期 → 重置 + 重新 initialize 重试一次**；
  401 → 有 token store 时自动 refresh 一次，否则明确报错。
  `MCPServerConfig` 加 `URL` 字段（URL 非空 = HTTP 传输，与 Command 互斥）；
  sanitize 放行 URL 型服务器；registry 按配置分派传输，`ToolDefinitions`/`Tools`
  合并两种服务器的工具清单。
- **OAuth**：`mcpoauth.go`——Authorization Code + **PKCE S256 必用**（公开客户端）+
  32 字节随机 state（CSRF）+ 127.0.0.1 随机端口回环回调（只收一次 code、10 分钟超时）
  + token 落盘 `mcp-tokens/<安全化server名>.json`（0600，**路径穿越防护**——
  server 名映射成 [a-zA-Z0-9-_]，`../../evil` 测试断言）+ refresh 流程。
  client_id 显式配置（DCR 动态注册不做——需要 AS 支持，与自托管网关的真实形态不符）。
- **Resources/Prompts**：按配置（`exposeResources`/`exposePrompts`）把服务器的
  资源/提示模板暴露为逐项只读工具（`read_resource_<name>` / `get_prompt_<name>`，
  各上限 32 个防工具清单爆炸）；调用经客户端的 refTable 路由回
  `resources/read`（URI）/ `prompts/get`（模板名 + arguments）。
  **为什么逐项工具而非元工具**：模型看得到清单才会用（progressive admission）。
- **刻意不做**（与 C1 原文一致）：resource 订阅（list+read 覆盖只读场景）、
  sampling、进度回调、动态客户端注册。
- **两个实测抓出的问题**：① mock server 的会话登记用了错误的键
  （initialize 请求自带的空会话头而非响应下发的新会话头）——首个 tools/list
  永远 404。这恰是**真实客户端会遇到的同类问题**，修 mock 的过程把
  会话语义吃透了。② registry 的 `ToolDefinitions` 只遍历 stdio 服务器表，
  HTTP 服务器的工具进了 byTool 却不出现在工具清单（测试抓到）——
  加 `httpServers` 遍历 + `storeTools` 缓存。
- 10 个测试（`mcphttp_test.go`）：JSON/SSE 解析、HTTP 传输端到端、会话过期重试、
  **OAuth 全链路**（PKCE 校验 + 回环回调 + token 持久化往返 + 刷新）、
  401 自动刷新重试、Resources/Prompts 暴露与调用、registry 集成
  （工具集含 remote 的 3 个工具 + 调用走 HTTP）、sanitize 放行 URL 型、
  token 路径穿越防护、token 文件落盘。
- 全量门禁全过（vet / test / race / bindings 142 Methods / 74 Models / tsc /
  vitest 46 / vite / build）。

**真实第三方 server 联调（2026-11-13 完成，P52 边界项闭环）**：
联调对象是**官方参考实现** `@modelcontextprotocol/server-everything` 的
streamableHttp 模式（Anthropic 维护、官方 TypeScript SDK 构建——非本项目 mock，
`npx -y @modelcontextprotocol/server-everything streamableHttp`，端点 127.0.0.1:3001/mcp）。
探针 `TestLiveRemoteMCP`（默认 SKIP，由 `scripts/verify-remote-mcp.ps1` 注入
MCP_LIVE_URL 启用）+ 联调脚本（起 server → 跑探针 → 回收）。

**联调结果：7 项全过**——真实会话 ID 下发、13 个真实工具（tools/list）、
echo 参数往返、7 个资源暴露为工具且调用成功、4 个提示模板调用成功、
**会话过期自动重初始化**、重初始化后连续多轮调用稳定。

**联调抓到并修复的真实协议差异**：
- 会话失效的真实形态是 **HTTP 400 + JSON-RPC -32000 "No valid session ID
  provided"**（官方 TS SDK），而非规范推荐的 404。客户端原本只按 404 处理
  ——真实联调立刻暴露。修复：400 与 404 都按「会话失效」处理（重置 +
  重新 initialize + 重试一次），`TestMCPHTTP400InvalidSession` 回归
  （mock 复刻官方 SDK 形态）。
- 这正是 P52 预判的「真实服务的边界行为只能联调发现」的第一次兑现：
  mock 写得再像，也只能覆盖**想象中**的边界；真实 SDK 的行为差异
  （400 vs 404）只能联调暴露。

**联调脚本的两个 PS 5.1 陷阱（复现 §P39 教训）**：脚本必须 UTF-8 **带 BOM**
（无 BOM 中文被当 ANSI → 语法解析失败）；`go test 2>&1 | Tee-Object` 在
-File 模式下会挂起（改 `*> $testOut` 落盘再回读）；HTTP 探活会被
JSON-RPC 错误体绊倒（改 TCP 连接探活）。

### C2. ✅ 外部插件（stdio JSONL，**已完成 2026-11-12**）

Pi 用 jiti 加载 TS。Go 侧等价物是**子进程插件**（stdin/stdout JSONL，类似 MCP）而非进程内 TS——
把 P5-1 钩子的六类事件经 stdio 暴露给任意语言写的插件。这是「把内部钩子体系升级为外部生态」，
与 OpenCode 的 TS 插件形态不同但能力等价。
**C2 验收（代码 + 测试完成）**：
- 形态：插件 = 用户显式配置的**本机可执行文件**（`settings.ExternalPlugins`），长驻子进程，
  单行 JSON 请求/响应（HookEvent JSON 视图 → `{"block":bool,"rewrite":string}`）。
  **极简协议而非 JSON-RPC**：插件作者不必实现 RPC 栈（与 MCP 的分工——MCP 暴露能力，插件暴露干预点）。
- 分发：`dispatchHook` 在内部钩子之后调用插件；**插件 Block 覆盖一切**（安全闸门最后说话），
  插件 rewrite 仅在内部未改写时采纳。失败降级为放行 + 记日志（degrade-not-block）。
- **安全**：项目级不可配置（config.jsonc 白名单里没有它——clone 仓库 ≠ 执行任意代码）；
  单次调用 5s 超时；连续 5 次失败自动停用（防日志风暴）；Shutdown 整树终止（复用 killProcessTree）。
- 生命周期：配置变更惰性应用——同配置沿用原进程、命令变更重建、移除即关闭（`enabledFor` 内建）。
- **三个实测抓出的产品缺陷**：
  ① `start()` 的 TOCTOU——只锁「检查 cmd==nil」不锁整个启动，8 个并发 dispatch 生成 8 个进程，
  只有最新的被登记，其余成**孤儿**（永不退出、Shutdown 杀不到、exe 句柄不释放）。
  `TestExternalPluginSerialDispatch` 抓到，改为整个启动持锁。
  ② `dispatchHook` 的 `!c.hooks.Enabled(name)` 提前返回——**空内部注册表的用户的外部插件
  永远不会被调用**。插件的分发不依赖内部钩子是否有注册者。
  ③ Windows 进程句柄异步释放：kill 后立刻删 exe 目录撞 "Access is denied"——Shutdown 等待
  `cmd.Wait()` + 缓冲；测试侧独立目录 + 重试删除（testing 包的 TempDir 清理时序不可控）。
- 10 个测试（`externalplugin_test.go`）：协议解析、真实子进程端到端（Go 编译的 mock 插件：
  block/rewrite/事件过滤）、超时降级、自动停用、配置生命周期（沿用/重建/移除）、
  分发语义（插件 Block 传导、内部 Block 优先、rewrite 采纳）、settings 往返、绑定校验、
  8 goroutine 并发 dispatch。全量门禁全过（142 Methods / 74 Models）。

**C2 与 OpenCode 的差异（如实记录）**：OpenCode 插件是进程内 TS（jiti 加载），
能访问完整 SDK；本项目是任意语言的子进程 + 极简单行协议——能力等价（干预点相同），
表达力较低（无 SDK 对象），但无运行时依赖（单 exe 不需要 Node）。

### C3. `browser` 工具（5+ 天）

WebView2 内做页面自动化有信任与复杂度问题；OpenCode 用的是外部浏览器。建议依赖
Playwright（需 Node 运行时）或暂不做。**列入「明确不做」更诚实**，除非出现真实需求。

---

## 明确不做（与既有取舍一致）

| 项 | 理由 |
|---|---|
| 多端（CLI/TUI/Mobile/Web/SDK） | 结构性：会拆掉单进程 Wails 优势，与「Windows 本地客户端」定位冲突 |
| Effect/Hono/Drizzle 技术栈 | 同上 |
| LSP | OpenCode V2 自己都没有（migrate-v1 原文），对标无意义 |
| 25+ formatter | 做「可配置 post-edit 命令」一个抽象即可（挂 P5-1 钩子已可达成） |
| URL 注入 instructions | 网络+信任复杂度 > 价值 |
| 配置热重载 | 每轮重读已等价（P3-3 验证过的取舍） |

---

## 排期总览

| 阶段 | 内容 | 预估 | 依赖 |
|---|---|---|---|
| **A** | A1 question 工具、A2 PDF+图片缩放、A3 instructions glob | **~2 天** | 无 |
| **B** | B1 Code Mode ✅、B2 subagent+teams ✅、B3 项目级 config.jsonc ✅、B4 schedule/jobs ✅ | **~9 天** | B2 可用 A 的 question |
| **C** | C1 远程 MCP、C2 stdio 插件、C3 browser（建议不做） | ~15 天 | 外部验证环境 |

A 完成后即可再跑 `combo-test.ps1` / `branch-test.ps1` 回归；B1/B2 各自需要新增专项实机脚本
（沿用 `scripts/lib/ui-harness.ps1`）。

---

## 与既有取舍的一致性

- **degrade-not-block**：question/codemode/subagent/team 失败均降级为「模型收到错误说明」，不中断轮次。
- **append-only**：subagent / 团队成员是新会话（树的新根），汇总只在内存做，不写父会话历史。
- **计量 = 实际发送**：subagent / team 成员 / codemode 的内部调用各自计量、各自落 usage。
- **权限语义**：codemode 内部的工具调用走既有权限判定；subagent 与团队成员的 worktree 写入沿用 P5-4 边界。
- **不引入会话级全局状态**：父子关系走 DB（schema v13），团队/子代理运行时状态在内存注册表里——
  遵守 ANALYSIS §P34 的「状态归属」判别式。团队刻意**零 schema 变更**（P48）。
