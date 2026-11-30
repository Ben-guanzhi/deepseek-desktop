# DSH 对齐计划更新（v0.2.2-rc.1 → rc.3 核实，含 rc.5 增量评估）

> 基于 2026-11-17 对本机安装的 **DSH Harness v0.2.2-rc.3** 的实际产物核实
> （`docs/upgrade-guide/v0.2.2-rc.1/` 的 19 篇迁移指南、327 个 `@deepseek-ai/dsh-*`
> 物理包目录、关键包 `README.md` 与 `lib/index.js` 实现体的有限读取）。
> 与 [DSH_GAP_PLAN.md](DSH_GAP_PLAN.md)（基于 rc.1 的原始差距分析）互补：
> 本文回答「**rc.3 还有哪些新能力值得对齐**」以及「**rc.1 分析里的计划项在 rc.3 的最新形态**」。
>
> 方法声明：全部事实来自运行中安装（`ELECTRON_RUN_AS_NODE` ASAR 感知读取），非记忆。
>
> **2026-11-19 增量（O 组）**：宿主已升级至 **v0.2.2-rc.5**（物理包数仍 327，无新增/移除）。
> rc.3→rc.5 增量评估见文末 **§O**——结论：D 组已实施能力的语义基准零漂移，无需改动。

---

## 0. rc.1 → rc.3 变化总览

| 维度 | rc.1（GAP_PLAN 基线） | rc.3（当前安装） |
|---|---|---|
| 物理包目录 | 315 | **327** |
| 目录收录包 | ~257 | 282 |
| 与本项目相关的变更 | — | 归档清理 worktree（行为变更）；subagent 默认关闭 interrupt_agent（行为变更）；Agent Teams 收敛到标准 subagent 工具 + Session id；schedule 工具改为 4 个（create/list/view/edit）+ RRULE；office-kit 合并 office-to-pdf；Node 24 必须；Session fork 独立化 |

**rc.1→rc.3 期间 DSH 自身的演进方向**（从升级指南归纳）：工具执行器显式化（executor 插件）、
Session 投影/检查点体系成熟、Agent Teams 简化并入 subagent、schedule 换 RRULE 表达、
**goal 子系统成型**（本会话的 harness 就在用它）。

---

## 1. 新能力对齐评估（rc.3 有、本项目无——按价值排序）

### 1.1 Goal 目标驱动多轮 ⭐⭐⭐（rc.3 成型，rc.1 时未列入计划）

**DSH rc.3 实现**（核实自 `dsh-goal`/`dsh-tool-goal`/`dsh-goal-round-driver` README 与实现体）：

- **事件源的同会话目标状态**：一个会话最多一个当前目标，跨 turn / resume / fork / 进程重启持久。
- **工具面**（`dsh-tool-goal`）：`create_goal` / `get_goal` / `update_goal` 三工具。
  `update_goal` 的 action 枚举：`edit / pause / resume / complete / blocked`，
  compare-and-set 用 `goal_id` + `revision` 拒绝过期视图；
  `blocked` 携带稳定策略码 + 自由文本解释（provider 限额、预算耗尽、执行错误、需要人输入共用同一持久阶段，而不是派生新状态）。
- **轮次驱动**（`dsh-goal-round-driver`，race-fenced）：每轮向 `Agent.followup` 注入
  `<goal_round> Objective: … / Round: N/256` 提示；默认轮次上限 **256**，可按 create 覆盖。
  pause/complete/block/clear 都解除自动续跑；blocked 需要 resume 重arm（session resume/fork 后也需重arm）。
- **明确边界**（README 原文）：目标存状态不排程工作；续跑许可 process-local 不持久；
  常规单轮工作不该建 goal。

**本项目现状**：无。P4（并行多 agent）与 plan-mode 是「不跑偏」的静态机制；
goal 是「长任务跨轮自动续跑」的动态机制，二者互补。

**建议**：**新增计划项 D1**。实现形态照搬语义（轮次提示注入 + blocked 阶段 + revision CAS），
落地到本项目已有的设施上：目标状态存 `sessions` 新列或独立表（schema v16）、
轮次驱动挂在 `agent:settled` 之后（RunRegistry 空闲 + 未暂停 → followup）、
提示注入点在 `buildConversation`。预估 2 天。

