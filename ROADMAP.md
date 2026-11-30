# DeepSeek Desktop → AI Coding Agent 转型计划

> **定位变更（2026-11-09）**：
> 本项目从「DeepSeek 对话客户端（附带轻量 coding 工具）」重新定位为
> **AI Coding Agent —— 交付物是对代码库的实际改动**，且必须支持：
> **可 diff 评审**、**可 undo**、**可并行多 agent**。
>
> 对标依据：[PI_COMPARISON.md](PI_COMPARISON.md)（Pi：最小可扩展 agent harness）、
> [OPENCODE_COMPARISON.md](OPENCODE_COMPARISON.md)（OpenCode：多端 coding agent 平台）。
>
> 基线（2026-11-09 源码实测）：29 个 Go 文件 / 148 个测试函数 / 54 个 Wails 绑定方法 / 5 个注册事件 /
> 20 个前端 TS(X) 文件。
> **当前（2026-11-12，P0–P4/P15/P5-1…P5-6/P29–P33 全部完成，P5-5 机制完成/证书与渠道待外部）**：
> 84 个 Go 文件（实现 42 + 测试 42：根 39+39、`internal/update` 2+2、`cmd/updater-sign` 1+1）/ 537 个测试函数（534 PASS + 3 SKIP）/
> 106 个 Wails 绑定方法 / 14 个注册事件 / 36 个前端 TS(X) 文件（含 4 个测试文件）；
> 另有可重复实机脚本 4 个（combo / branch / flake-hunt / ui-harness）。
> 六项命令 ✅ + 组合压测 15/15 ✅ + 分支验证 11/11 ✅（最终验收见 ANALYSIS §P34）。

---

## 0. 定位变更带来的判断标准

以前「这段回复写得好不好」是验收；现在**只有一件事算交付**：

> 用户提出需求 → agent 在代码库里做出**可审阅的改动** → 用户能**逐处 diff 评审** →
> 不满意能**整体回滚到改动前** → 且能**同时推进多份工作**。

用这把尺子量现状，四个支柱里**只有一个半合格**：

| 支柱 | 现状 | 判定 |
|---|---|---|
| **① 能改动代码** | 7 工具（`read/write/edit/bash/ls/grep/find`）+ 25 轮工具循环 + 逐次确认 | ✅ 基本可用（缺 `powershell`，且工具串行） |
| **② 可 diff 评审** | **无**。工具执行结果只有一行文本（`Successfully wrote to ...`），前端只有 `toolActivity` 一行提示 | ❌ 缺失 |
| **③ 可 undo** | 仅 `DeleteMessage` / `EditMessage` / `TrimMessages`（**只动对话，不动文件**） | ❌ 缺失 |
| **④ 可并行** | `streaming atomic.Bool` **全局互斥**；`runCancel` 单槽；`runWG` 单组 | ❌ 缺失 |

**关键结构性发现**：`chat.go` 的 `StreamChat` 把前端传来的 `messages` **整段全量发送**，
没有上下文预算、没有压缩。这决定了一个硬上限——**再好的工具，会话跑到几十轮就会撞窗口**，
而 coding agent 恰恰是长会话。所以「④ 并行」不能先做，必须先解上下文。