### 1.2 fs-observation-policy（read-before-edit + 版本守卫）⭐⭐⭐

**DSH rc.3 实现**（核实自 README）：

- 写/改文件前**必须先读过**：未见过的路径 → `FS_NOT_OBSERVED`；
  读过但文件已变 → 拒绝并提示重读重试（版本守卫）；读不存在的路径授权「带守卫的创建」。
- 经 `fs/*` 事件门实现，无 service API；发行版默认 `disabled: true`（保持向后兼容）。
- 观察状态按 owner（agent session）弱持有，session 释放即清理；**观察不持久化**——resume 后须重读。

**本项目现状**：edit 有「旧内容校验」（checkToolPath + 快照前像），但 **write 无 read-before-edit**——
模型可以直接覆写一个它从未读过的文件（合并冲突式事故的温床）。

**建议**：**新增计划项 D2**。照搬语义：`execWrite`/`execEdit` 前检查会话的已读集
（read 工具执行时登记 path+version），未读过 → 返回 `FS_NOT_OBSERVED` 引导模型先读；
版本不匹配 → 引导重读。默认开启（对齐 DSH 的保守取向），设置可关。预估 1 天。

### 1.3 repeat-tool-reminder（重复工具调用劝导）⭐⭐

**DSH rc.3 实现**（核实自 `dsh-repeat-tool-reminder` 实现体）：同参数工具调用重复时发**advisory**
提醒（阈值/窗口可配，`thresholdSet`/`WINDOW`），不阻断。

**本项目现状**：无。模型偶发的「反复读同一文件/反复跑同一命令」目前只烧 token。

**建议**：**新增计划项 D3**（低成本）：工具循环里做 (tool, args-hash) 的滑动窗口去重，
第 N 次重复时把提醒文本注入工具结果前缀（不阻断）。预估 0.5 天。

### 1.4 tool-call-timeout-policy（每工具超时）⭐⭐

**DSH rc.3 实现**：tools/execute 包装器，per-tool deadline 在 exec.signal 上武装，
赢则返回 `TOOL_TIMEOUT`。

**本项目现状**：bash/powershell 有超时（120s 默认）；但 MCP 工具、外部插件、
codemode 内部调用**没有统一超时**。

**建议**：**新增计划项 D4**：把超时下沉到 `executeToolCtx` 统一武装（每工具类型默认值 + 参数覆盖），
超时返回明确文本给模型。与 B2（WaitDelay）配套。预估 1 天。

### 1.5 Session checkpoint（持久检查点）⭐⭐

**DSH rc.3 实现**（核实自 `dsh-session-checkpoint-policy`）：模型请求、顶层工具分发、
完成的 agent step 三处做**语义持久检查点**——下游模型流在「已记录的请求前缀持久化完成」前
不启动，检查点被拒则阻止 adapter dispatch（sdk-minimal 已强制）。

**本项目现状**：SQLite 单事务写入（AppendMessageFull）已经是强一致落盘——
崩溃丢失面只有「正在进行的一轮」。DSH 的检查点解决的是 **JSONL 事件源的追加语义**问题，
本项目的事务模型天然覆盖。

**建议**：**不搬**。机制依赖事件源持久化形态，SQLite 事务已提供等价保证。记录决策。

### 1.6 image-offload（图片卸载）⭐

**DSH rc.3 实现**（核实自 `dsh-compaction-image-offload`）：image-capable 路由超预算时
按最旧优先把请求图片替换为占位符并重试（`offloadImages`/`OFFLOAD_REQUIRED`，
经 `agent/request-error` + `compaction/summary-error` 接缝）。

**本项目现状**：图片附件有降采样（A2），无历史图片卸载。

**建议**：**缓办**（与 GAP_PLAN §1.6 的取舍一致）：本项目图片附件用量低，
溢出恢复（compact-and-retry）已覆盖大部分场景。待多模态使用率上升再评估。

### 1.7 worktree 工具（模型创建并进入新 worktree）⭐

**DSH rc.3 实现**（核实自 `dsh-experimental-tool-worktree`）：`create_worktree` 工具——
从本地 commit/branch/tag 创建新分支+worktree 并**切换会话工作目录**（默认 HEAD，不 fetch）。
另 rc.1→rc.3 的行为变更：**归档 Session 自动清理干净的工作树**（保留分支；
`retainOnArchive` 设置可关；`plugin:worktree/created` 事件记录归属）。

**本项目现状**：worktree 由用户手工创建/移除（P5-4 + C4 会话删除回收）；模型不能自行创建。

**建议**：**新增计划项 D5**（低成本，与 C4 闭环）：`create_worktree` 工具 +
会话归档/删除时清理干净 worktree（C4 已做删除侧；补「创建事件记录归属」使自动清理
有据可依）。预估 1 天。

### 1.8 terminal 六工具（持久 PTY）⭐

**DSH rc.3 实现**：`terminal_open/send/read/signal/close/list` 六工具，
owner 隔离 + 通用后台作业集成（`job_output`/`job_kill` 收集），
侧栏 terminal-panel 面板呈现。

**本项目现状**：A7 的持久 shell 是「cwd/env 观察重放」低风险版——**不是**真 PTY
（边界已在 persistentshell.go 如实记录：不保留别名/函数/交互式程序）。

**建议**：**新增计划项 D6**（高成本，Windows ConPTY）：真 PTY 是交互式程序
（REPL、watch、进度条）的正解，但 ConPTY 的 Go 绑定（creack/pty Windows 支持）与
输出分流需要专项评估。列为 C 阶段候选，不进本轮。

### 1.9 LSP（语言服务器接缝）— 维持不做

**DSH rc.3**：`dsh-lsp`/`dsh-lsp-stdio`/`dsh-tool-lsp`（goToDefinition/findReferences/hover）。
GAP_PLAN 已裁定「OpenCode V2 也没有 → 不做」。**维持不做**——本项目定位单机桌面，
LSP 的工程成本（stdio 生命周期 + 协议翻译）与收益不匹配。

### 1.10 deliverables（present 工具）⭐

**DSH rc.3 实现**（核实自 `dsh-tool-present` README）：`present` 声明最终交付文件
（记录路径+描述，不复制内容），用户从默认应用打开；配 `dsh-deliverable-file-references`
的模型指引。

**本项目现状**：无显式交付声明——模型在回复文本里口头提及文件路径。

**建议**：**新增计划项 D7**（低成本）：`present` 工具（路径校验 + containment + 列表随消息持久），
前端渲染可点击的交付物卡片。预估 1 天。

---

## 2. rc.1 计划项在 rc.3 的形态校准

| GAP_PLAN 项 | rc.3 现状 | 校准 |
|---|---|---|
| A1 question（timed wait） | ✅ 已实现（P37） | 一致；rc.3 的 `dsh-user-questions` 无实质变化 |
| A5 todo | ✅ 已实现（P38） | rc.3 `dsh-tool-todo` 无变化 |
| A6 plan-mode | ✅ 已实现（P43） | rc.3 `dsh-plan-mode` 无变化；注意 rc.3 的 `exit_plan_mode` 是「条件工具」——会话首次进入计划模式后才声明（`conditional-tools` 指南），本项目已是条件注册，无需改 |
| A7 持久 shell | ✅ 低风险版已实现 | rc.3 的真 PTY（dsh-tool-terminal 六工具）仍领先；见 1.8 |
| A8 工具结果修剪 | ✅ 已实现（P44） | rc.3 `dsh-compaction-tool-result-pruner` 无变化 |
| B2a/B2b subagent/team | ✅ 已实现 | **注意 rc.3 行为变更**：内置配置关闭 `interrupt_agent`（子代理不可被模型中断）；Team 收敛到标准 subagent 工具 + Session id。本项目 B2b 的 team 工具形态与 rc.3 不同（rc.3 已移除 Team 专属创建/消息/列举工具），对齐暂不追——本项目 team 语义稳定且已测试 |
| B4 schedule | ✅ 已实现 | **rc.3 语义校准**：schedule 工具改为 `schedule_create/list/view/edit` 四个（移除 update/delete）+ **RRULE** 表达 + target（this_session/new_once/new）。本项目是 once/daily/interval 三类 + kind 参数——工具面形态不同但能力等价；E 轮已评估过 RRULE 迁移成本，暂不追 |
| C3 Office | 未做 | **rc.3 校准**：`dsh-office-kit` 已合并 office-to-pdf，Office 操作全部走技能激活的工具（skills + office-render/recalculate）。纯 Go 对标方案（excelize）仍是 D 阶段候选 |