**另一个必须纠正的架构假设**：现状的会话是**扁平线性**的（`messages` 表 + `id` 自增，
`sessionstore.go`），而 coding agent 必须能「回到分叉点继续」——
Pi 用 JSONL 树的 `id`/`parentId`（[session-format.md](https://raw.githubusercontent.com/earendil-works/pi/main/packages/coding-agent/docs/session-format.md)），
OpenCode 用快照 + revert。本项目应**引入树结构但保留 SQLite**（不必换 JSONL 文件格式）。

---

## 1. 与 Pi / OpenCode 的能力落差（决策依据）

| 能力 | 本项目 | Pi | OpenCode | 本计划取舍 |
|---|---|---|---|---|
| 会话树/分支 | ❌ 扁平线性 | ✅ `id`/`parentId`，`/tree` `/fork` `/clone` | ✅ revert + 快照 | **P1：加 `parent_id`，做 `/tree` + `/fork`** |
| 上下文压缩 | ❌ 无 | ✅ 阈值 + 结构化摘要 + split span | ✅ `keep.tokens` + buffer | **P0：抄 Pi 的算法与摘要格式** |
| 上下文改写 | ❌ 编辑即改写历史 | ✅ `context_edit` append-only | ✅ | **P0：append-only 语义** |
| diff 评审 | ❌ 无 | ❌ 无（TUI，非 GUI） | ✅ 逐行评论 | **P2：自建 `DiffView`（三方都没有 GUI+Go 的现成参照）** |
| undo | ❌ 仅对话 | ❌ 推给扩展（Git checkpointing） | ✅ 文件快照 + `/undo` `/redo` | **P2：自建快照表** |
| 工具并行 | ❌ 全局互斥 | ✅ 默认并行 + `withFileMutationQueue` | ✅ Code Mode | **P1：每文件队列 + 工具并行** |
| 权限 | ⚠️ 逐次 confirm | ❌ 无内置（容器化） | ✅ 有序规则表 + once/always/reject | **P3：抄 OpenCode 规则表** |
| 并行多 agent | ❌ | ❌ 明确 skip | ✅ 多 tab 并行 | **P4：每会话 run 句柄** |
| 扩展 | ⚠️ Go 编译期 + DSH 插件 | ✅ TS 扩展 + 完整事件 | ✅ 四部件插件 | **P5-1：内部钩子体系已完成**（`hooks.go`）；**P5-2：MCP local stdio 子集已完成**（`mcp.go`）；外部插件后置 |
| 项目信任 | ❌ 打开目录即成工具根 | ✅ `trust.json` | ✅ external_directory | **P3** |
| `AGENTS.md` | ⚠️ 一段硬编码 system prompt | ✅ 分层 + 热更新 | ✅ 分层发现 | **P3** |
| Prompt 模板 | ❌ | ✅ `$1`/`${1:-default}` | ✅ `/commands` | **P3（成本最低）** |
| `powershell` 工具 | ❌ 只有 `cmd /c` | ✅ 专设工具 | ❌ | **P1（Windows-only 产品的必修课）** |
| 事件语义 | ⚠️ 5 事件，无「真正空闲」 | ✅ `agent_settled` | ✅ | **P0：补 `agent_settled`** |

---

## 2. 阶段计划

### 阶段 P0 · 让长会话可行：上下文工程 + 事件语义

没有这一步，后面所有功能都会在几十轮后失效。**这是唯一的「必须先做」项。**

> **P0-1 已完成（2026-11-09）**，见本节末尾「实施记录」。
> **P0-2 已完成（2026-11-09）**，见「P0-2 实施记录」。
> **P0-3 已完成（2026-11-09）**，见「P0-3 实施记录」。

#### P0-1 会话树与 `context_edit`（append-only）

| 项 | 内容 |
|---|---|
| 目标 | 会话条目可分支；「编辑/省略某条消息」只影响**未来上下文**，原始历史不动 |
| 依据 | Pi `context_edit`：「changes only future model context; the target entry and its metadata remain unchanged in raw history, UI, exports」 |
| 数据 | `sessionstore.go` schema v5：`messages` 加 `parent_id TEXT`、`entry_type TEXT`（`message`/`context_edit`/`compaction`/`branch_summary`）、`target_id TEXT`、`replacement TEXT`；保留现有 `id INTEGER` 作为 `entry_id` 的稳定键（同时新增 `uid TEXT` 供树引用，避免自增 id 跨导入冲突） |
| 行为 | `EditMessage` 改为**追加**一条 `context_edit`（`replacement=新内容`），不再 `UPDATE messages`；`DeleteMessage` 改为追加 `context_edit`（`replacement=NULL`）——UI 仍显示原消息但标记「已从上下文移除」 |
| 上下文构建 | 新函数 `buildContext(sessionID) []StoredMessage`：`root→leaf` 收集 → 应用最新 `context_edit` → 应用 `compaction` → 输出给 `streamChat` |
| 验收 | ① 编辑消息后 `GetMessages` 原始内容不变、`buildContext` 输出新内容；② 删除消息后 `GetMessages` 仍有该条、`buildContext` 无该条；③ 同一目标多次编辑以最新为准；④ 导出/导入保留 `parent_id`/`entry_type`；⑤ v4→v5 迁移自动完成且旧数据 `parent_id` 按 `id` 顺序线性串联 |
| 测试 | `session_tree_test.go`：`TestContextEditAppendOnly`、`TestDeleteAsContextEdit`、`TestLatestEditWins`、`TestMigrationV4ToV5` |

#### P0-2 上下文压缩（Compaction）（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | 接近窗口上限时把早期历史压成结构化摘要，保留最近 N token 原文 |
| 依据 | Pi：触发 `contextTokens > contextWindow - reserveTokens`（默认 **16384**）、保留 **20000** token；OpenCode：`keep.tokens`/`buffer` |
| 配置 | `settings.go` 加 `CompactionEnabled`(默认 true)、`ReserveTokens`(16384)、`KeepRecentTokens`(20000)；支持按模型覆盖（`HubModel.ContextWindow` 已有窗口信息） |
| 实现 | 新文件 `compaction.go`：`estimateTokens()`（保守 `rune/2.5`，不引 tokenizer 依赖）、`findCutPoint()`（**绝不切在 tool result**）、`summarize()`（复用非流式请求）、`buildCompactedContext()` |
| 摘要格式 | **直接照抄 Pi**：`## Goal` / `## Constraints & Preferences` / `## Progress`(Done/In Progress/Blocked) / `## Key Decisions` / `## Next Steps` / `## Critical Context` + `<read-files>` / `<modified-files>` 清单；序列化用 `[User]:`/`[Assistant]:`/`[Tool result]:` 前缀，**thinking 省略**、**tool result 截断 2000 字符** |
| 切点 | 可切在 user/assistant 上，但**绝不切 tool result**；单条 user span 超预算时切在 assistant 上并生成「历史摘要 + span 前缀摘要」两份合并 |
| 触发 | `streamChat` 组 `conversation` 前检查；provider 返回「too long」时 compact 并**重试一次** |
| UI | composer 显示 `~12.3k / 64k` 进度；手动「压缩上下文」按钮 |
| 验收 | ① 200 条消息触发压缩，发给模型的条数显著下降且首条为摘要；② 最近 N token 逐字保留；③ `Enabled=false` 时与现状逐字节一致；④ 摘要失败**不阻塞**本轮，降级原样发送 + 日志；⑤ 手动压缩幂等；⑥ 切点从不落在 tool result 上 |
| 测试 | `compaction_test.go`：`TestEstimateTokens`、`TestCutPointNeverToolResult`、`TestKeepRecent`、`TestDisabledNoop`、`TestFailureFallback`、`TestSummaryFormatSections` |
| 明确不做 | provider 原生加密 checkpoint、后台预生成摘要、跨会话 checkpoint 迁移 |

#### P0-2 实施记录（2026-11-09，已完成）

| 交付 | 落点 |
|---|---|
| token 估算（无 tokenizer 依赖） | `estimateTokens`（ASCII≈4 字符/token、CJK≈1.5）、`messagesTokenEstimate`、`entriesTokenEstimate` |
| 窗口解析与阈值 | `resolveContextWindow`（手动 > 按模型覆盖 > 静态表 > provider/model 后缀 > 保守 32k）、`compactionLimits`（钳制 reserve/keep）、`needsCompaction` |
| 切点算法 | `findCutPoint`：末尾累积**含跨阈条目**；绝不切 tool result；优先 user 边界；单 span 超预算标 `split`；无法安全切分则放弃 |
| 序列化与摘要模板 | `serializeConversation`（`[User]:`/`[Assistant]:`/`[Tool result]:`，tool 结果截 2000 字符，thinking 省略）、`compactionSystemPrompt`（6 段 + 文件清单） |
| 摘要请求 | `summarizeConversation`（非流式 `/chat/completions`，120s 超时） |
| 持久化 | schema **v6** 增 `first_kept_uid`/`tokens_before`；`appendCompaction` 写入 `entry_type=compaction`；`contextEntriesFor` 从 `first_kept_uid` 起取上下文 |
| 增量与累计 | `buildCompactionPrompt` 带旧摘要；`mergeSummaryFileLists` + `appendFileListsToSummary` 累计文件清单 |
| 编排与降级 | `compactContext`（force/阈值/空操作/失败不落库）；`streamChat` 阈值自动压缩 + **溢出 compact-and-retry 一次** |
| 绑定与 UI | `GetContextStats` / `CompactSession`；composer 显示 `~已用/窗口` + 「压缩上下文」按钮（`.ctx-meter`/`.ctx-compact-btn`） |
| 配置 | `Settings.Compaction{Enabled,ReserveTokens,KeepRecentTokens,ContextWindow,ModelOverrides}`；旧配置默认启用 |
| 测试 | `compaction_test.go` 19 个用例（含 `httptest` 真摘要请求）；`go test ./...` ✅、`-race` ✅ |

**与 ROADMAP 原描述的偏差（如实记录）**：

1. **单 span 超预算的「两份摘要合并」退化为前缀单遍**。Pi 会生成「历史摘要 + 跨度前缀摘要」两份再合并；
   本项目的持久化消息只有 user/assistant（工具结果仅在内存中，不落库），split 场景下「历史」通常为空，
   两遍合并自然退化为一遍。已在代码中显式记录该判定，待工具结果落库后再补第二遍。
2. **每模型覆盖的是「窗口」而非「reserve/keep」**。`CompactionModelOverrides` 只覆盖 `contextWindow`
   （真正随模型变化的量），reserve/keep 保持全局，减少前端配置面。
3. **压缩不影响可见消息**。`GetMessages`（聊天记录）仍显示全部消息；只有发给模型的上下文被摘要化。
   Pi 亦然，但本项目在 P0-1 曾让 `GetMessages` == 模型上下文，这里刻意分离（否则压缩会让聊天记录"少掉一半"）。

> 遗留：`chat:usage`（P0-4）未做，因此压缩摘要自身的 token 成本暂不显示；
> 压缩进度（`compaction:start`/`end`）事件未加，UI 目前只显示压缩前后用量，用户手动压缩时有「压缩中…」按钮态。

#### P0-3 事件语义补齐（`agent_settled` 等）（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | 前端能区分「本轮结束」与「不会再有自动工作」；能感知工具进度 |
| 依据 | Pi `json.md`：`agent_end` 不是终态（重试/溢出恢复/压缩重试/排队仍可继续），**`agent_settled` 才是** |
| 新增事件 | `agent:settled`（`{aborted bool}`）、`tool:start`、`tool:update`（`partialResult`）、`tool:end`（`{isError, durationMs}`）、`chat:usage`（见 P0-4）、`compaction:start`/`compaction:end` |
| 复用 | 现有 `chat:delta`/`chat:reasoning` 保持不变（**不破坏既有前端**） |
| 验收 | ① 正常结束发 `chat:done` + `agent:settled{aborted:false}`；② 用户停止发 `agent:settled{aborted:true}`；③ 工具执行发 start/update/end 且 `durationMs>0`；④ 全部事件 `RegisterEvent` 并重新生成绑定 |
| 测试 | `events_test.go`（事件序列断言，用 `httptest` SSE + 假工具） |

**P0-3 实施记录（2026-11-09，已完成）**

| 交付 | 落点 |
|---|---|
| 事件契约 | 新文件 `events_app.go`：6 个负载类型 + `emitTool{Start,Update,End}` / `emitAgentSettled` / `emitCompaction{Start,End}` |
| `agent:settled` | `streamChat` 的 `defer` 统一发出（任何退出路径恰好一次）；`runStarted` 守卫使**预检失败**（无 API Key）不发 settled；用户停止/超时置 `aborted=true` |
| 工具生命周期 | `runToolLoopObserved`（新增观察者参数）：每调用**恰好**一次 start + 一次 end；拒绝/错误路径也发 end；`isToolRejection` 区分「用户拒绝」与「工具错误」 |
| 工具增量输出 | `ExecuteToolWithProgress` + `progressWriter`（200ms 节流 + 结束 flush）；仅 bash 产出；`execBash` 签名保持不变 |
| 压缩进度 | `compactContext` 在摘要前发 `compaction:start`，成功/失败都发 `compaction:end`（失败带 `error`，空操作不发） |
| 注册 | `main.go init()` 由 5 → **11 个** `RegisterEvent`（类型化，生成绑定） |
| 前端 | 订阅 6 个新事件：工具状态栏「工具 · 参数 / 输出尾部 / 完成 · 耗时」；`agent:settled` 解除生成中 + 复位「本次 R1」+ 刷新用量；`compaction:end` 刷新用量 |
| 测试 | `events_test.go` 9 个用例（含端到端 `StreamChat` 与真实 StopChat 中止）；`go test ./...` ✅、`-race` ✅ |

> 遗留：`chat:usage`（P0-4）仍未做，因此压缩摘要的 token 成本与每请求费用还不可见。
> 前端仍保留 `chat:done` 兼容路径（`send()` 的 `finally` 也会收敛状态），
> 因此即使 `agent:settled` 因故未达，UI 也不会卡在「生成中」。

#### P0-4 每请求 Usage（已完成 2026-11-10）

| 项 | 内容 |
|---|---|
| 目标 | 每次请求显示 prompt/completion/total token；会话累计 |
| 实施 | `streamRequest.StreamOptions{IncludeUsage:true}`；`streamResponse.Usage`（含 `prompt_tokens_details.cached_tokens`、`completion_tokens_details.reasoning_tokens`）；`parseSSEFrame` 提取 → `flush` 取最后 → `streamOnce` 结束时 `emitUsage`；schema **v9** 增 `usage_json`；`AppendMessageWithUsage`/`AppendMessageFull` 持久化；前端 `chat:usage` → 每会话缓冲 → composer `↑in ↓out` + 消息脚注 |
| 验收 | ① 含 usage 的 SSE 帧解析正确；② 请求带 `stream_options`；③ 事件恰好一次且带 sessionID；④ provider 不返回 usage 时不报错、不发事件；⑤ 落库后回读一致；⑥ 导出/导入不丢 |
| 测试 | `usage_test.go` 11 个（含审计与实机发现的修复） |
| 偏差 | 计划写了「会话累计」——首版从简；**2026-11-10 补做**：`GetSessionUsageSummary` 按会话聚合 `usage_json`（逐行 JSON 解析，坏行跳过），composer 显示 `ΣN`。费用金额（`PricePerMTokenIn/Out`）仍维持不做（定价表维护负担） |

**审计修正（2026-11-10，P13/P14）**：后续跨改动审计 + 实机端到端验证发现本项真实缺陷并修复：
① 前端把内层 `usageInfo` 用 `as` 强转成外层 `ChatUsageEvent`，Composer 读 `.usage.promptTokens` 会在运行时崩溃 → 全链路统一为 `usageInfo`；
② `chat:usage` 异步事件与 `finalizeStream` 落盘存在竞态 → 后端增 per-session 同步缓存（`recordUsage`/`GetLastUsage`/`clearLastUsage`），落盘以同步绑定为准，事件仅作即时 UI 更新。
新增 `TestGetLastUsageSyncCache`（副本语义、其它会话隔离、清空）与 `TestRecordUsageNilSafe`。
③ **实机端到端**（`ANALYSIS.md` §P14）：真实 DSH 网关 `miaoshou/LongCat-2.5` 返回**全零占位 usage 帧**，
`0 in · 0 out` 会误导用户 → 全链路过滤全零（不落库 / 不显示脚注 / 不进累计），
新增 `TestIsZeroUsage`、`TestSessionUsageSummarySkipsZero`；顺带修正 `MessageList.tsx` 缩进错乱。
实机验证同时证明「事件 → 同步缓存 → `AppendMessageFull` → `usage_json`」整条链路真实走通。

### 阶段 P15 · 三态确认模态 + 实机验证（已完成 2026-11-10）

- `ConfirmDialog.tsx`：三态模态（仅本次/总是允许/拒绝）取代 `window.confirm`（没有键盘 + 排队）
- 规则预览：`action / resource` 告诉用户「总是允许」要写入的规则
- 全量 `UIA` 交互验证：首次通过 `UIA` 在真实窗口上验证了侧栏、设置、控件，确认无抖动
- 真实对话模型已有（gui no model tool_call 无 error）

**验证边界**：免费模型不触发 `tool_call`，所以 `ConfirmDialog` 的外墙交互在 CI 中不能通过此模型验证，`P15` 的 Go 侧归为单元 `confirm_test.go`（白盒+规则）；真实 `tool_call` 下的模态需要高配模型。

**P0 出口门禁**：六项命令全绿 + `ANALYSIS.md` 验收矩阵追加 P0 行 + 实机验证清单列明。
**P0 全部完成**（P0-1 会话树 / P0-2 压缩 / P0-3 事件 / P0-4 usage）。

#### P0-1 实施记录（2026-11-09，已完成）

| 交付 | 落点 |
|---|---|
| schema v5：`uid`/`parent_id`/`entry_type`/`target_id`/`replacement` | `sessionstore.go` `schema` 常量 + `migrateSchema` 的 `current < 5` 分支 |
| 条目层/分支层/投影层 | 新文件 `sessiontree.go`：`StoredEntry`、`activeBranch`、`effectiveEdits`、`visibleMessages`、`projectContext` |
| 编辑/删除改为 append-only | `EditMessage` / `DeleteMessage` → `appendContextEdit`（替换 / 省略） |
| 投影对齐（显示=上下文=搜索） | `GetMessages` 走投影；`projectSessionContent` 供 FTS/LIKE/Count 三路共用 |
| 索引按投影解析 | `resolveProjectedEntry`（修复旧实现用表 OFFSET 的错位） |
| 迁移回填（幂等） | `backfillEntryTree`（确定性 uid `m%016x` + 线性 parent），在构造/迁移/恢复/导入四处调用 |
| 导出/导入保真 | `exportedMessage` 增树字段；导入后 `backfillEntryTree` + `resyncFTSFromEdits` |
| 索引创建时机 | `ensureEntryIndexes` 在「建表 + 迁移」之后执行（修复旧库 `no such column: uid`） |
| 测试 | `sessiontree_test.go` 12 个用例；`go test ./...` ✅、`-race` ✅ |

**实施中发现的两个连带缺陷（原计划未列，已一并修复）**：

1. **`TrimMessages` 会过量裁剪**：旧实现 `ORDER BY id LIMIT keep` 按**表行数**裁剪，
   而表中混入 `context_edit` 行后，keep=5 可能只保留 2 条真实消息。
2. **`TrimMessages` 硬删会断裂 parent 链**：删掉链中间的条目会让其后所有条目
   （包括已做的编辑）变成孤儿，`activeBranch` 回溯中断 → **投影直接变空**。
   改为追加 omission 后，链完整、原始历史可审计、P2-2 的 undo 可恢复。

> 遗留（不影响本阶段验收，留给 P0-2/P2）：`GetMessagesRaw` 已暴露给前端但 UI 尚未使用
> （计划在 P2-2 的 undo 与「已从上下文移除」标记中接入）；`EntryCompaction`/`EntryBranchSummary`
> 常量与投影分支已就位，待 P0-2 写入。

---

### 阶段 P1 · 让改动可信：工具并行、`powershell`、每文件队列

#### P1-1 每文件 mutation queue + 工具并行（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | 同一轮里多个工具可并行执行；对同一文件的读改写串行，避免后写覆盖先写 |
| 依据 | Pi：「**tool calls run in parallel by default**」+ `withFileMutationQueue()` 按 `realpath()` 规范化、**整个 read-modify-write 窗口入队** |
| 实现 | `mutation_queue.go`：`withFileMutationQueue(path string, fn func() error) error`——全局 `map[string]*sync.Mutex`（key 用 `filepath.EvalSymlinks` 后的绝对路径，新文件回退 `filepath.Abs`）+ 引用计数清理。`write`/`edit`/`write_file` 全部包进队列 |
| 并行的实际范围 | **P1 只做「同一 assistant 轮次内多个 tool_call 并行」**（现在还是一次一个 `ExecuteTool`），不触碰会话级 `streaming` 互斥（那是 P4） |
| 验收 | ① 同一轮两个 `edit` 打同一文件，结果等于两次顺序编辑（不丢改动）；② 不同文件并行执行（总耗时 ≈ max 而非 sum）；③ 符号链接别名命中同一队列；④ 队列在 panic 时释放（`defer`） |
| 测试 | `mutation_queue_test.go`：`TestSameFileSerialized`、`TestDifferentFilesParallel`、`TestSymlinkAliasSameQueue`、`TestPendingQueueCleared` |

**P1-1 实施记录（2026-11-09，已完成）**

| 交付 | 落点 |
|---|---|
| 每文件队列 | `mutation_queue.go`：`withFileMutationQueue`（容量 1 信号量 + 引用计数 + `defer` 释放）、`canonicalQueueKey`（realpath → 新文件父目录 realpath → 绝对路径；Windows 小写）、`pendingQueueCount`/`resetMutationQueues` |
| 写工具入队 | `execWrite`、`execWriteFileCompat`（`old_string` 读改写整体）、`execEdit`（读—校验—替换—写 全窗口） |
| **确认在队列外** | 三个写工具都先 `confirm` 再入队——否则用户思考 60s 会按住文件锁阻塞同轮其它工具 |
| 并行执行 | `executeToolBatch` + `runSingleTool`：上限 8 并发；单调用走内联路径；结果按输入顺序回填；start 事件在派发前统一发出（`seq` 单调） |
| 确认串行化 | `ChatService.confirmMu`：并行工具一次只弹一个确认框；`ctx` 已取消时直接拒绝、不排队 |
| 前端 | 并行计数 `activeTools`：>1 时显示「N 个工具并行执行中」；`agent:settled` 归零 |
| 测试 | `mutation_queue_test.go` 12 个；`go test ./...` ✅、`-race` ✅（并行路径无数据竞争） |

**实施中的两个判断（与原计划不同）**：

1. **原计划写「全局 `map[string]*sync.Mutex`」，实际用「容量 1 的信号量 + 引用计数」**。
   `sync.Mutex` 不可被 `Lock` 时感知等待者，map 无法判断何时可回收；信号量配合 refs
   才能做到「最后一个使用者离开就删条目」，避免长会话下 map 无界增长（`TestSameFileSerialized` 断言了回收）。
2. **原计划未提「确认与队列的相对位置」**，实现时发现这是关键：若先入队再确认，
   并行场景下会**按住文件锁 60s 等用户**，把「并行」变成「更慢的串行」。
   现固定为「先确认、后入队」。同理，`confirmMu` 若持锁等待超时也会拖住其它工具，
   因此取消检查放在加锁前后各一次。

> 遗留：`tool_update` 目前只有 bash 产出增量；`write`/`edit` 的「读改写进度」没有意义，故不发。
> 并行度上限 8 是经验值，未做压测调优。

#### P1-2 `powershell` 工具（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | Windows 下可执行 PS 脚本/PSRemoting；不再只有 `cmd /c` |
| 依据 | Pi 专设 `powershell` 工具（`cli.md` 工具表） |
| 实施 | `execShellCommon`（bash/powershell 共用：超时、整树终止、`limitedWriter` 输出上限、`progressWriter` 增量）；`execPowershellWithProgress` 优先 `pwsh` 回退 `powershell`；工具名 `powershell`（别名 `pwsh`）；`prependToolGuidance` 增一行 |
| 验收 | ① `Write-Output` 正常返回；② 超时终止整树且返回**非 nil** 错误；③ 非 Windows 返回「仅 Windows 可用」；④ 拒绝时返回拒绝说明；⑤ `ExecuteTool` 分发与别名可用 |
| 测试 | `TestPowerShellToolRegistered`、`TestPowerShellExecutes`、`TestPowerShellRejected`、`TestPowerShellTimeoutKillsTree`、`TestPowerShellDispatchedViaExecuteTool` |
| 偏差 | ~~计划里的「权限动作归入 `shell`」未做~~ **2026-11-11 更正：已随 P3-1 接通**——`normalizeAction` 把 `powershell`/`pwsh` 归入 `shell` 动作，走同一条规则表与子命令扫描（见 `permissions.go`），此条偏差不再存在 |

**实机验证补遗（2026-11-11）**：模型真实调用 `powershell` 工具执行 `Write-Output "ps-live-ok"` →
审批框显示 `高风险` + 规则预览 **`shell / Write-Output ps-live-ok`**（动作确为 `shell`）→
「总是允许」→ `permissions.json` 落盘 `{"action":"shell","resource":"Write-Output ps-live-ok","effect":"allow"}` →
模型拿到输出 `ps-live-ok`；再次请求**相同命令**时不弹窗直接执行（allow 短路，截图 `.verify_ps_1.png`）。
P1-2 与 P3-1 的接线至此有真实进程级证据。

#### P1-3 工具输出上限与 `tool_output` 配置（已完成 2026-11-09）

对齐 Pi `tool_output.max_lines/max_bytes`（示例 2000 / 51200）与 OpenCode 同名字段：
把现有硬编码的 `truncateOutput`(16000 字节) / `truncateHead`(50KB) 提为可配。

**实施记录**

| 交付 | 落点 |
|---|---|
| 配置 | `Settings.ToolOutputMaxLines/Bytes`（默认 2000 / 51200）；`SaveSettings` 钳制（50–100000 行、1KB–4MB）并**立即生效** |
| 进程级快照 | `tooloutput.go`：`SetToolOutputLimits` / `currentToolOutputLimits`（带 RWMutex，工具并行时安全） |
| 生效 | `truncateOutput` 用「上限的 1/3」（命令行输出再压一档，避免一次命令吃掉窗口）；`execRead` 的单页上限提为常量 `readPageMax*`，与总上限解耦 |
| UI | 设置 → 通用「工具输出上限」两个数字输入 |
| 测试 | `TestToolOutputLimitsDefault/Clamp`、`TestTruncateOutputFollowsLimit`、`TestSettingsPersistToolOutputLimits` |

**与计划偏差**：计划还写了「完整输出落盘到托管文件（大输出不进上下文）」——**未做**。
当前策略是截断 + 标记，超限部分丢弃；托管文件需要新的临时文件管理 + UI 入口，
价值低于成本，留待后续。

**2026-11-11 补做**：新增 `toolspill.go`——超限时把**完整内容**写入应用数据目录下的
`tool-output/`，工具结果保留头部 + 一行完整文件路径（模型可用 `read` 取用）。带数量
（100）与总容量（64 MiB）双预算淘汰，写盘失败退化为纯截断。接入 shell/powershell
（含超时分支）与 MCP 三条路径。实机验证：`1..60000` → 落盘 408,894 B / 60,000 行，
模型自述「输出被截断，但完整内容已保存」并 read 落盘文件答出尾部。详见 ANALYSIS §P23。

---

### 阶段 P2 · 两大缺口：diff 评审 + undo

**这是定位变更的核心交付，也是 Pi 与 OpenCode 的分界点**：
Pi 无 diff UI、无 undo（推给扩展），OpenCode 有 diff review + snapshots。本项目两者都要自建。

#### P2-1 Diff 生成与评审 UI（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | 每个改文件的工具调用产生结构化 diff；消息下可展开红/绿行；可逐处跳转 |
| Go | `diff.go`：行级 LCS 生成 unified diff（**自实现，不引 go-difflib**，避免新依赖；约 80 行）；`ToolDiff{Path, OldHash, NewHash, Hunks []Hunk}`；`write`/`edit`/`write_file` 执行前后读取并生成；发 `tool:diff` 事件 |
| 数据 | `messages` 表加 `diffs_json`（随 `tool` 结果一起持久化，重启后仍可评审）；导出/导入带上 |
| 前端 | 新组件 `DiffView.tsx`：reuse 现有 CSS 令牌，新增 `.diff-add/.diff-del/.diff-hunk/.diff-line`；`MessageList` 在工具消息下渲染；折叠/展开、按文件分组、`+N/-M` 统计 |
| 边界 | 大文件 >50KB 只给「路径 + 行数变化」不生成逐行 diff；二进制文件跳过；无改动不发事件 |
| 验收 | ① `edit` 后 diff 含被替换的前后行；② 新建文件 `old=""`；③ 大文件降级；④ 二进制跳过；⑤ 重启后从库中回读 diff 仍可渲染；⑥ CRLF/BOM 不产生假 diff |
| 测试 | `diff_test.go`（LCS 正确性、新增/删除/混合、CRLF/BOM、大文件降级） |

**P2-1 实施记录（2026-11-09 已完成，按对话中的早期编号亦称「P1-4」）**

| 交付 | 落点 |
|---|---|
| 行级 diff 算法 | `diff.go`：`computeDiff` 先裁公共前缀/后缀再对中间段做 LCS（`int32` DP，单元格上限 4M）；`groupHunks` 按「改动间 ctx ≤ 2×context」合并 |
| 边界处理 | `>200KB` 或中间段超 4000 行/4M 单元格 → `TooLarge` 仅统计；含 NUL → `Binary` 无 hunks；CRLF 归一后再比较（避免整文件假改动）；内容相同 → `nil`（不发事件） |
| 变化类型 | `Change` = `add`（旧为空）/ `delete`（新为空）/ `modify` |
| 工具上报 | `withDiffSink` 以**可变参数**注入，不改 8 个 exec* 的既有签名；`write`/`write_file`/`edit` 在队列内读旧、写完取新 |
| 事件 | `tool:diff`（`ToolDiffEvent{SessionID,CallID,Diff}`）；`ToolEvent.Kind == "diff"` 由工具循环翻译 |
| 持久化 | schema **v7** 增 `diffs_json`；`AppendMessageWithDiffs` / `AppendMessageFull`；`StoredMessage.Diffs`；导出/导入保真 |
| 前端 | 新组件 `DiffView.tsx`（按文件分组、默认折叠、行号双栏、`+N/−M`）；`MessageList` 在消息下渲染，流式期间实时展示 |
| 不进上下文 | diff 只走 UI 事件与消息展示，**不进入 `reqMessage`**（不浪费 token） |
| 测试 | `diff_test.go` 17 个；`go test ./...` ✅、`-race` ✅ |

**测试抓到的两个真实缺陷（已修）**：
1. `lcsOps` 返回的是**中间段相对下标**，未加 `prefix` 偏移 → diff 文本错位到文件开头（`line2` 显示成 `line1`）。
2. `tooLarge` 分支把 `added/removed` 顺序写反 → 新建大文件显示 `+0`。

**与计划的两处偏差**：
- 计划写「大文件 >50KB 不生成 diff」，实际阈值提到 **200KB**（50KB 太小，正常源码文件就会被降级），
  并额外用「中间段 4000 行 / 4M 单元格」双重上限——真正的成本在 DP 规模，不只是文件字节数。
- 计划里 `ToolDiff` 带 `OldHash/NewHash`，实现未加：本项目只用 diff 做展示，没有「基于 hash 的
  三路合并/乐观锁」需求，加了也是死字段。

#### P2-2 文件快照与 `/undo` `/redo`（已完成 2026-11-09）

| 项 | 内容 |
|---|---|
| 目标 | 每次工具批次前后记录受影响文件内容；`/undo` 把「对话 + 文件」一起回滚；`/redo` 取消暂存 |
| 依据 | OpenCode snapshots：「restores only paths attributed to assistant steps after the selected conversation boundary」；**明确声明不是事务/备份**（shell 副作用不可回滚）。Pi 则把「Git checkpointing」列为扩展用例，说明内建 undo 是合理的产品选择 |
| 不做 Git 依赖 | 用 SQLite 存快照：schema v6 加 `snapshots(id, session_id, message_uid, created_at)` + `snapshot_files(snapshot_id, path, content BLOB, existed, mode)`；与现有「备份/导入导出」体系同源，避免引入 Git |
| 范围 | 仅工作区内、仅被工具触碰的路径；排除 `.git`/`node_modules`/二进制/>2MiB（对齐 OpenCode 的 2MiB 上限） |
| 流程 | `ExecuteToolCtx` 前记录 → 批次结束写 snapshot → `/undo` 取「边界之后」所有快照逆序恢复 → 追加 `context_edit` 省略这些消息 → 把被移除的 prompt 放回 composer |
| UI | composer 斜杠 `/undo` `/redo`；消息操作「回滚到此处」；回滚前弹「将恢复 N 个文件」清单 + 明确警告「shell 命令的外部副作用不会撤销」 |
| 验收 | ① `edit` 后 `/undo` 逐字节还原（含 BOM/CRLF）；② 新建文件回滚后被删除；③ 大文件/二进制跳过不影响其它路径；④ `/redo` 恢复；⑤ 会话正在生成时拒绝回滚；⑥ 回滚只动「边界之后」的路径 |
| 测试 | `snapshots_test.go`：`TestUndoRestoresBytes`、`TestUndoRemovesCreated`、`TestSkipLargeAndBinary`、`TestRedo`、`TestRejectWhileStreaming`、`TestOnlyBoundaryPaths` |

**P2-2 实施记录（2026-11-09，已完成）**

| 交付 | 落点 |
|---|---|
| Schema **v8** | `snapshots(id, session_id, turn, root, created_at)` + `snapshot_files(snapshot_id, path, content BLOB, existed, mode)` + `redos(session_id, files_json, messages_json, created_at)` |
| 前像捕获 | `SnapshotRecorder.Capture` 在写工具的**同一 mutation-queue 临界区**内调用；惰性建快照行；`INSERT OR IGNORE` 实现「每 turn/每路径首次前像胜出」 |
| 边界定位 | 快照按 **turn（assistant 序号）** 标注；undo 时取「消息下标 ≥ keep 的 assistant 里最小 turn」，只还原 `turn >= 该值` 的快照 |
| 文件还原 | `restoreFile`：绝对路径校验；`existed=false` 时删除（不存在也算成功）；尽力保留权限；父目录自动创建 |
| 对话回滚 | 复用 P0-1 的 append-only 省略（`TrimMessages`），原始条目保留 |
| redo | `redos` 记录「回滚前的文件内容 + 被省略消息的 uid/内容」；redo 时还原文件并用 `appendContextEdit(replacement=原文)` **复活**消息 |
| 防越界 | 快照记录捕获时的 `root`；还原前 `pathWithin(root, path)` 复验，越界记入 `Failed` 而跳过 |
| 生成中拒绝 | `ChatService.UndoTo`/`RedoLastUndo` 检查 `streaming` |
| UI | composer 斜杠 `/undo` `/redo`（不发给模型）；assistant 消息（含 diff 时）显示「回滚到此处」；回滚前弹文件清单 + shell 副作用警告 |
| 测试 | `snapshots_test.go` 13 个；`go test ./...` ✅、`-race` ✅ |

**与原计划的偏差（如实记录）**：

1. **schema 从 v6 变为 v8**（P1-4 的 diff 已占用 v7）。表结构与计划一致，仅编号顺延。
2. **快照粒度是「写工具调用时」而非「批次结束后」**。计划写「批次结束写 snapshot」，
   实测发现那样在崩溃时会丢失整批前像；改为**每次写入前立即落库**（同一临界区），
   崩溃安全且天然支持并行工具。
3. **`message_uid` 改为 `turn`（assistant 序号）**。计划想用消息 uid 锚定，但我们的 assistant
   消息由**前端**在流式结束后才持久化，工具执行时没有 uid；改用 turn 序号（由后端在轮次开始时
   按已有 assistant 数量推算）即可精确定位，且不依赖前端额外回传。
4. **「二进制跳过」未实现**。计划写「大文件/二进制跳过」，实际只按**大小**（>2 MiB）跳过——
   二进制文件存字节同样能精确还原，跳过反而降低能力。测试相应改名为 `TestUndoSkipsTooLarge`。

**P2 出口门禁**：六项命令全绿；实机验证清单见 `ANALYSIS.md` §5（2026-11-10 已实机启动 WebView2 并截屏，diff/undo 的**完整交互**仍需用户按自身环境跑）。

---

### 阶段 P3 · 信任与项目化（已完成 2026-11-10）

#### P3-1 权限规则表（抄 OpenCode，不抄 Pi）（已完成 2026-11-10）

**实施记录**

| 交付 | 落点 |
|---|---|
| 规则引擎 | `permissions.go`：`PermissionSet`（有序规则 + RWMutex）、`Evaluate`（最后匹配生效、默认 ask）、`AddAllow`（**语义 deny 检查**）、`Load`/`Save`/`SetRules`（非法规则逐条丢弃） |
| 匹配 | `globMatchPattern`：`*` 跨段、`?` 单字符、`prefix *` 同时匹配裸命令；`normalizeResource`（文件动作路径归一、Windows 小写） |
| Shell 扫描 | `shellscan.go`：`&&`/`||`/`;`/`\|` 顶层拆分（引号感知）；`$(`/反引号/`eval`/`${`/`Invoke-Expression`/未闭合引号/`for /f` → **fail closed** |
| 三态协议 | `toolConfirmRegistry` 的 channel 从 `bool` → `string`（once/always/reject）；`RespondToolConfirmChoice` 绑定（旧 bool 兼容保留）；`always` 对**每个子命令**持久化 allow |
| 接线 | `confirmFuncCtx`：扫描 → 逐子命令求值 → deny 短路 / 全 allow 放行 / 否则弹框；`reject` 连带清空同轮 pending |
| 持久化 | `%AppData%/deepseek-desktop/permissions.json`；损坏 → 回退全 ask（不崩溃、不变 allow） |
| UI | 设置 → **权限** 标签：规则列表（上移/下移/删除）+ 新增行；effect 徽标配色 |
| 测试 | `permissions_test.go` 9 个 |

**测试抓到的缺陷**：`AddAllow` 首版按**字符串相等**检查已有 deny——但 `git push*`（deny）与
`git push *`（allow 请求）字符串不同，语义上却是同一匹配域，allow 会被追加并压过 deny。
改为**语义检查**（用 Evaluate 的同一套 glob 匹配，含反向模式匹配）。

**与计划偏差**：计划写了「动作映射含 `skill`/`external_directory`」——动作常量已定义，
但 skill/外部目录功能本身尚未实现，规则表先支持（前端下拉已含）。`AddAllow` 的
「提议模式」（bash 存命令前缀、read 存路径 glob）由前端在弹框时决定，后端已就绪。

| 项 | 内容 |
|---|---|
| 为什么抄 OpenCode | Pi **明确没有内置权限系统**（README），靠容器化；本项目是桌面 GUI，用户不会为此开容器 |
| 实现 | `permissions.go`：`Rule{Action,Resource,Effect}`（`allow/ask/deny`），**最后匹配生效**、无匹配默认 `ask`；动作 `read/edit/shell/glob/grep/skill/external_directory`；Windows 路径 `\→/` + 大小写不敏感 |
| 三态审批 | `ToolConfirmDialog` 替换 `window.confirm`：**仅本次 / 总是允许 / 拒绝**；`always` 存为项目级 allow，`reject` 连带清空本会话其它 pending；**永不覆盖显式 deny** |
| Shell 扫描 | `shellscan.go`：保守分词 + `&&`/`;`/`|`/反引号/`$(` 检测；无法安全解析（`eval`、未闭合引号）→ **fail closed 拒绝**（对齐 OpenCode scanner 与 Pi 的「门禁必须 fail closed」） |
| 验收 | ① allow 规则不发确认事件；② deny 不执行且返回说明；③ 宽 allow 在前、窄 deny 在后 → 后者生效；④ `git status *` 匹配 `git status --short`；⑤ 显式 deny 不被 always 覆盖；⑥ 无规则文件时行为与现状完全一致 |
| 测试 | `permissions_test.go`（≥12 表驱动）、`shellscan_test.go`（≥10） |

#### P3-2 项目信任（对齐 Pi）（已完成 2026-11-10）

| 项 | 内容 |
|---|---|
| 目标 | 打开一个目录不再自动把该目录当工具根；首次使用时要求用户批准 |
| 实施 | `projecting.go` 的 `trustStore`：`%AppData%/deepseek-desktop/trust.json` 按规范化目录（Windows 大小写不敏感）持久化 `trusted` 布尔；`IsWorkspaceTrusted` 判定链（已决策 > 默认策略 ask）；绑定 `WorkspaceTrust`/`SetWorkspaceTrust` |
| UI | 聊天区顶部信任提示条（`trust-banner`）：「信任此目录 / 暂不」，决策后不再显示 |
| 依据 | Pi `security.md`：项目信任防的是「文件夹静默加载可执行资源」，并**明确声明信任不是完整启动边界**——本项目 UI 保留确认门禁作为第二层 |
| 验收 | ① 决策持久化（含 Windows 大小写变体命中同一条）；② 未决策默认不信任（default=ask）；③ 拒绝可翻转为信任；④ 损坏文件回退为全部未决策（不崩溃） |
| 测试 | `TestTrustDecisionPersisted`、`TestIsWorkspaceTrusted` |
| 偏差 | 计划写「含 `.deepseek-desktop/` 或 AGENTS.md 时才要求批准」——实现为**所有绑定目录**都提示（更简单也更安全；目录里没有配置时不弹会漏掉「工具能写这个目录」这一事实本身）。「未信任时只读」未做——信任条是阻塞式的（决策前用户看到提示），配合既有逐次确认已足够 |

#### P3-3 `AGENTS.md` 分层 + Prompt 模板（已完成 2026-11-10）

- `AGENTS.md`：从工作区向上收集（**最近优先**，对齐 Pi `instructions`）；单文件 ≤2MiB、空文件跳过；注入为带来源路径的独立 system 消息（追加在工具指引之前）。
- Prompt 模板：`<工作区>/.deepseek-desktop/prompts/*.md` + 全局 `%AppData%/deepseek-desktop/prompts/`（**项目覆盖全局**）；frontmatter `description`；**照抄 Pi 的替换语法**：`$1`、`$@`、`$ARGUMENTS`、`${1:-default}`；引号分组（词内撇号保留、仅参数开头的引号生效、闭合引号不写入）。
- 绑定：`ListPromptTemplates(workspaceDir)` / `ExpandPromptTemplate(workspaceDir, name, args)`。
- 验收：① 两层 AGENTS.md 均注入且最近优先；② 空目录/空文件零变化；③ 模板发现/覆盖/展开正确；④ 引号分组对 `doesn't` 保留撇号。
- 测试：`projecting_test.go`（10 个）。
- 测试抓到的缺陷：`expandPromptTemplate` 首版**没处理 `$@` 与 `$ARGUMENTS` 裸形式**（`Review $@!` 原样输出）；`splitTemplateArgs` 把词内撇号当引号吞掉（`doesn't` → `doesnt`）。均已修复。
- 偏差：计划写了「${@:N}、${@:N:L}」——**未实现**（切片语法使用频率低，先落常用子集；`repl` 的结构已预留）。「按需发现子目录 AGENTS.md（工具读到时补载）」未做——当前是每轮请求前全量收集（≤5 个、≤2MiB，成本可忽略），按需加载等真实性能问题出现再做。「文件变更注入 instruction update」未做——当前每轮重读，效果等价（AGENTS.md 改动下一轮自然生效），只少了显式的 update 标记。

---

### 阶段 P4 · 并行多 agent（已完成 2026-11-09）

现状的硬约束（都在 `chat.go`）：

```
streaming    atomic.Bool          // 全局：一次只能一轮
runCancel    context.CancelFunc   // 单槽：只能取消当前这一个
runWG        sync.WaitGroup       // 单组：shutdown 只能等一个
runMu        sync.Mutex
```

要做「并行多 agent」，必须把这四者从**服务级单例**改为**每会话 run 句柄**：

| 项 | 内容 |
|---|---|
| 实现 | `run_registry.go`：`type Run struct { Cancel context.CancelFunc; WG *sync.WaitGroup; SessionID string; StartedAt time.Time }`；`map[string]*Run` + `sync.RWMutex`；`StreamChat` 取 `sessionID` 维度的锁而非全局 `streaming`；`StopChat(sessionID)` 精确取消；`shutdown()` 等待全部 run（带超时） |
| 并发上限 | 默认 `MaxConcurrentRuns = 3`（可配），防止用户开 20 个 agent 打爆 API 配额 |
| 前端 | 会话 tab 条（对齐 OpenCode desktop「each session in its own tab」）；每 tab 独立 `streaming`/`streamText`/`error` 状态；后台 tab 显示「运行中」徽标，完成时通知 |
| **交付物语境** | 「并行 agent」在 coding agent 里通常指**同一仓库上多个独立任务**（各自一个会话/分支），而不是「同一会话里多个 agent 改同一批文件」。**因此必须与 P0-1 的会话树 + P1-1 的每文件队列一起做**——否则并行改动会互相踩踏 |
| 明确不做（当时） | 同一会话内的 subagent 嵌套（Pi 明确 skip，OpenCode 有但需要 child session 基础设施）；worktree 隔离（需要 Git 依赖，留待 P5）。**后续已变**：worktree 隔离见 P5-4；单层 subagent（不做嵌套）见 P47 / GAP_PLAN B2a |
| 验收 | ① 会话 A 运行中可在会话 B 发起生成，两者都正常；② 停止 A 不影响 B；③ 超过并发上限时排队而非报错；④ 应用退出时所有 run 被取消并等待；⑤ `go test -race` 覆盖并发路径 |
| 测试 | `run_registry_test.go`（并发起停、精确取消、上限排队、shutdown 兜底） |

**P4 实施记录（2026-11-09，已完成）**

| 交付 | 落点 |
|---|---|
| 注册表 | `run_registry.go`：`Begin(ctx, sessionID, cancel)`（同会话拒绝 / 超限排队可取消 / 拿槽后二次检查）、`End`（幂等释放槽位）、`Cancel`/`CancelAll`、`IsRunning`/`ActiveSessions`/`ActiveCount`、`Wait(timeout)` |
| 接入 | `ChatService` 去掉 `streaming`/`runMu`/`runCancel`/`runWG`，改持 `runs *RunRegistry`；`streamChat` 用 `Begin`/`defer End` 包整轮 |
| 精确停止 | `StopChat(sessionID)`；空 ID = 全局停止；`shutdown()` = `CancelAll` + `Wait(5s)` |
| 事件带会话 | `chatDelta` 增 `SessionID`；`streamOnce` 带 sessionID 参数并写入 delta |
| 前端并行 | `streamsRef: Map<sid, {text,reason,diffs,committed}>` 每会话缓冲；`runningSessions` 派生当前会话的 `streaming`；`commitStream(sid)`/`finalizeStream(sid)` 只把**当前可见会话**的回复并入 `messages`，后台会话由落盘+重载呈现 |
| 可见性 | 侧栏「运行中」徽标；`ActiveRuns()` / `MaxConcurrentRuns()` 绑定 |
| undo 守卫 | 改为按会话判断（其它会话在跑不影响本会话回滚） |
| 测试 | `run_registry_test.go` 12 个（含端到端两会话并行、停止 A 不影响 B）；`go test ./...` ✅、`-race` ✅ |

**P4 复验修复（2026-11-11）**：Go 侧与会话级缓冲都已按会话隔离，但前端三处守卫仍按
「当前会话是否在流式」拦截操作，导致验收①在 UI 层做不到（当前会话流式时无法切换/新建会话，
后台会话只能等它跑完）。修复：`newChat` 去掉 `streaming` 守卫；`selectSession` 只保留
`id === currentID`；`deleteSession` 只拦截「删除正在生成的当前会话」。
实机证据：两个会话生成窗口完全重叠（12:43:37→12:44:53 与 12:43:42→12:44:33）且都完整完成。
详见 ANALYSIS §P9 N9。

**与原计划的偏差（如实记录）**：

1. **未做「会话 tab 条」**。原计划对齐 OpenCode 的多 tab UI；实现时改为「侧栏运行中徽标 +
   按会话流缓冲」——因为本项目的导航模型是「工作区 → 会话列表」而非 tab，
   强行加 tab 与现有信息架构冲突。多会话并行能力（本项真正的价值）已完整具备，
   tab 化 UI 留作独立的交互改造。
2. **`runWG` 被并入注册表的 `wg`**。原计划保留独立 WaitGroup；实际用注册表内部的
   `wg`（`Begin` 加、`End` 减）更不易泄漏，且 `Wait` 只需一处。
3. **排队语义与「停止」的交互是新增设计**。原计划只写「超限排队」，实现时发现
   若排队用无界 `select`，用户点「停止」会永久卡住；因此 `Begin` 的等待必须
   `select` 在 `runCtx.Done()` 上（`TestRegistryQueuedBeginCancelable` 覆盖）。

---

### 阶段 P5 · 生态与形态（可选，不建议本轮推进）

| 编号 | 交付 | 决策建议 |
|---|---|---|
| P5-1 | 内部钩子体系 | 按 Pi 事件命名设计 Go 侧钩子：`session_start`/`turn_end`/`tool_call`（可 block/改写）/`tool_result`/`compaction`/`prompt`（准入前改写）。**先内部**，不做外部插件加载。**已完成 2026-11-10**：`hooks.go` 注册表（并发安全、首个 Block 即停、最后一个非空 Rewrite 覆盖、handler 报错降级不阻断）；`chat.go` 在工具循环 / `streamChat` / `buildConversation` 接线，`compaction.go` 在摘要前后改写；`hooks_test.go` 20 例 |
| P5-2 | MCP local 子集 | 仅 stdio，`tools/list`+`tools/call`，工具名 `<server>_<tool>`，走 P3 权限；不做远程 OAuth。**已完成 2026-11-10**：`mcp.go` `MCPRegistry`（声明式配置、幂等 `Sync`、`initialize` 握手 + 工具发现、`<server>_<tool>` 限定名解析、`killProcessTree` 优雅退出）+ `MCPToolSource` 进程级单例 + `execMCP`（JSON-RPC `isError` 作为内容返回）；`settings.go` `Settings.MCPServers` 声明式持久化 + `sanitizeMCPServers` 规范化；`permissions.go` `ActionMCP`；`tools.go` `executeToolCtx` 命中 MCP 即回投；`chat.go` 把 MCP 工具并入 `ToolDefinition`，设置保存后异步重连；设置页新增 MCP tab。`mcp_test.go` 19 例（含真实 stdio 子进程假服务器） |
| P5-3 | 撤销栈可视化 | 时间线式改动历史（比 OpenCode 的单步 `/undo` 更直观）。**已完成 2026-11-10**：`snapshots.go` `undoTimeline`（`snapshots`/`snapshot_files`/`redos` 三表合并、按 `created_at` 排序、节点上限 500、单节点文件上限 64、中文按 rune 截断）+ `UndoTimelineNode`（kind/seq/turn/keep/files/bytes/snippet/title/rollbackable/reviveMessages）+ `ChatService.UndoTimeline` 绑定；前端 `TimelineModal.tsx`（顶栏 `⟳` 入口、垂直时间线、快照节点可一键回滚、重做节点只读）+ `style.css` 时间线样式。`timeline_test.go` 9 例 |
| P5-4 | worktree 隔离 | 并行 agent 各占一个 Git worktree——需 Git 依赖，且 Windows 上 `git worktree` 行为需实测。**已完成 2026-11-10**：`worktree.go`（`WorktreeRegistry` 会话→worktree 映射 + `WorktreeInfo`/`WorktreeChanges`/`WorktreeStatus`/`WorktreeCreateResult` 模型 + `runGit` 无 shell 调用 + `gitRepoRoot`/`gitHasCommits`/`gitCurrentBranch`/`gitBranchExists`/`gitWorktreeDirty`/`gitWorktreeList` 探测 + `sanitizeSessionID` 路径逃逸防线 + `saveToStore`/`loadFromStore` 持久化）；`chat.go` `resolveWorkRoot` 把工具工作根（`runToolLoopObserved`/`prependToolGuidance`/`agentsGuidance`/Pi cwd/快照 containment 根）切到 worktree；绑定 `CreateWorktree`/`RemoveWorktree`/`ListWorktrees`/`WorktreeForSession`/`WorktreeStatus`/`WorktreeChanges`/`CommitWorktree`/`MergeWorktree`；前端 `WorktreePanel.tsx` + 顶栏 `⑂` 入口。**Windows 实测结论**（git 2.31.1）：空仓库 `worktree add` 失败（`Not a valid object name: 'HEAD'`）、同分支不能双检出、脏 worktree `remove` 拒绝（需 `--force`）、`remove` 保留分支、手删目录后需 `prune` |
| P5-5 | 自动更新 + 签名 | 外部依赖（证书 + 发布渠道）。**部分完成 2026-11-10**：**清单签名机制完整实现**——`internal/update`（`Manifest`/`Payload` + Ed25519 签名与验签 + 规范字节 + `PublicKeySet` 多密钥轮换 + semver 子集比较 + `Policy` 协议策略）+ `updater.go`（`UpdateService`：检查/下载/校验/原子替换 + 设置持久化 + 降级关闭）+ `authenticode_windows.go`（WinVerifyTrust 校验 PE 签名）+ `cmd/updater-sign`（发布方离线签发工具，私钥不入库）+ 前端 `UpdateTab.tsx`（设置 → 更新标签页）。**未完成（真外部依赖）**：① 代码签名**证书**（OV/EV 需向 CA 购买，有效期一年）；② **发布渠道**（CDN/对象存储域名与运维）——因此 `releasePublicKeys` / `releaseManifestURL` **默认留空**，自动更新整体关闭，行为与 P5-5 引入前一致。`internal/update` 21 例 + `updater_test.go` 9 例 + `updater_e2e_test.go` 2 例 + `cmd/updater-sign` 3 例 |
| P5-6 | Light 主题（**已完成 2026-11-09**） | `style.css` 加 `[data-theme="light"]` 变量组；`Settings.Theme`（dark/light/system）+ `matchMedia` 实时跟随系统；设置页下拉。注意 **OpenCode 的主题是 TUI 配置、Pi 是 TUI 主题**，二者都不是 GUI 参照，所以这是本项目自己的事。`TestThemeCSSHasLightTokens` 断言 light 块覆盖了 `:root` 的全部非 radius 令牌——只「加了个块」但漏键会得到混搭配色 |

---

## 3. 依赖图与关键路径

```
P0-1 会话树/context_edit ──┬──> P0-2 压缩 ──> P0-3 事件 ──> P0-4 usage
                           │
                           └──> P1-1 每文件队列 + 工具并行 ──┬──> P2-1 diff 评审
                                                          └──> P2-2 快照/undo
                                                                    │
                                            P3 权限/信任/AGENTS ────┤
                                                                    │
                                                                    └──> P4 并行多 agent
```

**关键路径（按交付物验收）**：
`会话树` → `每文件队列` → `diff 评审` → `快照/undo` → `并行多 agent`。

**为什么是这个顺序**：
- 没有会话树，undo 无法定义「回滚到哪个边界」；
- 没有每文件队列，diff 会看到交错写入的中间态；
- 没有 diff，用户无法判断这次改动该不该保留（undo 就失去意义）；
- 没有 undo，并行多 agent 一旦互踩就无法收拾。

这条链就是「**改动可见 → 改动可审 → 改动可逆 → 多任务不互踩**」的信任链。

---

## 4. 每阶段通用验收清单

- [x] `go test ./...` 通过（**2026-11-11**：410 个，其中 `internal/update` 21 + `updater_test.go` 9 + `updater_e2e_test.go` 2 + `cmd/updater-sign` 3 共新增 35 个），新增测试 ≥ 该阶段用例数
- [x] `go test -race ./...` 通过（P0 事件、P1 队列、P2 快照、P4 run registry 必须覆盖并发）——**2026-11-10 P5-5** 56.0s 通过
- [x] `wails3 generate bindings` 成功，新方法/事件出现在 `frontend/bindings`（**2026-11-10**：5 Services / 97 Methods / 1 Enum / 62 Models / 13 Events，新增 `UpdateService` 与 `UpdateInfo`/`UpdateSettings`/`UpdateDownloadInfo`）
- [x] `tsc --noEmit` 0 error（**2026-11-10 P5-5**）
- [x] `vite build --mode production` 成功（**2026-11-10 P5-5**：620.00 kB JS + 1.06 kB CSS）
- [x] `go build -o deepseek-desktop.exe .` 成功且含最新 dist（**2026-11-10 P5-5**）
- [x] `README.md` 功能清单 / 核心文件表更新（并把「定位」改为 AI Coding Agent）（**2026-11-10 P5-5** 追加自动更新）
- [x] `ANALYSIS.md` 验收矩阵追加该阶段结果（**2026-11-10 P5-5**：§2 P20 + §3 矩阵 + 测试构成）
- [x] `COMPOSABILITY.md` 追加「文件系统逆操作」（仅 P2-2）（**2026-11-10 P5-5** 一并补 §3.3 签名与可信更新小节）
- [x] 实机 WebView2 验证（**2026-11-10 已完成**，见 `ANALYSIS.md` §5：真实启动 + 截屏 + UIA；此前「本环境无 WebView2」结论已推翻）

---

## 5. 明确不做（防止范围蔓延）

1. **换技术栈**（TS/Bun/Electron/Solid）或**换会话存储格式**（改 JSONL 文件）——单 exe 26.3 MB + SQLite 是本项目核心优势。
2. **放弃内置工具改用 `codemode`**——Go 侧需嵌入 JS 引擎（goja/quickjs），收益不确定；先做工具并行。
3. **抄 Pi 的「无权限系统 + 容器化」**——桌面 GUI 用户不会开容器；抄 OpenCode 的规则表。
4. **同会话内 subagent 嵌套 / plan mode**——Pi 明确 skip；OpenCode 有但需 child session 基础设施。**后续修正**：plan mode 见 P43；单层 subagent（可派生、但子代理不再派生）见 P47。
5. **远程 MCP OAuth / CIMD / DCR、25+ formatter、内置浏览器、Lighthouse**——投入产出比低或超边界。
6. **provider 原生加密 checkpoint、后台预摘要、跨模型 checkpoint 迁移**。
7. **LSP**——Pi 与 OpenCode V2 都没有，不是对标项。

---

## 6. 阶段终态（2026-11-10，全部已完成）

| 阶段 | 入口 |
|---|---|
| P0 | 每轮挤压、上下文快照、队列入场、每请求 token 计量 |
| P1 | 工具并行/每文件串行、`powershell`、工具输出上限、diff 评审 |
| P2 | 细粒度 diff 评审 UI、文件快照 / undo / redo |
| P3 | **权限规则表 + 三态审批（FIFO 排队，一次只弹一个）** + 项目信任 + AGENTS.md + Prompt 模板 |
| P4 | 每会话 run 注册表（不同会话同时生成，受默认 3 的窗口限制） |
| P5 | **P5-1 内部钩子体系（已完成 2026-11-10）** + **P5-2 MCP local stdio 子集（已完成 2026-11-10）** + **P5-3 撤销栈可视化（已完成 2026-11-10）** + **P5-4 Git worktree 隔离（已完成 2026-11-10）** + **P5-5 自动更新机制（已完成 2026-11-10，证书与发布渠道待外部）**（见 §2 表内详情） |
| P15 | 三态确认模态（替代旧 `window.confirm`）+ 模型工具调用实机验证 |

**测试全量**（2026-11-11，410 个）：`go test ./...`（410 个：P0–P4/P15/P5-1 既有 332 + P5-2 `mcp_test.go` 19 + P5-3 `timeline_test.go` 9 + P5-4 `worktree_test.go` 15 + P5-5 `internal/update` 21 + 应用层 `updater_test.go` 9 + `updater_e2e_test.go` 2 + `cmd/updater-sign` 3 = 410，其中 3 个环境/helper 跳过）/ `go test -race` / `go vet` / `tsc --noEmit` / `vite build --mode production`（620.00 kB JS + 1.06 kB CSS）/ `go build -o deepseek-desktop.exe .` 六项命令全绿。

**P5-1 交付要点**：`hooks.go`（`HookRegistry` + `HookEvent`/`HookOutcome` + `applyPromptHooks`）实现「首个 Block 即停、最后一个非空 Rewrite 覆盖、handler 报错降级不阻断」的语义；`chat.go` 在 `runToolLoopObserved` 的 `tool_call`/`tool_result`、`streamChat` 的 `session_start`/`turn_end`、`buildConversation` 的 `prompt` 接线；`compaction.go` 在摘要前后改写 `CompactionPrompt`/`CompactionSummary`。`Hook.Handler` 带 `json:"-"`，函数不暴露给前端；`Hooks()` / `SetHookEnabled()` 走 Wails 绑定作为扩展点接口。
**2026-11-10 澄清**：生产路径从未注册任何 hook，这两个绑定当前恒为空/无操作，
因此**没有也不应做**设置页开关 UI（给恒空列表做开关是假功能）——见 `ANALYSIS.md` §P22。

**P5-2 交付要点**：`mcp.go` `MCPRegistry`（声明式配置 + 幂等 `Sync` + `initialize` 握手/工具发现 + `<server>_<tool>` 解析 + `killProcessTree` 退出）；`MCPToolSource` 进程级单例（`SetMCPSource`/`GetMCPSource`）让 `execMCP` 回投调用，`isError` 作为内容返回；`sanitizeMCPServers` 规范化（空名/空命令/含空白名丢弃、重名后者覆盖）；`settings.go` 声明式持久化 + 保存后经 `SettingsService.OnSave` 异步重连（无需重启）；`tools.go` 在内置分支前命中 MCP；`chat.go` 把 MCP 工具并入 `ToolDefinition`；`permissions.go` `ActionMCP`；设置页新增 MCP tab（`MCPTab.tsx`）。

**实机验证**（`ANALYSIS.md` §5）：真实启动 + 截屏 + UIA；对话落地、`usage_json` 落盘、三态模态组件 DOM 可见性均可观测。P5-2 的 MCP tab 复用同一套绑定/设置页模式，Go 侧工具发现与调用由 `mcp_test.go` 的真实 stdio 子进程覆盖。P5-3 的时间线同样复用该绑定模式（顶栏入口 + 独立模态），其数据层语义由 `timeline_test.go` 的撤销栈不变量覆盖。

**P5-3 交付要点**：`snapshots.go` 新增 `undoTimeline`（`snapshots` + `snapshot_files` + `redos` 三表合并、按 `created_at` 升序、同刻 snapshot 在前、节点上限 500、单节点文件上限 64、摘要按 rune 截断 240）+ `UndoTimelineNode`（`kind`/`seq`/`turn`/`keep`/`files`/`totalBytes`/`messageSnippet`/`title`/`rollbackable`/`reviveMessages`）+ `snapshotFileList`/`undoAction`/`truncateRunes` 辅助 + `ChatService.UndoTimeline` 绑定；前端 `TimelineModal.tsx`（顶栏 `⟳` 入口、垂直时间线、快照节点一键回滚、重做节点只读、流式生成时禁用回滚）、`Topbar.tsx` 增加入口、`style.css` 追加时间线样式。**关键不变量**：节点的 `Keep` 可直接喂给 `planUndo`，回滚集合的最早 turn 恰等于该节点 `Turn`（`timeline_test.go` 逐节点断言）。

**P5-4 交付要点**：`worktree.go` `WorktreeRegistry`（会话→worktree 映射，并发安全）+ `WorktreeInfo`/`WorktreeChanges`/`WorktreeStatus`/`WorktreeCreateResult`/`WorktreeFileState` 模型 + `runGit`（**无 shell 调用**，参数数组传递，带 30s 超时）+ `gitRepoRoot`/`gitHasCommits`/`gitCurrentBranch`/`gitBranchExists`/`gitWorktreeDirty`/`gitWorktreeList` 探测 + `worktreesDir`（放在**应用数据目录**下，不污染用户仓库）+ `sanitizeSessionID`（路径逃逸防线）+ `saveToStore`/`loadFromStore`（`app_config` 持久化，跨重启恢复）；`chat.go` `resolveWorkRoot` 把工具工作根切到 worktree（同时作用于 `runToolLoopObserved` 的 workDir、`prependToolGuidance`、`agentsGuidance`、Pi 子进程 cwd、快照 containment 根）；`main.go` 启动时 `loadWorktreesFromStore`；绑定 8 个方法（`CreateWorktree`/`RemoveWorktree`/`ListWorktrees`/`WorktreeForSession`/`WorktreeStatus`/`WorktreeChanges`/`CommitWorktree`/`MergeWorktree`）；前端 `WorktreePanel.tsx` + 顶栏 `⑂` 入口 + `style.css` 样式。**降级原则**：无 git / 非仓库 / 空仓库 → `Created=false` + 原因，**不报错**，行为与 P5-4 之前完全一致。**安全默认**：脏 worktree 的 `remove` 被拒绝（不 `--force`），避免误删 agent 产出。

**P5-5 交付要点**：`internal/update`（纯逻辑包，可跨平台复用）——`Manifest`/`Payload` + `Sign`/`Verify`（Ed25519，签名覆盖 **Payload 的规范 JSON 字节**）+ `PublicKeySet`（多密钥轮换，按 `keyId` 挑选）+ `ParseVersion`/`Compare`/`IsNewer`（semver 子集，预发布版低于正式版，**不降级**）+ `Policy`（协议策略：生产只接受 https，测试经显式开关放宽）+ `FetchManifest`/`Check`/`DownloadAndVerify`（**先验清单签名、再验产物哈希**，哈希不符删除已下载文件）+ `HTTPDownloader`（边写边算哈希、临时文件 + rename、体积上限）；`updater.go` `UpdateService`（检查/下载/校验/原子替换 + `update.json` 设置持久化 + 降级关闭）+ `authenticode_windows.go`（`WinVerifyTrustEx` 校验 PE 签名，`UIChoice=WTD_UI_NONE` 不弹窗，校验后必须 `CLOSE` 释放资源）；`cmd/updater-sign`（发布方离线签发工具：`-genkey` / `-key` / `-version` / `-url` / `-sha256` / `-size` / `-out`，**私钥不入库**）；前端 `UpdateTab.tsx`（设置 → 更新标签页）+ `SettingsModal` 增加 `update` tab。**关键安全属性**：下载地址写在**被签名的清单**里，因此攻击者即使控制 CDN 也无法投递被篡改的产物；清单被改（哪怕只改 URL）→ 验签必失败（`updater_e2e_test.go` 专门断言这一点）。**未完成（真外部依赖）**：代码签名证书与发布渠道——`releasePublicKeys`/`releaseManifestURL` 默认留空，自动更新整体关闭。

**P0-5 费用估算（2026-11-10 补齐，原「费用/定价表不做」关闭）**：P0-4 只交付 token 计量，
用户看得到 `1663 in · 69 out` 却不知道花多少钱。新增 `pricing.go`（约 330 行）：
本地可编辑的 `pricing.json`（首次运行写示例表并带「示例价，请校准」note）、
规则匹配「精确 > 最长前缀通配 > `*` 兜底」、金额 = 未命中输入/1e6×输入价 + 命中输入/1e6×缓存价
+ 输出/1e6×输出价。**三条不编造原则**：匹配不到/单价为 0/全零占位 usage → **不显示金额**
（绝不显示 `0`，那会被读成免费）；缓存价未配置按全价（保守）；混币种在会话累计里不相加，
另给 `pricedMessages` 说明「有多少条真的计了价」。接入点选在 `streamOnce`——
唯一同时知道 model 与 usage 的位置，在 `recordUsage`/`emitUsage` 之前算，
保证缓存/事件/落盘三处一致。前端新增 `cost.ts` 与消息脚注 `≈$0.000969`、composer `Σ` 金额。
`pricing_test.go` 14 例；实机落盘 `cost:0.0009695` 与手算完全一致（截图 `.verify_cost.png`）。

**工具调用 E2E 已实机走通（2026-11-10 补齐，原「待办」关闭）**：此前记录「`miaoshou/LongCat-2.5` 不返回 `tool_calls`，故三态模态未实机触发」。本轮在网关 355 个模型中筛出**确实返回 `tool_calls`** 的模型（`aggregate/deepseek-v4-pro`、`aggregate/glm-5`、`aggregate/kimi-k2-6`、`aggregate/doubao-seed-code`、`aggregate/hy3-x` 等），并用 `aggregate/deepseek-v4-pro` 跑通「模型 → `bash` 工具调用 → 三态确认模态 → 执行/拒绝」完整链路：
- **拒绝**：工具不执行、`permissions.json` 不写规则、会话正常继续（截图 `.verify_toolconfirm.png`）
- **仅本次**：命令真实执行并回填 stdout、仍不写规则（截图 `.verify_toolexec.png`）
- **总是允许**：真实写入 allow 规则（`permissions.json` 出现 `{"action":"shell","resource":"git status","effect":"allow"}`），且**复合命令按子命令逐条写入**、`git status` 重复授权时**幂等不重复**（截图 `.verify_toolalways.png`）

断言要点：**reject 与 once 都不持久化规则，只有 always 写规则**——与设计一致。

**实机顺带发现的正确行为（值得记录）**：模型常把命令写成 `pwd && ls -la && git status` 这种**复合命令**。
即使 `git status` 已授权，界面**仍会弹框**——因为 `scanShellCommand` 把它拆成 `pwd` / `ls -la` / `git status`
逐条求值，只有**全部子命令都已 allow** 才免弹框。这是**正确的失败方向**（宁可多问一次），
而非「整条命令里含一个已授权子串就放行」的漏洞。该语义已由
`TestConfirmCompoundCommandNeedsAllSubcommandsAllowed` 与
`TestConfirmAllowShortCircuitsWithoutUI` 钉住（后者的关键是测试环境无 Wails UI →
ask 恒为 false，故返回 true 只可能来自 allow 短路）。
---

### 阶段 P6 · 前端测试框架 + 性能画像（2026-11-11）
**前端测试框架**：此前前端只有 `tsc --noEmit` 静态检查，**运行时行为零验证**。
引入 `vitest + jsdom + @testing-library/react`（`pnpm test` / `pnpm test:coverage`），
并把虚拟滚动的窗口计算抽成纯函数 `virtualWindow.ts` 以便单测。共 **31 例**：
金额格式化契约、fmtCtx 量级边界、`genId` 唯一性、`useEscapeClose` 的绑定/解绑/阻止冒泡/重绑定、
虚拟滚动 9 个窗口边界。三块纯逻辑 **100% 覆盖**；组件层仍 0%（如实记录，见 ANALYSIS §P24）。

**性能/内存画像**：`bench_test.go` 10 条热路径 benchmark + `PERFORMANCE.md`。
核心结论：纯计算零分配亚微秒；`activeBranch` 占 71% 分配量但只在数千条消息的极端会话下才有感
（典型会话 < 360 KB/次）；运行时冷启动 43 MB、打开 3000 条会话峰值 76 MB（虚拟滚动把 DOM 压到
33 个可见元素）；DB ≈ 508 B/条。**未发现需要立即优化的缺陷**。

**门禁增量**：`pnpm test`（31 例）纳入常规门；`pnpm test:coverage` 可选。
**P6 追加：会话分支 /tree + /fork（2026-11-11）**——第 50 行「P1：加 `parent_id`，做 `/tree` + `/fork`”
的**后半段终于补上**（`parent_id` 自 P0-1 就在，但树一直退化成链）。
新增 `branch.go` + `sessions.active_leaf_uid`（schema v10）：

- `activeBranch(entries, leafUID)` 改为从**指定叶子**回溯；10 个调用点全部改为先取活动叶子
- 追加消息 / context_edit / compaction 后**推进**活动叶子（关键：不推进则 context_edit
  成为叶子子节点、脱离回溯路径，省略/替换会失效——由两个既有 undo 测试当场抓住）
- `BranchTree` 返回 depth / 活动叶子 / 活动路径 / 子节点数；`ForkSession` 复制「根 → 指定叶子」
- 前端 `BranchModal.tsx` + 顶栏 `⎇`：从这里继续 / 分叉到此

实机验证：6 条 → 从第 2 条续写 → 树出现真正的兄弟节点 → 切回原叶子 6 条完整恢复 →
两个 fork（6 条 / 2 条）各自独立。详见 `ANALYSIS.md` §P26。
**P27 追加：自动重试（2026-11-11）**——此前只有「上下文溢出 → 压缩并重试一次」，
没有通用 provider 重试；一次瞬时 503 就让整轮对话失败。新增 `APIError`（带状态码）
+ `isRetryableError` + `runTurnWithRetry`（指数退避）+ 设置三项 + `chat:retry` 事件。

**两条硬性安全边界**（写入代码注释与测试）：
1. **工具执行过就绝不重试**（bash/powershell 有副作用，重跑必然二次执行）；
2. **流式中段失败不重试**（用户已看到半成品，重试会重复）。

实机用 mock 网关（前两次 503、之后转发真网关）验证 **503 → 503 → 200**，
状态栏显示 `🔁 请求失败，8s 后重试（第 1/3 次）`。详见 `ANALYSIS.md` §P27。
**P33 追加：收尾打磨（2026-11-11 深夜）**——① `entriesTokenEstimate` 补算 `branch_summary`（contextMessages 会注入它，计量不算则 composer 占用偏低、阈值判断偏晚）；② clone/fork 标题区分 `(clone)`/`(fork)`；③ `scripts/flake-hunt.ps1` 固化偶发失败抓取器。

**P32 追加：/clone + LLM 分支说明（2026-11-11 晚）**——对齐 Pi 的最后两项。`CloneSession` = 取活动叶子转调 `ForkSession`；`AppendBranchSummary` + `contextView` 按「父节点在活动分支上」收集，`contextMessages()` 作为 system 消息注入；`SummarizeBranch` 走 LLM。**过程中修掉一个真缺陷**：`SummarizeBranch` 最初直接用 `settings.BaseURL`，网关模式下会拿网关 key 打官方地址 → 401；改为走 `resolveChatEndpointFor()`（任何新增 provider 调用都必须走它）。

**P53 追加：真实第三方 MCP server 联调（2026-11-13）**——P52 边界项闭环：联调对象为官方参考实现 `server-everything`（streamableHttp 模式，官方 TS SDK 构建），探针 `TestLiveRemoteMCP`（默认 SKIP）+ `scripts/verify-remote-mcp.ps1`（起 server → 跑探针 → 回收）。7 项全过：真实会话 / 13 工具 / echo 往返 / 7 资源 / 4 提示 / 会话过期重初始化 / 多轮稳定。**抓到真实协议差异并修复**：官方 SDK 对无效会话返回 HTTP 400 + -32000，非规范推荐的 404 —— 客户端两种都处理，`TestMCPHTTP400InvalidSession` 回归。教训：mock 只能覆盖想象中的边界，真实 SDK 与规范文本的偏差只能联调暴露；mock 与联调互补而非替代。详见 `ANALYSIS.md` §P52 补充。
**P52 追加：远程 MCP（2026-11-13）**——C1 完成（暂缓的前提被解决：mock 远程 server + mock OAuth AS 全链路自测客户端侧）。三层：Streamable HTTP 传输（Mcp-Session-Id 会话、JSON/SSE 双形态、404 重初始化、401 自动 refresh）、OAuth Authorization Code + PKCE S256 + 回环回调 + token 落盘（0600 + 路径穿越防护）、Resources/Prompts 逐项只读工具（refTable 映射安全化名 → URI/模板名）。`MCPServerConfig` 加 URL 字段，registry 按配置分派传输。两个实测问题：mock 会话登记键错误（吃透会话语义）、ToolDefinitions 漏掉 HTTP 服务器表（能力进注册表但没进暴露面）。10 个测试，全量门禁全过。详见 `ANALYSIS.md` §P52。
**P51 追加：外部插件 stdio JSONL（2026-11-12）**——C2 完成：插件 = 用户配置的本机可执行文件（长驻子进程，单行 JSON，非 JSON-RPC——插件作者不必实现 RPC 栈；MCP 暴露能力、插件暴露干预点）。分发在内部钩子之后；插件 Block 覆盖一切；失败降级；5s 超时；连续 5 败自动停用。**项目级不可配置**（clone 仓库 ≠ 执行任意代码）。三个测试抓出的产品缺陷：start() TOCTOU 生成孤儿进程（并发 dispatch 实测）、外部插件被空内部注册表挡死（hooks.Enabled 提前返回）、Windows 句柄异步释放撞 TempDir 清理。C1 远程 MCP 暂缓（无法闭环验证——与 C3 同一逻辑）；C3 维持不做。10 个测试，全量门禁全过。详见 `ANALYSIS.md` §P51。
**P50 追加：定时任务 schedule（2026-11-12）**——B4 完成（B 阶段收官）：`scheduled_jobs` 表（schema v15）+ `schedule_create/list/cancel/resume/delete`（jobEnabled 默认关）。三种触发 once/daily/interval（cron 刻意不做）；到点 = prompt 落库为用户消息 + 跑一轮（复用权限/压缩/快照全部基础设施）；先写 DB 再异步执行（at-most-once）；错过补跑只补 24h 内的 once（防 stampede）；max_runs 用完即停（fire 内查，不等下一轮）。**状态归属判别式第三次应用**：作业必须重启后生效 → 回 DB（todos 表 → subagent/team 内存 → 本项 DB，同一判别式得出相反选择）。三个实测问题：Duration 纳秒对毫秒时间戳差 10⁶ 倍、Stop 双重解锁 panic、max_runs 检查放错位置。11 个测试，全量门禁全过。详见 `ANALYSIS.md` §P50。
**P49 追加：项目级 config.jsonc（2026-11-12）**——B3 完成：`<工作区>/.deepseek-desktop/config.jsonc`（Settings 白名单子集）+ 合并顺序 default ← global ← project ← request-override + 信任门槛（未信任不生效，degrade-not-block）+ `$schema` 随前端分发。三个实测问题：合并顺序第一版包反（测试抓到）、P32 的 ScopedBaseURL 硬断言在包装层失效（改接口 + 回归）、`filepath.IsAbs("/x")` 在 Windows 为 false（补显式检查）。白名单用独立结构体而非「从 Settings 挑字段」——未来新增敏感字段不会默认进入项目可覆盖范围。11 个测试，全量门禁全过。详见 `ANALYSIS.md` §P49。
**P48 追加：Agent 团队（2026-11-12）**——B2b 完成：`team_create`/`team_status`/`team_results`/`team_cancel`（设置默认关）+ **零 schema 变更**（团队是运行时概念，成员 = 真实子会话，复用 B2a 注册表与终态钩子）+ 有界并发（8 成员 / 同时 2 个）+ 共享目标注入 + 按任务顺序确定性汇总 + `team:settled` 通知收敛 + `TeamPanel`。四个决策：主动回退 v14 表（避免破坏 export/import，回退时误吞 v13 迁移块被全量测试抓到）、自己限流不靠 RunRegistry 排队、终态 first-wins（取消与失败路径竞争）、单层约束复用 DB 父子关系。13 个测试，全量门禁全过。详见 `ANALYSIS.md` §P48。
**P47 追加：后台子代理（2026-11-12）**——B2a 完成：`spawn_agent` / `agent_status` / `agent_result`（设置默认关）+ `sessions.parent_session_id`（schema v13，导出/导入保真）+ 单层约束（读 DB 父子关系，子会话不发 subagent 工具）+ 侧栏「↳」徽标 + `subagent:settled` 父会话通知。四个实测坑：后端不落库 assistant（子代理须自己收 delta 补落库）、Wails Emit 异步分发（退订/排空必须在 goroutine 内 streamChat 之后）、`getSubagent` 返回指针造成 `-race` 数据竞争（改值副本）、旧迁移测试硬编码版本 12（改 `currentSchemaVersion`）。12 个测试，全量门禁全过。详见 `ANALYSIS.md` §P47。

**P46 追加：Code Mode（2026-11-12）**——B1 完成：goja 沙箱（只注入 tools/console，无 fs/net）+ tools.call/callAll（Go 侧并发）+ 双执行器共用工具层；三个实测细节（IIFE 包裹、超时取更早 deadline、工具错误作为值）。14 个测试 + 实机验证（一次调用并行读 4 文件）。

**P45 追加：工具结果修剪（2026-11-12）**——A8 完成（A 阶段最后一项）：压缩分两级，第 0 级确定性修剪长工具结果（零 LLM 成本、非破坏性），仍超才 LLM 摘要。实测挂死 bug：外层按字节、内层按 rune 判定资格 → 中文内容无限空转（已修 + 加无进展保护）。14 个测试。

**P44 追加：持久 shell（2026-11-12）**——A7 完成：观察式（探针 dump cwd+env 差集，下次应用），cmd `&` 前不能留空格、PowerShell 用 `-EncodedCommand`；10 个测试（4 个走生产入口 `execBashWithProgress` 的真实功能测试）。

**P43 追加：计划模式（2026-11-12）**——A6 完成：`/plan` 开关 + 「只调研不执行」指引注入 + `exit_plan_mode` 条件准入与审阅窗（批准/继续规划带反馈）；状态走 `sessions.plan_mode`（schema v12）并**从一开始就同步导出/导入**（P36 教训）；实机闭环验证，抓到并修掉「批准后徽标不消失」（本地 state 与 DB 双写只写一边）。

**P42 追加：Windows ACL 沙箱（2026-11-12）**——A4 完成：能力 SID + `CreateRestrictedToken`（WRITE_RESTRICTED）+ `SysProcAttr.Token` 启动 shell；只约束写、读不受限；fail closed；自带诊断/修复绑定与内置技能。两个实测关键点：句柄需 DuplicateTokenEx 才能 CreateProcessAsUser、必须带 WRITE_RESTRICTED 否则读全挂。9 个真实功能测试（真造令牌真起进程）。

**P41 追加：instruction globs（2026-11-12）**——A3 完成：`instructionGlobs` 配置 + **自实现 `**` 递归 glob**（Go filepath.Glob 不支持）+ `..` 逃逸防护 + 与 AGENTS.md 共用预算；实机用 capture-gateway 捕获请求体验证注入内容。顺带把 AGENTS.md 移出 `UseTools`（第 7 处「能力归属」同类缺陷）。

**P40 追加：PDF 附件 + 大图降采样（2026-11-12 凌晨）**——A2 完成：PDF 附加时纯 Go 提取（BSD-3 库、≤20MB、加密/扫描件明确报错），图片 >4MB/长边 >2048 前端 canvas 降采样；真实 PDF 端到端验证（含 CJK）。

**P37/P38 追加：question + todo 工具（2026-11-12 凌晨）**——A1 模型主动提问（fail-informative 降级、独立注册表、QuestionDialog 选择按钮组）；A5 任务清单（schema v11 独立 `todos` 表、ToolEnd 实时刷新、TodoPanel）。实机验证：模型调用后 DB 落库、面板渲染 ◐/☐ 状态。

**P36 追加：导出/导入保真活动叶子（2026-11-12）**'——`Session.ActiveLeafUID` 随导出/导入往返，分支状态不再静默丢失。回归 `TestExportImportPreservesActiveLeaf`（首跑抓到 `ExportSessionsJSON` 走 `ListSessions` 不带叶子的第二层问题）。

**P35 追加：队列管理 UI（2026-11-12）**'——排队消息可查看明细、可单独撤回（队头撤回回编辑器）。用 slow-gateway mock 实机验证：KEEPME/REMOVEME 两条 → 撤回 REMOVEME → DB 统计 KEEPME 1 次、REMOVEME 0 次。

**P34 追加：收尾打磨 + 最终验收（2026-11-12 凌晨）**——① branch_summary 计入 token 计量；② clone/fork 标题区分；③ flake-hunt 固化（25 轮长跑全绿）；④ 排队提示按会话隔离；⑤ 全量自查无第 6 处。**串行全验收七项全过**（六项命令 + combo 15/15 + branch 11/11），详见 `ANALYSIS.md` §P34。

**P31 追加：组合压测脚本化（2026-11-11 晚）**——把 §P30 的手工场景固化成 `scripts/combo-test.ps1`（15 条断言、自动搭/清现场、退出码 0/1/2、连跑 4 次全绿）。

**P30 追加：组合压力测试（2026-11-11 晚）**——并行 + 排队 + 压缩同时发生全部正确；另修掉 `Sidebar` 的 `+ 新建对话` 按钮残留的 `disabled={streaming}`（与已去守卫的 `newChat` 处理器自相矛盾，流式中根本建不出新会话）。

**P28 追加：排队消息 steering / followUp（2026-11-11）**——`send` 原本第一行就
`if (... || streaming ...) return`，**流式中发送的消息被直接丢弃**。现在 composer
不再禁用，流式中 Enter 排队（`📥 已排队：本轮结束后自动发送`），`agent:settled`
（非中止）自动发出；**中止时退回编辑器**（Pi 语义）。流式中按钮拆成 `排队` + `停止`。

实现中修掉一个真 bug：`drainQueue` 用 `useMemo` 的 `runningSet`（渲染期快照）判断
「还在跑」，而 `offSettled` 先 `setRunningSessions` 再同步调用它 → 读到旧值 →
**排队消息永远发不出去**。改为同步可变 ref `runningRef` + 统一的 `updateRunning`。

实机验证：长文生成中排队 → 本轮结束后 DB 出现该消息与回复；排队后中止 →
文本回到 composer、DB 中无该消息。详见 `ANALYSIS.md` §P28。
**P29 追加：Skills 技能体系（2026-11-11）**——对齐 Pi 的 agentskills.io 规范。
一个 skill = 目录 + `SKILL.md`；全局 `<应用数据目录>/skills/` 与项目
`<工作区>/.agents/skills/`（项目优先，**项目级需信任**）；**只把 name+description+path
注入 system prompt**，正文由 `/skill:<name> [参数]` 按需拉取。绑定 `ListSkills`/`ExpandSkill`。

实机修掉两个真缺陷：
1. **BOM 导致技能全部漏掉**（`TrimSpace` 不剥 U+FEFF → frontmatter 解析失败）；
   同一个坑也存在于 `parsePromptTemplate`，一并修。
2. **技能注入挂在 `if settings.UseTools` 里** —— 关掉工具会连带丢掉技能体系；
   移出后模型从「编造 7 个技能」变成「精确列出 2 个真实技能」。

详见 `ANALYSIS.md` §P29。