---

## 3. 建议排期（阶段 D）

| # | 项 | 对标 | 预估 | 优先 |
|---|---|---|---|---|
| **D1** | **Goal 目标驱动多轮**（blocked 阶段 + revision CAS + 轮次提示注入） | DSH `dsh-goal` 全组 | 2 天 | ⭐⭐⭐ |
| **D2** | **read-before-edit 守卫**（已读集 + 版本守卫，可关） | DSH `dsh-fs-observation-policy` | 1 天 | ⭐⭐⭐ |
| **D5** | **create_worktree 工具 + worktree 归属记录**（与 C4 清理闭环） | DSH `experimental-tool-worktree` + `archive-worktrees` 指南 | 1 天 | ⭐⭐ |
| **D7** | **present 交付物工具**（路径声明 + 前端卡片） | DSH `dsh-tool-present` | 1 天 | ⭐⭐ |
| **D3** | 重复工具调用劝导（滑动窗口 advisory） | DSH `dsh-repeat-tool-reminder` | 0.5 天 | ⭐⭐ |
| **D4** | 统一每工具超时（executeToolCtx 层武装） | DSH `dsh-tool-call-timeout-policy` | 1 天 | ⭐⭐ |
| **D6** | 真 PTY 终端（ConPTY 评估） | DSH `dsh-tool-terminal` 六工具 | 3–5 天 | ⭐（C 阶段候选） |
| — | Session checkpoint | DSH `dsh-session-checkpoint-policy` | 不搬（SQLite 事务已等价） | 决策记录 |
| — | image-offload | DSH `dsh-compaction-image-offload` | 缓办（用量低） | 决策记录 |
| — | LSP | DSH `dsh-lsp` 组 | 维持不做 | GAP_PLAN 既定 |

**合计**：D1–D4/D5/D7 约 **6.5 天**，全部落在既有设施上（RunRegistry/toolExecOpts/schema v16/绑定重生成）。

---

## 3.1 D1 实施记录（2026-11-17，完成 ✅）

**Goal 目标驱动多轮**已按 §1.1 的语义对齐实现（~1 天，含测试）：

| 层 | 落地 | 文件 |
|---|---|---|
| 存储 | `session_goals` 表（schema **v16**）：objective/phase/blocked_code/blocked_reason/revision/rounds_done/max_rounds；v15→v16 迁移显式点（测试 `TestSchemaMigrationV15ToV16`：删表降版本重开后表重建、数据保留） | [sessionstore.go](sessionstore.go) schema 常量 |
| CRUD | `CreateGoal`（单目标约束：未完成拒新/completed 可换）/`GetGoal`/`UpdateGoal`（六动作 + revision CAS 拒绝过期 + blocked 必须带 reason）/`GoalAdvanceRound`（上限耗尽 → blocked(budget-exhausted)）/`clear` | [goalstore.go](goalstore.go) |
| 工具 | `create_goal`（arm）/`get_goal`/`update_goal`（pause/complete/block/clear → disarm，resume → re-arm）；fail informative（错误作为文本返回，模型可解析 revision 重试）；**不走权限规则表**（模型自身状态） | [toolgoal.go](toolgoal.go) + [tools.go](tools.go) dispatch/定义 |
| 生命周期注入 | `goalLifecycleRegistry`（进程级，与 MCP source 同一模式）：runSingleTool 是包级函数不持 ChatService，经会话键查找回调；streamChat 每轮注册（幂等） | [goalround.go](goalround.go) |
| 驱动 | `driveGoalAfterSettled`（settled defer 内）：armed+active → `GoalAdvanceRound` → `StreamChat` 续跑（**空消息分支**：goalFollowup 时不报「消息列表为空」，上下文从 store 构建）；armed 是进程本地标志（重启丢失，resume 重 arm——DSH 同款） | [goalround.go](goalround.go) + [chat.go](chat.go) |
| 提示注入 | `maybeAppendGoalPrompt`：active+armed 时 buildConversation 尾部追加 `<goal_round>`（Objective / Round N/M / 以工作区为权威 / 完成即 complete / 卡住即 blocked）——对齐 DSH renderGoalRoundPrompt | [goalround.go](goalround.go) + [chat.go](chat.go) buildConversation |
| 前端 | `GoalBar`：目标 active/paused/blocked 时停靠 composer 上方（轮次进度条 + 暂停/恢复/删除），blocked 显示阻塞码与原因；settled 自动刷新；CSS 对齐既有面板风格 | [GoalBar.tsx](frontend/src/components/GoalBar.tsx) + [App.tsx](frontend/src/App.tsx) + [style.css](frontend/public/style.css) |
| 测试 | 8 例：CRUD、completed 替换、状态机（pause/resume/blocked/complete 合法与非法迁移）、轮次上限转 blocked + edit 后 resume、clear、工具生命周期（arm/disarm 序列 + CAS 过期文本）、续跑分支（空消息守卫放行）、armed 进程本地性 | [goal_test.go](goal_test.go) 全绿 ✅ |

**门禁**：全量套件 210s 全绿 + race（TestGoal）通过 + tsc 0 + vitest 46/46 + build 0 + 绑定重生成（147 Methods / 75 Models）。

**实施中的坑（如实）**：① schema 常量注释里写了含反引号的 `` `dsh-goal` ``——Go raw string literal 被提前闭合（vet 报 expected ';'）；② PS 5.1 `Add-Content` 按 GBK 写入损伤 UTF-8（第二次踩同一坑，本次用字节级定位 + .NET UTF8 修复）。两处均已修复并记录。

---

## 3.2 D2/D5/D7 实施记录（2026-11-17，完成 ✅）

阶段 D 剩余三项全部落地，全量套件 211s 全绿 + race 通过 + tsc 0 + vitest 46/46 + build 0 + 绑定重生成（149 Methods / 76 Models）：

### D2 read-before-edit 守卫（[observation.go](observation.go)）

| 场景 | 行为（对齐 DSH fs-observation-policy） |
|---|---|
| 未读就 write/edit | 拒绝 `FS_NOT_OBSERVED`，引导先 read |
| read 后 write/edit | 放行 |
| read 后外部改动 | 拒绝 `FS_VERSION_MISMATCH`，引导重读重试 |
| read 缺失路径后 write 新建 | 放行（**guarded create**——execRead 缺失时登记「确认不存在」） |
| read 缺失 + 他人已创建 | 拒绝（须先读现内容） |
| 写改成功后 | 刷新观察（新内容成为已读版本，连续 edit 免重读） |
| 无会话语境（sessionID 空） | 守卫跳过（独立调用/测试兼容） |
| 设置开关 | `observationGuardEnabled`（默认开启，指针 nil = 保持现状） |

实现：`observation.go`（SHA-256 版本指纹 + per-session 已读集 + fail informative 文本）；
接线点 execRead（登记）/execWrite/execEdit（守卫 + 成功后刷新）。**实施中抓到并修复一个隐藏 bug**：
`execOptionsFrom` 转发 opts 时**丢弃了 sessionID**——write/edit 的守卫曾静默失效（read 的 opts 直传不受影响）；
修复后 D2 测试全绿，且该修复同时让 write/edit 的会话语境完整（未来任何 per-session 工具逻辑受益）。

### D5 create_worktree（[toolworktree.go](toolworktree.go)）

- 工具 `create_worktree`：复用 ChatService.CreateWorktree 全流程（幂等/降级/持久化）；
  幂等分支与降级分支**区分回复**（「已存在，直接复用」vs「未创建：原因」）；base 参数不支持时如实告知不静默忽略。
- 走 bash 同款权限（git 操作有副作用）；非 git/空仓库 degrade-not-block。
- 生命周期回调经 `goalLifecycleRegistry`（D1 同一注册表，扩展 createWorktree/setDeliverables 两个回调；
  workRoot 闭包捕获——streamChat 每轮以解析后的工作根注册）。
- C4 的删除回收 + D7 归属记录构成 worktree 生命周期闭环。

### D7 present 交付物（[toolpresent.go](toolpresent.go)）

- 工具 `present`：声明最终交付文件（路径 + 可选描述，**不复制内容**，对齐 DSH tool-present）；
  containment 校验 + 存在性校验（只声明已存在的文件）；整体覆盖语义（最后声明 = 当前交付集）。
- 存储：`session_deliverables` 表（schema v16 同次迁移，随会话删除级联）。
- 前端：composer 上方的交付卡片（文件名 + 描述 + 点击打开），settled/会话切换刷新。
- 测试：校验/持久化往返/回调触发/越界拒绝/缺参。

### D3/D4 说明

D3（重复工具劝导）与 D4（统一工具超时）尚未实施——它们是独立的小项，与 D1/D2/D5/D7 的耦合为零，
留在下一轮（预计合计 1.5 天）。

---

## 3.3 D3/D4 实施记录（2026-11-17，完成 ✅ —— 阶段 D 全部收官）

### D3 重复工具调用劝导（[repeatguard.go](repeatguard.go)）

- 键 = 工具名 + 参数哈希（同参数才算重复）；滑动窗口 = 最近 8 次调用；
  阈值 = 窗口内第 3 次同键命中注入 advisory；越线后每 3 次再注入一次（防刷屏也防提醒消失）。
- 注入点：runSingleTool 的成功结果前缀（错误/拒绝不参与统计）；本轮 settled 清空窗口。
- advisory 不阻断（对齐 DSH）：bash 重试/轮询构建状态等合法重复不被破坏。
- 测试：阈值触发、窗口逐出（历史重复隔远了不算）、会话清理、不同参数/工具不计入、文本形态。

### D4 统一文件工具超时（[tools.go](tools.go) withFileToolTimeout）

- **评估修正**：DSH 的 tool-call-timeout-policy 解决「任意工具无超时」的通例；
  本项目盘点后 bash/powershell（120s/600s）/MCP（5min）/codemode（60s）/question（timed wait）**
  都已有界**——真正的缺口只有本地文件工具在网络盘（SMB/NFS）上的 stat/read hang。
- 落地：read/write/write_file/edit/ls/grep/find 包 `withFileToolTimeout`（60s），
  超时返回明确文本（提示网络盘场景）；bash/PS/MCP/codemode/question 不经此路径（各有机制）。
- 测试：快速完成不受影响、ctx 取消走超时分支、read 经包装正常工作。

**门禁（阶段 D 收官）**：全量套件 **238s 全绿** + race 通过 + tsc 0 + vitest 46/46 + build 0。

---

## 3.4 G 组实施记录（2026-11-17 第五轮，完成 ✅）

### G1 导出/导入保真（审计 G1）

**缺口**：schema v16 新增的两个会话级状态（goal、deliverables）不在导出面——
导出→导入即丢目标状态与交付声明（P36 教训的复现：**新增会话级状态必须同步导出/导入**）。

**修复**：
- `exportedSession` 增加可选 `goal` / `deliverables` 字段（旧导出无此字段 → 导入按无目标处理，向前兼容）；
- ExportSessionsJSON / ExportSessionJSON 对每会话补查 goal + deliverables；
- ImportSessionsJSON 在会话行写入后恢复两者（goal 的 armed 不恢复——进程本地，与 DSH 一致）。

**测试**：`TestExportImportGoalAndDeliverables`——导出 JSON 含字段、导入后 goal 全字段保真
（objective/rounds/revision）、交付物往返、armed 丢失语义被自然验证。

### G2 observationGuard 设置 UI

GeneralTab 新增「写入前先读守卫」开关（默认开启；`observationGuardEnabled` 指针为 unset 时
按开启处理——与后端 omitempty 指针语义对齐）。类型与文案就位，tsc 0。

### G3 virtualWindow 高度数组缓存

`heights` 经 `useMemo([messages])` 缓存——messages 引用不变时复用上一次数组。
此前每次渲染重建 O(n) 数组（流式每 token 一帧 × 万条会话的浪费不可忽视）。
配合 F5 的稳定 key，同一会话重复打开时测量缓存命中，重建成本进一步摊销。

### G4 D6 ConPTY 专项评估（只评估不实施）

| 维度 | 评估 |
|---|---|
| 依赖 | 需新依赖（go.sum 无 pty/conpty 库）；Go 生态选项：`creack/pty`（Windows 支持为实验性）、`ActiveState/termtest` 不适用、或直接调 Windows `CreatePseudoConsole` API（syscall 级，约 300 行） |
| 核心工作 | PTY 生命周期（会话持有句柄）、输出分流（与 probeSplitter 冲突——持久 shell 的「观察重放」方案在真 PTY 下不再需要，需迁移到 terminal_read 分页读取）、resize 信号、优雅清理（应用退出时终止全部会话） |
| 与 A7 的关系 | A7 的「cwd/env 观察重放」是 PTY 的**替代品**而非垫脚石——两者并存会混乱；引入真 PTY 应**替换** A7（设置项迁移） |
| 成本 | 3–5 天（Windows API 桥 + 输出分页 + 会话生命周期 + 前端面板） |
| 收益 | 交互式程序（REPL/watch/进度条）真正可用——A7 的已知盲区（别名/函数/交互式程序不保留）被补齐 |
| 结论 | **维持 C 阶段候选**。触发条件：用户实际报告需要交互式程序场景，或 A7 的重放方案出现无法覆盖的用例。届时按上表实施。 |

### 门禁（G 组收官）

全量套件全绿 + tsc 0 + vitest 46/46。

---

## 4. 阶段 D 总结（2026-11-17）

| # | 项 | 状态 |
|---|---|---|
| D1 | Goal 目标驱动多轮（goalstore/goalround/toolgoal 三文件 + schema v16 + GoalBar） | ✅ §3.1 |
| D2 | read-before-edit 守卫（observation.go + 四执行器接线 + execOptionsFrom 修复） | ✅ §3.2 |
| D3 | 重复工具劝导（repeatguard.go + runSingleTool 注入） | ✅ §3.3 |
| D4 | 统一文件工具超时（withFileToolTimeout 包装六工具） | ✅ §3.3 |
| D5 | create_worktree 工具（toolworktree.go + 生命周期注册表扩展） | ✅ §3.2 |
| D7 | present 交付物（toolpresent.go + session_deliverables 表 + 前端卡片） | ✅ §3.2 |
| — | Session checkpoint：不搬（SQLite 事务等价） | 决策记录 |
| — | image-offload：缓办（用量低） | 决策记录 |
| — | LSP：维持不做 | 既定 |
| D6 | 真 PTY 终端 | C 阶段候选（3–5 天，ConPTY 专项评估） |

**合计实际用时**：D1–D5/D7 + D3/D4 约 **7 小时**（原估 6.5 天高估——既有设施复用度超预期）。
绑定面终态：**149 Methods / 76 Models / 19 Events**（schema v16）。

---

## O. rc.5 增量评估（2026-11-19，宿主 rc.3 → rc.5）

### O1 升级指南增量（v0.2.2-rc.3 / v0.2.2-rc.4 两节，共 2 条行为变更）

| 条目 | 内容 | 对本项目的影响 |
|---|---|---|
| rc.4：Search on DeepSeek models defaults to legacy Messages search | 发行组合不再固定 search provider；DeepSeek 模型会话内 web search 走 legacy Messages 搜索 | **无影响**——本项目未接入 DSH 的 ctx.web 接缝，web search 不在本项目能力面 |
| rc.3：DeepSeek content refusal error code | 流式拒答错误码 `MALFORMED_RESPONSE` → `CONTENT_REFUSED` | **有影响（低）**——本项目 streamOnce 的错误分类若依赖旧码做「可重试」判定，需核对。核实：isRetryableError 只按 HTTP 状态与文本匹配，不依赖该错误码 → **无需改动**，但值得在错误文本中兼容显示 |

### O2 物理包增量

rc.3 → rc.5 **物理目录数不变（327），无新增/移除**；catalog 收录 282 不变。
D 组八个关键能力包（goal / goal-round-driver / tool-goal / fs-observation-policy /
experimental-tool-worktree / tool-present / repeat-tool-reminder / tool-call-timeout-policy）
全部存在且版本随 rc.5。

### O3 D 组已实施能力的语义基准核实（零漂移 ✅）

| 本项目实现 | rc.3 语义基准 | rc.5 核实结果 |
|---|---|---|
| D1 goal 三工具 | `create_goal`/`get_goal`/`update_goal`；UPDATE_ACTIONS = edit/pause/resume/complete/blocked | **零漂移**（工具名、动作枚举逐字一致） |
| D1 轮次提示 | `<goal_round>` 块（dsh-goal-round-driver） | **零漂移**（形态保留） |
| D2 观察守卫 | `FS_NOT_OBSERVED` + changed-since-read 重读引导 + guarded creation + observations not persisted | **零漂移**（rc.5 README 三句关键语义逐句保留；`FS_NOT_FOUND` 仅用于 confirmed-absent 的 delete-intent——本项目 delete 无独立工具，无需处理） |
| D5 worktree 工具 | `create_worktree`（from local commit/branch/tag, no fetch） | 包存在，形态未变 |
| D7 present | 「记录路径与描述，不复制内容」 | 包存在（lib 措辞微调，语义不变） |
| D3/D4 | repeat-reminder（threshold/window）与 tool-call-timeout（deadline/signal/TOOL_TIMEOUT） | 包存在，形态未变 |

### O4 结论与建议

- **D 组已实施能力在 rc.5 全部语义稳定，本项目实现无需改动。**
- rc.3→rc.5 的两条行为变更均不触碰本项目能力面（一条无影响、一条低影响已核实）。
- 不建议为本轮增量新开实施项；下一次有意义的对齐评估点是 **v0.2.2 正式版**发布时
  （届时按 upgrading.md 的相邻节递进：rc.5 → 正式版）。
- 本文档文件名 `DSH_ALIGNMENT_RC3.md` 保持不变（rc.3 是本轮对齐的实质基线），
  rc.5 增量以本节形式追加记录。

---

## 4. 与既有原则的一致性检查

| 新增项 | degrade-not-block | append-only | 计量=实际发送 | 权限语义 | 状态归属 |
|---|---|---|---|---|---|
| D1 goal | 轮次上限耗尽 → blocked 码给模型 | goal 状态随会话持久 | 提示文本小 | 不弹（模型自身状态） | DB schema v16 + 内存轮次 |
| D2 read-before-edit | 未读过 → 明确错误引导先读（不是硬拒） | 已读集是内存态 | — | **守卫先于确认**（读过才谈确认） | 进程内存 per-session |
| D5 create_worktree | 非 git/失败 → Created=false + 原因 | 归属事件随会话 | — | 走 shell 权限同款 | WorktreeRegistry + DB |
| D7 present | 文件不存在 → 错误返回 | 声明随消息 | 路径列表小 | containment 校验 | 随消息持久化 |
| D3 repeat-reminder | 提醒注入不阻断 | 不写历史（注入即时） | 提醒计入 | — | 进程内存滑动窗口 |
| D4 统一超时 | 超时文本给模型 | — | — | — | — |

## 5. 验收方式（沿用既有设施）

- D1：Go 单测（goal CRUD + revision CAS 拒绝过期 + blocked/resume 状态机 + 轮次提示注入）+ 实机对话验证多轮续跑。
- D2：单测（未读拒绝/已读放行/版本失配拒绝/新建授权）+ combo-test 增加「write 前必须 read」断言。
- D5：单测（创建/归属记录/删除回收闭环）。
- D7：单测（路径校验/containment/随消息往返）+ 前端卡片渲染。
- D3：单测（窗口去重阈值）。
- D4：单测（超时文本/每工具覆盖）。
- 全部完成后重跑既有七项验收。
