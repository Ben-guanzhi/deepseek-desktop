# DeepSeek Desktop 深度分析与功能补全（2026-11-09）

> 方法：三套理论框架交叉审视 + 全量源码实证 + 基线测试/竞态检测。
> 基线：`go test ./...` 通过（3.7s）、`go test -race ./...` 通过（9.9s）、`wails3 generate bindings` 可用、
> `go build` 可用。**本文件同时是本次改动的验收清单**（每项标注「已修/待修」与对应测试）。

---

## 0. 项目现状速写

| 维度 | 事实 |
|---|---|
| 技术栈 | Wails v3.0.0 (Go 1.26) + React 18 / TypeScript / Vite 8；纯 Go SQLite (`modernc.org/sqlite`) |
| 规模 | 36 个 Go 实现文件（约 14.9k 行）+ 34 个测试文件 + 1 个前端 hook + `internal/update` 2+2 + `cmd/updater-sign` 1+1（**410** 个测试：407 通过 + 3 跳过）；前端 29 个 TSX/TS 文件；97 个 Wails 绑定方法 / 1 Enum / 62 Models / 13 Events（**历史基线，2026-11-09；当前值见 README**） |
| 分层 | `main.go` 组装 → `AppContext`（依赖感知组件容器）→ 4 个 Wails Service → `SessionStore`/`ChatService`/`SettingsService`/`HubService` |
| 已具备 | 流式 SSE、思维链、工具调用（7 工具 + 确认门禁）、工作区/归档/置顶、FTS5 中文搜索、备份/导入导出、DSH 网关/插件/账号池、Pi CLI、多模态附件、模型切换栏、Opencode 风格暗色 UI |
| 明确未做 | 系统托盘、全局快捷键、代码签名/自动更新、Light 模式、Prompt 管理、云端同步 |

---

## 1. 三套框架交叉审视

### 1.1 shi-spatiotemporal-composability：可组合性落地程度

论文的核心命题：把 effect/coeffect **从静态类型系统提升为运行时机制**——每次变更携带显式逆操作（时间可组合性），
依赖声明与解析由运行时中介完成（空间可组合性），从而支持运行中组件的卸载/热替换。

**本项目已落地的部分**（`COMPOSABILITY.md` 有完整定理→代码映射）：
- `AppContext.Set` 返回 undo；`Register(key, value, deps, dispose)` 声明依赖；`Close()` 用 Kahn 拓扑排序保证
  consumer 先于 provider（Theorem 70）；依赖环使环上组件永久失活并报告（§6.5）；`Isolate`/`Intercept` 实现 Σiso/Σinter；
  请求级 R1 覆盖走隔离层 + 右偏拦截器，不污染共享设置。
- 24 个单测覆盖合流性（Thm 80）、恢复精确性（Thm 68）、任意置换（Thm 43）、依赖环永久失活（§6.5）等。

**但按论文标准审视，仍有三处「文档化但未落地」**：

1. **Context 并未成为「唯一中介」**。`main.go:86-107` 的 4 个服务全部用 `Register`（直接 `c.store[key]=value`，
   绕过 `Set`/`ctx.effect`），`Resolve()` 只做 `Has()` 存在性检查、不注入依赖；`ChatService` 每次请求自己
   `ctx.Get("settings")` (`chat.go:92`)。`Set`/`PushDisposer`/`IsIndependent`/`GetTyped` 的生产调用者为 0，
   仅测试使用。论文的「所有交互经 Σ」是**测试里成立、生产里绕过**。
   → 本次不改架构（风险高、收益低），但在 §4 明确记录为「已知偏差」，避免误读。

2. **`Close()` 持 `c.mu` 执行外部 dispose**（`appcontext.go:190-206`）。dispose 若回调 `Get`/`Set` 即死锁。
   这违反论文「逆操作独立于上下文状态」的隐含前提（Def 42 独立性）。**已修**：锁内快照、锁外执行。

3. **`tool:confirm` 事件未注册**（`main.go:14-19` 只注册 4 个 chat 事件）。Wails v3 允许任意事件名发射，
   但未注册事件不生成类型、不校验负载（`events.go:314-319` 会 `warnAboutUnregisteredEvent`），
   前端只能裸字符串 + `any` 读字段。这是「空间可组合性」在**事件契约**上的缺口。**已修**：补注册 + 类型化。

**§8 future work 明确点名「self-evolving agent harnesses」**：本项目正是该桥接场景——
运行时可装卸的插件（`plugins.go`）、请求级设置热覆盖（`StreamChatScoped`）、依赖感知关闭，
本质上就是论文在 agent harness 上的预演。本次补全的托盘/快捷键属于 **orchestration inputs**
（对应演算里的 `O-Insert/O-Retire`，`γ ⇒ δ`），与生命周期规则（`L-*`）解耦，符合「无调度器、任意交错」的语义。

### 1.2 SICP：抽象与组合

- **「数据由其操作定义」/抽象屏障**：`SessionStore` 对外 API 稳定、内部从 JSON 换到 SQLite 未改契约，
  是正面的抽象屏障范例；但 `ExportSessionsJSON` 的 `exportMessage` 与 `StoredMessage` **各自定义一套字段**
  （`sessionstore.go:944-948` vs `:45-50`），屏障在导出边界被手工复制撕开 → 新增 `attachments` 列时
  只改了 `StoredMessage` 和 `ImportSessionsJSON`，**导出漏改**（数据丢失）。**已修**：统一为共享结构。
- **序列作为信号流接口**：SSE 解析应是 `(accumulate filter map)` 式的信号流管线，
  现实现 `streamOnce` 把「按行读、拼帧、解析、判终止」揉在一个循环里，缺少显式的阶段边界
  → 多行 data 帧丢失、截断流被当成功。**已修**：抽出 `parseSSEFrame`（纯函数）+ 显式 `sawTerminal` 状态。
- **高阶过程**：`ConfirmFunc` 是恰当的高阶抽象，但缺 `context` 参数导致无法组合「取消」这一 coeffect
  → 停止按钮在工具确认阶段失效。**已修**：`ConfirmFunc` 升级为 `func(ctx, tool, detail) bool`。
- **赋值破坏引用透明**：`accRef`/`reasonRef` 是可变累加器，前端 `commitStream()` 与事件回调
  **双重消费同一累加器** → 错误/停止路径丢内容。**已修**：单一 commit 入口 + 幂等。

### 1.3 CS:APP：系统边界与并发

- **并发：共享可变状态必须序列化**（Ch 12）。`SessionStore.autoBackupConfig/Ticker/Stop` 三字段被
  UI 线程、后台 goroutine、`Close()` 无锁并发读写 → double close panic、数据竞争。**已修**：`backupMu` 保护 +
  参数钳制（`IntervalHours<=0` 会让 `time.NewTicker(0)` **panic 整个应用**）。
- **进程与 ECF（Ch 8）**：`execBash` 用 `CommandContext` 超时只杀 `cmd.exe` 直接子进程，
  Windows 上孙进程继续持有 stdout 管道；`pi.go` 已用 `taskkill /T` 解决同类问题却未复用。**已修**：复用进程树终止。
- **虚拟内存/系统边界（Ch 9-10）**：`resolveToolPath` 的 `filepath.Join` 不阻止 `..` 逃逸，
  注释「允许访问工作区外的显式路径」与 UI 宣称的「工具以工作区为根」矛盾。**已修**： containment + 符号链接校验。
- **I/O 原子性（Ch 10）**：`atomicWriteFile` 在 Windows 先 `os.Remove(path)` 再 `os.Rename`——
  而 Go 的 `os.Rename` 在 Windows 本就用 `MOVEFILE_REPLACE_EXISTING` 原子替换；
  先删反而制造「rename 失败 → 原配置已丢」的窗口，且 `perm` 参数从未 `Chmod`。**已修**。
- **信息表示（Ch 2）**：Wails v3 把 Go `[]byte` 映射为 **base64 字符串**（生成器 testdata 明确
  `ByteSlice []byte // maps to string (base64)`），而 `$Create.ByteSlice` 只做 `null→""` 透传。
  前端 `new Blob([json])` 直接下载 base64、`ImportSessionsJSON(text)` 又传明文 → 迁移闭环断裂。
  **已修**：Go 侧导出/导入改 `string`，消除编码歧义。

---

## 2. 缺陷清单与优先级（实证）

### P0 · 数据/状态正确性

| # | 位置 | 问题 | 状态 |
|---|---|---|---|
| A1 | `tools.go:322-351` / `chat.go:101` | 工具确认 60s 阻塞，StopChat/退出无法中断；`time.After` 未 Stop | **已修** |
| A2 | `appcontext.go:190` | `Close` 持锁回调 dispose → 潜在死锁 | **已修** |
| A3 | `sessionstore.go:245-336,1111-1130` | 自动备份无锁竞争 + `intervalHours=0` panic + `keep<=0` 越界 | **已修** |
| A4 | `tools_exec.go:276` | bash 超时只杀直接子进程 + 超时返回 nil error | **已修** |
| B1-B6 | `chat.go:419-493` | SSE 多行 data 丢帧、截断当成功、取消伪装成功、finish 提前 break、`chat:error` 双发 | **已修** |
| C1/C2 | `sessionstore.go:826-884` | 恢复不清理 WAL 边车；`reopen()` 不重启备份 ticker、失败后 `s.db` 指向已关闭句柄 | **已修** |
| C3 | `sessionstore.go:938-993,1315-1393` | 导出丢附件、导入丢工作区/时序 | **已修** |
| C7 | `atomicfile.go:11-51` | `perm` 未生效 + Windows 先删后改名丢数据窗口 | **已修** |
| E1/F1 | `App.tsx:469,388-521` | 编辑后丢附件；导出/导入 base64 编码错配；设置「取消」不回滚 | **已修** |
| F2 | `App.tsx:633-653` | 搜索翻页被 debounce effect 重置回第 1 页（README:169 已知 bug） | **已修** |
| F3 | `hooks/useVirtualScroll.ts` | 滚动只写 ref 不触发重渲染 → 虚拟滚动实质失效；无 ResizeObserver；高度 Map 泄漏 | **已修** |
| F4 | `App.tsx:655-777,936-960` | `commitStream` 双重消费、停止/错误路径不落盘、`scopedReasoner` 不复位 | **已修** |

### P1 · 安全与健壮性

| # | 位置 | 问题 | 状态 |
|---|---|---|---|
| D1 | `tools.go:172-188` | 工作区 containment 缺失、`..` 逃逸、符号链接跟随 | **已修** |
| C4 | `sessionstore.go:1578-1694` | FTS `MATCH` 未转义（`"`,`*`,`AND` 触发语法错误）、LIKE 通配符未转义 | **已修** |
| C5 | `sessionstore.go:476-621` | 已提交事务后 `maybeAutoVacuum()` 失败仍向前端报 error；COUNT 在事务外 TOCTOU | **已修** |
| E3/E4 | `chat.go:305,515-527` | scoped BaseURL 覆盖被网关二次覆盖；匿名网关被本地 API Key 守卫拦下 | **已修** |
| E5 | `gateway.go:398-410` | 网关探测持锁做 4s 网络 I/O，并发请求串行阻塞 | **已修** |
| F5 | `App.tsx:155-882` | 多处 `await` 无 try/catch、错误只 console.error、会话切换不清编辑态 | **已修** |
| F6 | `main.go:14-19` | `tool:confirm` 未注册类型化事件 | **已修** |

### P2 · 功能补全（README V2 路线图）

| # | 需求 | 实现 | 状态 |
|---|---|---|---|
| G1 | 系统托盘 + 关闭最小化到托盘 | `app.SystemTray.New()` + 菜单 + `WindowClosing` hook | **已修** |
| G2 | 全局快捷键 | `GlobalShortcutManager.Register("Ctrl+Alt+D")` 唤起窗口 + 前端 Ctrl+N/K/, 等 | **已修** |
| G3 | 备份删除 | `SessionStore.DeleteBackup(name)` + UI 接线（原为「请手动删除」假功能） | **已修** |
| G4 | 停止生成完整接线 | commit + 落盘 + 状态复位 | **已修** |
| G5 | 工具确认类型化事件 | `RegisterEvent[toolConfirmRequest]` | **已修** |

### P3 · 转型为 AI Coding Agent（ROADMAP 阶段 P0-1，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| H1 | 会话为**扁平线性**，无法回到分叉点继续工作 | `messages` 增加 `uid`/`parent_id`/`entry_type`（schema v5）；`activeBranch` 从 leaf 沿 parent 回溯 | **已修** |
| H2 | 编辑消息直接 `UPDATE` 原始行 → 历史被永久改写、无法审计 | 改为追加 `context_edit`（替换），原始行不变；投影视图与搜索使用新内容 | **已修** |
| H3 | 删除消息直接 `DELETE` → 不可恢复，与 P2-2 undo 冲突 | 改为追加 `context_edit`（`replacement=NULL`）从上下文省略；raw 保留 | **已修** |
| H4 | 索引错位：编辑/删除按 `messages` 表 OFFSET 定位，而表中将混入 `context_edit` 行 | `resolveProjectedEntry` 按**投影列表**解析下标 | **已修** |
| H5 | 搜索结果内容取自 `m.content`（原始行），编辑后返回旧文本 | `projectSessionContent` 与 `projectContext` 同源；FTS/LIKE/Count 三路一致 | **已修** |
| H6 | `TrimMessages` 按表行数裁剪（混入 context_edit 后**过量裁剪**），且硬删会断裂 parent 链（后续编辑变孤儿、投影变空） | 改为按投影计数 + 追加省略；保留原始条目供 undo | **已修** |
| H7 | v1/v4 旧库升级时，schema 常量内的新索引引用尚不存在的列（`no such column: uid`） | 索引移出 schema 常量，由 `ensureEntryIndexes` 在迁移后创建 | **已修** |
| H8 | 旧版 JSON 迁移/旧导出导入写入的行没有树字段 → 分支回溯失效 | `backfillEntryTree` 幂等回填（确定性 uid + 线性 parent 链），在三处调用 | **已修** |

### P4 · 上下文压缩（ROADMAP 阶段 P0-2，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| I1 | 会话接近模型窗口时**整段重发**，长会话必然溢出；provider 报「too long」直接失败 | `compactContext`：超阈值摘要化早期历史 + 保留最近 N token；溢出时压缩并**重试一次** | **已修** |
| I2 | 摘要结果不持久化 → 每轮重算（成本、延迟、结果漂移） | `compaction` 条目写入会话树（`first_kept_uid` + `tokens_before`），`contextView` 取最新一条；增量压缩把旧摘要作为上下文传入 | **已修** |
| I3 | 切点可能把 tool result 与其 tool call 拆开，导致模型看到孤立工具输出 | `findCutPoint` **绝不切在 tool result**；无法安全切分时放弃本轮压缩 | **已修** |
| I4 | 摘要失败会让整轮对话失败 | 失败仅 `logCompactionFailure`，本轮按原样发送，且**不写入**压缩条目 | **已修** |
| I5 | 无窗口/阈值概念，配置无从表达 | `Settings` 增 `CompactionEnabled/ReserveTokens/KeepRecentTokens/ContextWindow/ModelOverrides`；静态窗口表 + provider/model 后缀匹配 + 保守回退 32k | **已修** |
| I6 | 用户看不到上下文占用，也无手动压缩入口 | `GetContextStats` / `CompactSession` 绑定 + composer 用量指示与「压缩上下文」按钮 | **已修** |
| I7 | 多次压缩丢失文件上下文 | 累计文件追踪：合并旧/新摘要的 `<read-files>`/`<modified-files>` | **已修** |

**实机端到端验证（2026-11-11，真实网关模型作摘要器）**：
配置 `compactionContextWindow=600` / `reserve=200` / `keep=100` 把阈值压到很小，
连发 5 批「记住编号清单」的长消息后**自动触发**（DB 中 `compaction` 条目 `tokens_before=509`，
阈值 = 600 − reserve；reserve 经 `clampInt` 钳制后为 150，故阈值 450）。验证结论：

1. **摘要质量**：结构化模板完整落地（`## Goal` / `## Constraints & Preferences` / `## Progress`
   / `### Done` / `### In Progress` / `### Blocked` / `## Key Decisions` / `## Next Steps` /
   `## Critical Context`），并把四批编号**逐条**保留在 Critical Context 里——这是压缩不丢关键信息的关键。
2. **压缩真的进了后续请求**：被摘要掉的第一批（alpha-001…）已不在 `first_kept_uid` 之后，
   问模型「复述第一批前 5 个」→ 正确答出 `alpha-001, beta-002, gamma-003, delta-004, epsilon-005`
   —— 证明摘要作为 system 消息**真的**替代了原始历史（而不是只在 UI 上显示）。
3. **持久化**：杀进程重启后 `contextView` 仍从 `compaction` 条目恢复，问「复述第二批前 5 个」
   → 正确答出 `aa-101, bb-102, cc-103, dd-104, ee-105`；composer 用量条显示「已压缩」与「压缩上下文」按钮。
4. **本地历史未被删除**：消息列表仍完整显示全部 14 条原始消息（压缩只改「发给模型的上下文」），
   与 P0-1 的 append-only 原则一致。

**过程中发现的一个配置语义要点（非缺陷，但值得记录）**：`reserve` 有**双重钳制**——
`clampInt(reserve, 1024, window/2, default)` 先把它抬到至少 1024，随后 `reserve >= window`
时又改为 `window/4`。在 `window=600` 这种极小测试窗口下，我设的 `reserve=200` 最终生效为 **150**
（阈值 450），而不是我以为的 200（阈值 400）——这解释了首轮为何「看着超了却没压缩」。
真实窗口（≥32k）下该钳制不会触发，属测试配置触发的边界，非产品缺陷。

### P5 · 事件语义补齐（ROADMAP 阶段 P0-3，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| J1 | 只有 `chat:done`，前端无法区分「单轮结束」与「不会再有自动工作」（重试/溢出恢复/压缩重试仍可继续） | 新增 `agent:settled{aborted}`，在 `streamChat` 的 defer 里统一发出，保证任何退出路径恰好一次；`runStarted` 守卫让**预检失败**（无 API Key）不发 settled | **已修** |
| J2 | 工具执行对前端是黑盒（只有一行 `toolActivity`），无法显示进度与耗时 | `tool:start`（工具 + 参数摘要 + 序号）、`tool:update`（bash 实时输出增量，200ms 节流）、`tool:end`（`durationMS`/`isError`/`rejected`/`bytes`） | **已修** |
| J3 | 工具被拒绝或报错时没有结束信号，UI 会一直停在「执行中」 | `runToolLoopObserved` 保证每个调用**恰好**一次 start + 一次 end，覆盖拒绝与错误路径（`end.rejected` 区分「用户拒绝」与「工具错误」） | **已修** |
| J4 | 压缩过程无进度反馈（P0-2 遗留） | `compaction:start`/`compaction:end`（成功带 token 前后对比，失败带 error） | **已修** |
| J5 | 事件负载字段名是前端契约，但无回归保护 | `TestEventPayloadJSONShape` 断言 6 个负载的 JSON 字段名 | **已修** |

### P6 · 工具并行与每文件串行（ROADMAP 阶段 P1-1，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| K1 | 同一轮的多个 `tool_call` 串行执行，多文件任务被无谓拉长 | `executeToolBatch` 并行执行（上限 8 并发），结果按**调用顺序**回填 | **已修** |
| K2 | 并行后两个写工具会「各读原文 → 各自计算 → 后写覆盖前写」（lost update） | `withFileMutationQueue`：写类工具的**整个 read-modify-write 窗口**按文件串行 | **已修** |
| K3 | 队列键不使用 realpath → 符号链接别名各自成队，串行化失效 | `canonicalQueueKey`：realpath 优先；新文件用父目录 realpath；Windows 统一小写 | **已修** |
| K4 | 用户确认期间若持有文件锁，会阻塞同轮其它工具 60s | 确认**在队列之外**（`execWrite`/`execEdit`/`write_file` 均先 confirm 再入队） | **已修** |
| K5 | 并行工具会同时弹出 N 个确认框，用户无法判断先后 | `ChatService.confirmMu` 串行化确认；`ctx` 取消时不排队直接拒绝 | **已修** |
| K6 | 队列条目可能无限增长 / panic 后永久死锁 | 引用计数归零即删除；`defer` 释放信号量，`TestQueueReleasedOnPanic` 覆盖 | **已修** |

### P7 · 工具改动 Diff 视图（ROADMAP 阶段 P1-4，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| L1 | `write`/`edit` 只返回一行 `Successfully wrote to ...`，**改动完全不可评审** | `computeDiff` 生成行级 diff（红/绿 + 行号 + 统计），经 `tool:diff` 事件送到前端 | **已修** |
| L2 | 大文件做逐行 LCS 会 O(n²) 卡死 | 先裁公共前缀/后缀，再对中间段做 LCS；`>200KB` 或中间段超限退化为「仅统计」 | **已修** |
| L3 | 二进制文件产生乱码 diff | 含 NUL 字节判为二进制，不发 hunks | **已修** |
| L4 | 仅换行风格差异会把整文件标成改动 | `computeDiff` 内部归一 CRLF 后比较 | **已修** |
| L5 | diff 只存在于内存，重启即丢，无法事后评审 | schema v7 增 `diffs_json`；`AppendMessageWithDiffs`/`AppendMessageFull` 持久化；导出导入保真 | **已修** |
| L6 | diff 若混进模型上下文会白白消耗 token | diff 只走 UI 事件与消息展示，**不进入 `reqMessage`** | **已修** |

**实机端到端验证（2026-11-10，补做——此前只有单测、没有真实 UI 截图）**：
绑定工作区到临时目录（含 `notes.md`）→ 信任目录提示 → 让模型用 `edit` 工具改某一行 →
两次「仅本次」审批后，消息下方出现「本次改动 1 个文件」卡片；展开后
`@@ -6,4 +6,4 @@` 定位行 + 行号 + 红行 `− 费用估算` / 绿行 `+ 费用估算（P0-5）` 全部正确渲染
（截图 `.verify_diff_2.png` 折叠态 / **`.verify_diff_3.png` 展开后的红绿行**）。
**重启应用后卡片仍在**（消息从 `diffs_json` 回读），数据库侧确认：
`diffs_json` 长度 577、解析出 `change=modify +1/-1 hunks=1`，行序列 ctx/ctx/ctx/del/add 与编辑一致。
间接验证了 L5（持久化）与 L1（可评审）在实机上的闭环。
顺带一提：模型还主动解释了工具输出首行 `-1: # 项目说明` 的差异来自文件本来的 BOM，
说明 diff 把 BOM 差异如实呈现而非静默吞掉——这是正确行为（diff 不掩盖）。

### P8 · 文件快照与 /undo /redo（ROADMAP 阶段 P2-2，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| M1 | 文件改动完全不可回滚（只有对话级 Trim/Edit），改坏了只能靠用户自己的 git | 写改工具在 mutation queue 临界区内记录**前像**；`undoTo` 还原文件 + 追加 `context_edit` 省略消息 | **已修** |
| M2 | 「回滚到哪个边界」缺少依据 | 快照按 **turn（assistant 序号）** 标注；只还原「被丢弃的 assistant 轮次」归因到的路径（对齐 OpenCode） | **已修** |
| M3 | 同路径多次改动，还原到哪一版？ | 每个路径取该 turn 的**最早**前像（`INSERT OR IGNORE`）；跨 turn 取最早者 | **已修** |
| M4 | 回滚可能写到工作区外（DB 被篡改/工作区变更） | 快照记录 `root`，还原前用 `pathWithin` 复验；`restoreFile` 拒绝相对路径 | **已修** |
| M5 | 回滚后无法恢复（用户后悔） | `redos` 表记录「回滚前的文件内容 + 被省略消息」；`redoLastUndo` 还原并**复活消息**（append-only 的 omit→replace） | **已修** |
| M8 | **undo→redo→再 undo 时文件不再还原**（2026-11-11 实机发现）：`undoTo` 消费快照行，redo 不重建 → 第二次 undo 只回消息、文件停在改动后状态，undo/redo 不是可重复的逆操作对 | `redoLastUndo` 在恢复文件前先记「redo 前像」（= undo 后状态），恢复后**重建快照行**（turn = 复活 assistant 轮次序号，口径与 chat.go 一致）；`TestUndoRedoUndoCycle` 钉住 ①undo→②redo→③再 undo→④再 redo 全环 | **已修** |
| M6 | 生成中回滚会与工具写入竞争 | `ChatService.UndoTo`/`RedoLastUndo` 用 `streaming` 拒绝 | **已修** |
| M7 | 大文件/依赖目录快照撑爆数据库 | `>2 MiB` 跳过；`node_modules`/`.git`/`dist` 等目录忽略 | **已修** |

**实机端到端验证（2026-11-11，P2-2 + P5-3 联动闭环）**：
模型用 `edit` 把 `notes.md` 的 `8080` 改成 `9090` → 撤销栈时间线显示「快照#1 turn 0 · 1 个文件 · 74 B · 回滚到此点」
→ 点回滚 → 原生 confirm 列出「移除 1 条消息（1 个助手轮次）/ 还原 notes.md / shell 副作用不撤销」→ 确定
→ **文件回到 8080**（截图 `.verify_undo_1.png` 时间线 + 确认框）。
`/redo` → **文件回到 9090**，消息复活。
M8 修复后重验：undo→redo→**再 undo → 文件再次回到 8080**（修复前停留 9090），
再 redo → 9090，时间线在 redo 后显示**重建的快照节点**（截图 `.verify_undo_3.png`）而非空栈。
顺带修复一个 UX 不一致：4 个模态里只有 ConfirmDialog 支持 Esc 关闭，
新增 `useEscapeClose` hook 统一时间线/worktree/备份三个模态（实测点遮罩在焦点丢失时易失效）。

### P9 · 并行多会话（ROADMAP 阶段 P4，2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| N1 | 服务级单例 `streaming atomic.Bool` → **一次只能一轮**，会话 A 生成时会话 B 无法发送 | `RunRegistry`：每会话一个 run 句柄，不同会话可并发 | **已修** |
| N2 | `runCancel` 单槽 → 停止只能取消「当前那一个」，并行后无法精确取消 | `ChatService.StopChat(sessionID)`；空 sessionID 表示全局停止 | **已修** |
| N3 | 并发无上限，用户可开 20 个 agent 打爆 API 配额/文件句柄 | 并发上限 3；超限**排队**（阻塞而非报错），且**排队期可被取消**（不会卡住停止按钮） | **已修** |
| N4 | 同一会话若并发两次，两条流会交叉写入同一份历史 | `Begin` 对同会话立即返回明确错误（不排队）；拿到槽位后二次检查防竞争 | **已修** |
| N5 | `runWG` 单组 → 退出时只能等一个 | `Wait(timeout)` 等全部；`shutdown` 先 `CancelAll` 再等 5s | **已修** |
| N6 | 前端共享 `accRef` → 会话 A 的增量会写进正在显示的 B | `chatDelta` 增 `sessionID`；前端改为**每会话缓冲** `streamsRef: Map<sid, {text,reason,diffs,committed}>`；切会话时恢复自己的缓冲 | **已修** |
| N7 | `streaming` 单一布尔 → 后台会话生成的回复会被插进当前显示的历史 | 改为 `runningSessions` 集合派生当前会话的 `streaming`；`commitStream`/`finalizeStream` 按 sessionID 取缓冲，只有当前可见会话才并入 `messages` | **已修** |
| N8 | 用户不知道哪些会话在后台跑 | 侧栏「运行中」徽标 + `ActiveRuns()` 绑定 | **已修** |
| N9 | **后端与前端缓冲都已按会话隔离，但 UI 守卫仍按「当前会话是否在流式」拦截切换/新建** → 验收①「A 运行中可在 B 发起生成」在 UI 层根本做不到 | `newChat` 去掉 `if (streaming) return`；`selectSession` 由 `if (streaming \|\| id === currentID) return` 改为 `if (id === currentID) return`；`deleteSession` 由 `if (streaming) return` 改为 `if (id === currentID && streaming) return` | **已修** |
| N10 | 同类的最后一处遗漏：`compaction:start`/`compaction:end` 处理器**没按会话过滤**——后台会话压缩会抢占状态栏，且 `end` 无条件 `setToolActivity(null)` 会清掉当前会话正在显示的工具状态 | 两个处理器加 `if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return`，与 `offToolStart`/`offToolEnd`/`offToolDiff`/`offChatUsage` 四个既有处理器完全同一写法 | **已修** |

**N9 的实机验证（2026-11-11，真实网关）**：修复前，当前会话流式时点击另一会话**完全无响应**（主区不变，
_streaming 结束后同一点击才生效_）；修复后：

| 时刻 | 会话 4c3e25 | 会话 aaaaaa |
|---|---|---|
| 12:43:37 | 发出「查询优化器」长文请求 | — |
| 12:43:42 | **流式生成中** | 发出「正则化」长文请求（**A 运行中在 B 发起**） |
| 12:44:33 | 流式生成中 | 完成，4862 字完整文章 |
| 12:44:53 | 完成，8248 字完整文章 | — |

两个会话的生成窗口**完全重叠**且都正常完成——验收条件①闭环。同时验证：流式中切换会话后
后台会话的回复仍被 `finalizeStream` 正确落盘（切走再切回能看到完整内容），且流式中可正常新建会话。

**根因说明**：`streaming` 是 `runningSet.has(currentID)`（**按会话**派生），但三处守卫把它当成
「全局是否在流式」使用。由于 `openSession` 早就会恢复目标会话自己的 `streamsRef` 缓冲，
`commitStream`/`finalizeStream` 也只对可见会话写 React 状态——**基础设施完全是按会话安全的**，
这三处守卫是唯一且纯粹的堵点。

**N10 的验证**：改动是两行、与既有四个处理器（`offToolStart`/`offToolEnd`/`offToolDiff`/
`offChatUsage`）**逐字同一写法**，`tsc`/`vite build`/`go build` 全绿；实机确认压缩链路未被
破坏（新构建下 `compaction` 条目照常产生，`tokens_before=462` > 阈值 450，摘要结构完整，
composer 的「压缩上下文」按钮正常出现）。状态栏「压缩上下文中…」是**瞬态**（毫秒级），
未能在轮询中稳定抓到，故 N10 的验证层级如实标注为「构建通过 + 与既有已验证处理器同构 +
后端链路实机未回归」，而非「瞬态 UI 文案实机抓到」。

### P10 · P1 遗留项与 P5 可见缺口（2026-11-09 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| O1 | Windows-only 产品却只有 `bash`（走 `cmd /c`），无法表达 PowerShell 的对象管道/PSRemoting | 新增 `powershell` 工具（优先 `pwsh`，回退 `powershell`）；与 bash 共用 `execShellCommon`（整树终止/超时/输出上限/增量输出） | **已修** |
| O2 | 工具输出上限硬编码 16000 字节 / 2000 行，小窗口浪费、大窗口不够用 | `tooloutput.go` 进程级可配置上限（默认 2000 行 / 51200 字节，对齐 Pi `tool_output`），设置保存即生效 | **已修** |
| O3 | 只有深色主题（README 长期标注未做） | `[data-theme="light"]` 覆盖全套 CSS 令牌；`Settings.Theme`（dark/light/system）+ `matchMedia` 实时跟随系统 | **已修** |
| O4 | `load()` 在配置文件缺失时**提前 return**，导致新加的默认值（主题/上限）对全新安装不生效 | 默认值前移到「读文件之前」，并立即 `SetToolOutputLimits` | **已修**（由 `TestThemeDefaultSystem` 抓到） |

### P11 · 权限与项目化（ROADMAP 阶段 P3，2026-11-10 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| P1 | 「每次弹 confirm」高摩擦，无法表达「允许 git status、拒绝 git push」 | `PermissionSet` 有序规则表：最后一条匹配生效、无匹配默认 ask（规则文件缺失时**行为零变化**）；绑定 `Get/SetPermissionRules` + 设置页「权限」标签（增删/排序） | **已修** |
| P2 | 复合命令 `git status && rm -rf /` 整条匹配会漏掉子命令 | `scanShellCommand` 顶层拆分（引号感知）逐条求值；动态求值/未闭合引号 **fail closed** | **已修** |
| P3 | 确认框只有两态，无法「记住决定」 | 三态协议（`chan bool`→`chan string`）：once / always / reject；`always` 持久化为 allow 规则 | **已修** |
| P4 | 「总是允许」可能覆盖用户显式写下的 deny | `AddAllow` 做**语义 deny 检查**（用 Evaluate 同一套匹配，含反向模式匹配），而非字符串相等 | **已修**（`TestPermAddAllowNeverOverridesDeny` 抓到首版按字符串比较的缺陷） |
| P5 | 打开目录即成工具根，无信任环节 | `trustStore`（trust.json 按规范化目录持久化）+ 绑定目录未决策时的信任提示条 | **已修** |
| P6 | 模型不了解项目约定；提示只能靠硬编码 | `collectAgentsFiles`（最近优先）+ `agentsGuidance` 注入带来源的 system 指引 | **已修** |
| P7 | 无可复用命令 | Prompt 模板（项目覆盖全局）+ Pi 语法展开 + 设置页外的前端接线 | **已修** |

### P12 · 每请求 Token 计量（ROADMAP 阶段 P0-4，2026-11-10 新增）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| Q1 | 无每请求 usage：只有 DSH 外部 7 天聚合，单次成本不可见 | 请求带 `stream_options.include_usage`；`parseSSEFrame` 提取最后一帧的 usage（含 cached/reasoning 明细）；发 `chat:usage` 事件 | **已修** |
| Q2 | usage 不持久化 → 重启即丢，无法事后核对 | schema v9 增 `usage_json`；`AppendMessageWithUsage`/`AppendMessageFull`；导出/导入保真 | **已修** |
| Q3 | usage 若混入模型上下文会浪费 token | 与 diff 同策略：只走 UI 事件与消息展示，不进 `reqMessage` | **已修** |
| Q4 | 多轮工具循环时 usage 取哪一次 | 每轮请求各自发事件；消息落盘取**最后一轮**（总消耗的合理近似——工具轮次的前像 token 已含在最后一轮 prompt 里） | **已修** |

### P13 · 跨改动缺陷审计（2026-11-10）

连续多轮追加后做的一次静态审计，发现并修复 3 个**真实缺陷**（非新功能）：

| # | 问题 | 根因 | 修复 | 状态 |
|---|---|---|---|---|
| R1 | **P0-4 usage UI 运行时崩溃**：Composer 读 `lastUsage.usage.promptTokens`，但缓冲里存的是内层 `usageInfo`（没有 `.usage` 字段）→ `undefined` / 抛错 | 前端把 `chat:usage` 负载 `ChatUsageEvent{sessionID, usage}` 的**内层** `usage` 用 `as ChatUsageEventModel` 强转成外层类型；`as` 骗过 tsc，运行时类型自相矛盾 | `StreamBuf.usage` / `lastUsage` / `UIMessage.usage` / Composer props 统一为 `usageInfo`，Composer 直接读 `lastUsage.promptTokens`；`as any` 集中在绑定边界 | **已修** |
| R2 | **P0-4 usage 持久化竞态**：`chat:usage` 事件异步派发，而 `finalizeStream` 在 `await StreamChat` 返回后立即读取并清空 `buf.usage`；事件晚到则 usage 丢失 | 把「异步 UI 通知」当作「落盘数据源」 | 后端 `ChatService` 增 per-session 同步缓存（`recordUsage`/`GetLastUsage`/`clearLastUsage`），`streamOnce` 每轮同步记录；前端 `finalizeStream` 以同步绑定为准，事件仅作即时 UI 更新 | **已修** |
| R3 | **P3-1 兼容包装二次弹框**：`requestToolConfirm` 把 `"always"` 判为未批准后再弹一次确认框 | `return ctx(...) == "once" \|\| requestToolConfirmOnce(...)` 的短路逻辑错误，旧的 `requestToolConfirmOnce` 是三态改造时残留的重复实现 | 简化为 `choice := ctx(...); return choice == "once" \|\| choice == "always"`，删除死代码 `requestToolConfirmOnce` | **已修** |

**审计结论**：`as` 强转 + 异步事件当数据源是两类反复出现的缺陷模式；本次已在 P0-4 全链路消除。

### P14 · 实机端到端对话验证（2026-11-10）

在 §5 的 GUI 基础上，利用**实机已连接的 DSH 网关**（`http://127.0.0.1:8326/v1`，
`~/.dsh/openai-gateway/api-key` 有效，333 个模型）做了真实模型对话，补齐单测覆盖不到的链路。

| 层 | 证据 |
|---|---|
| 网关 | `GET /v1/models` 带 key → 200（131928 B，334 个 id，如 `miaoshou/LongCat-2.5`） |
| 真实对话 | UIA `ValuePattern` 写入 composer + `Invoke(发送消息)` → 模型返回「收到」；会话标题自动命名为 `ok`；截图 `.verify_e2e_1.png` |
| 消息落盘 | DB 查得 5 条消息（2 user `ok` + assistant + user「只回复两个字：收到」+ assistant「收到」） |
| **usage 链路** | assistant 消息 `usage_json={"promptTokens":0,"completionTokens":0,"totalTokens":0}` —— 证明 P0-4「事件 → 同步缓存 `GetLastUsage` → `AppendMessageFull` → `usage_json`」整条链路在真实运行时走通（正是 P13 竞态修复覆盖的路径） |
| UI 脚注 | 消息脚注 `0 in · 0 out` 真实渲染（P13 的 `usageInfo` 类型修复生效，否则此处会崩） |

**发现的真实问题与修复（R4）**：网关 `miaoshou/LongCat-2.5` 返回的是**全零占位 usage 帧**
（`prompt_tokens:0, completion_tokens:0, total_tokens:0`），`deepseek-account/deepseek-flash` 则完全不返回 usage 帧。
显示「0 in · 0 out」会误导用户以为计量坏了。

| # | 修复 | 落点 |
|---|---|---|
| R4-a | 全零 usage 不落库、不进历史 | `App.tsx` `finalizeStream` 在 `AppendMessageFull` 前过滤 |
| R4-b | 全零 usage 不显示消息脚注；顺便修正 `MessageList.tsx` 第 123 行缩进错乱 | `MessageList.tsx` |
| R4-c | 全零 usage 不显示 composer `↑in ↓out` | `Composer.tsx` |
| R4-d | 会话累计聚合跳过全零行（避免「N 条带计量消息但 total=0」） | `sessionstore.go` `GetSessionUsageSummary` + `isZeroUsage` |
| 测试 | `TestIsZeroUsage`、`TestSessionUsageSummarySkipsZero` | `usage_test.go` |

**观察项（非缺陷）**：启动日志有 `model must use provider/model format`（400，来自**网关**校验）——
用裸模型名请求网关会 400，但 UI 模型面板用的是 `provider/model` id（截图 `miaoshou LongCat-2.5`），
主对话路径正常。不改动。

**手段限制**：第二次重启的窗口 UIA 辅助树未就绪（`rect=Empty`），因此「全零过滤后的 UI」未做二次截图复验；
该修复是纯过滤逻辑，由 `tsc --noEmit` + 2 个新增单测覆盖，且第一次 e2e 已证明完整链路工作。

### P15 · 工具确认三态模态 + 工具调用模型验证（2026-11-10）

**问题**：P3-1 有三态确认协议，但旧实现了 `window.confirm`（两态）：

```js
const approved = window.confirm(lines.join('\n'))   // 只有两态：确定=once / 取消=reject
let choice = approved ? 'once' : 'reject'          // "always" 不可达
```

**影响**：三态协议的 `always`（写入 Allow 规则、记忆授权）不可达且 `window.confirm` **阻塞 UI 线程**
冻结流式输出与工具进度。

**修复**：
1. 新增 `ConfirmDialog.tsx`：三态按钮（仅本次 / 总是允许 / 拒绝）+ 键盘快捷键（Enter=仅本次、Esc=拒绝）
2. 规则预览：从 `toolConfirmRequest` 的 `action`/`resource` 算出规则文字（`<action> / <resource>`）─ 告诉用户「总是允许」将写入什么
3. Tool:confirm 请求先入 FIFO 队列，逐个弹出（同一轮并行工具一次弹一个，不 N 个同时冻住浏览器）
4. 回填：`RespondToolConfirmChoice(id, choice)`，错误时全局 Error 提示

**实机验证：三态模态已完整走通（2026-11-10 补齐）**：

此前多轮记录「`miaoshou/LongCat-2.5` 不返回 `tool_calls`，故三态模态未实机触发」。
本轮在 DSH 网关（355 个模型）上实测筛选出**确实返回 `tool_calls` 的模型**：
`aggregate/deepseek-v4-pro`、`aggregate/glm-5`、`aggregate/glm-5-3`、`aggregate/kimi-k2-6`、
`aggregate/doubao-seed-code`、`aggregate/hy3-x`、`aggregate/deepseek-v4-flash`
（同批 `gpt-5-3-codex` 因账号权限 400、`intern-s1` 因上游 401 不可用）。

用 `aggregate/deepseek-v4-pro` 跑通**完整链路**（截图 `.verify_toolconfirm.png` / `.verify_toolexec.png`）：

| 步骤 | 结果 |
|---|---|
| 模型发起 `bash` 调用 | 运行中弹出「模型请求调用工具」模态：`bash` + **高风险**徽标 + 参数 `git` + 规则预览 `shell / git` + 三按钮（拒绝 Esc / 总是允许 / 仅本次 Enter） |
| 选**拒绝** | 工具未执行；`permissions.json` **未生成**（无 allow 规则写入）✅；模型收到拒绝结果并给出替代方案，会话正常继续（非报错） |
| 选**仅本次** | 命令真实执行并回填 stdout（`git` 无子命令 → usage + 退出码 1）；`permissions.json` **仍未生成** ✅（once 不持久化）；模型正确解读输出 |

| 步骤 | 结果 |
|---|---|
| 选**总是允许** | `permissions.json` 真实出现 `{"action":"shell","resource":"git status","effect":"allow"}`（截图 `.verify_toolalways.png`） |
| 复合命令 `pwd && ls -la && git status` | 逐子命令写入 3 条规则；`git status` 重复授权时**幂等不重复** ✅ |
| 复合命令只授权部分子命令 | **仍弹框**——即使 `git status` 已 allow，`pwd`/`ls -la` 未授权则整条仍需确认（正确的失败方向） |

这几次断言正是三态语义的核心：**reject 不写规则、once 不写规则、只有 always 写规则**，
且 allow 规则按**子命令粒度**生效、复合命令要求「全部子命令已授权」才免弹框。
白盒侧由 `confirm_test.go` 4 例覆盖，其中：
- `TestConfirmAlwaysRuleWritten` 断言 allow 后 `confirmFuncCtx` 返回 true；
- `TestConfirmAllowShortCircuitsWithoutUI` 把 **ask→false / allow→true** 做成对照——测试环境无 Wails UI，
  `requestToolConfirmCtx` 恒走「无 UI → reject」，因此 **true 只可能来自 allow 短路**，
  这正是「总是允许后不再打扰用户」的可证明形式；
- `TestConfirmCompoundCommandNeedsAllSubcommandsAllowed` 钉住复合命令的全子命令授权语义。

**顺带发现并修复的真实缺陷（BOM）**：手写/记事本保存的 `config.json` 若带 UTF-8 BOM，
`json.Unmarshal` 会失败，而旧代码用 `_ =` 吞掉错误 → **用户配置被静默忽略、界面回落到默认值**，
且没有任何提示（本轮实机就踩到了：改了模型却仍显示默认模型）。
已修复为统一 `stripUTF8BOM()`（config.json / permissions.json / 更新清单），
并把解析失败通过 `SettingsService.SettingsLoadError()` 暴露到前端错误条。
回归用例：`settings_bom_test.go`（3 个）。

### P22 · 绑定面审计：死方法与重复别名（2026-11-10）

**方法**：脚本从 `frontend/bindings/deepseek-desktop/*.js` 抽出全部 `export function`，
再在 `frontend/src/**/*.{ts,tsx}` 中按 `\bName\s*\(` 反查调用。这样得到的是
**「Wails 真的绑定了什么」 vs 「前端真的调了什么」**，而不是凭印象判断。

**审计结果**：97 个绑定方法中 **83 个被前端调用、13 个没有**，另有 4 个经本次清理移除。

**清理的三类（均已删除或降为内部）**：

| 类型 | 方法 | 为什么是冗余 |
|---|---|---|
| 同功能的 ctx 版本又被包装了一遍 | `CheckUpdate(ctx)` / `DownloadUpdate(ctx)` / `ApplyUpdate()` / `SaveUpdateSettings(st)` / `UpdateSettingsState()` | 这 5 个是**带 ctx / 不带 ctx 的同功能两份**，作者额外写了 `CheckForUpdate` 等无 ctx 包装给前端，于是 Wails 把**两者都绑了**。JS 侧因此有两个签名相同、行为相同的入口。已将 5 个 ctx 版**降为未导出**（`checkUpdate` 等），绑定面只留包装版 |
| 旧语义兼容壳 | `RespondToolConfirm(id, approved bool)` | P3-1 三态改造后的遗留 bool 壳，前端早已改用 `RespondToolConfirmChoice`，且**零测试覆盖**。连同内部 `respondToolConfirm`/`boolToChoice` 一并删除 |
| 内部实现细节被误导出 | `BackupDatabase(destPath)` | 它是 `CreateBackup` 的内部实现（`VACUUM INTO`），用户可见入口是 `CreateBackup`/`DeleteBackup`/`ListBackups`。导出只会让 API 面与语义重复，已降为 `backupDatabase` |

改动后：**104 → 97 个绑定方法**，`tsc` 仍 0 error，`go vet`/全部测试通过。

**删绑定后的实机回归**（2026-11-10，当前 97 方法构建）：
设置弹窗**七个标签页全部正常渲染**（通用 230 / 权限 63 / 插件 46 / MCP 47 / 数据 54 / 存储 71 / 更新 51 个可访问元素）；
新建会话→发送消息→模型正常回复（`Map 存储键值对…`），`usage_json` 正常落盘；
日志除既有的两条（`systray NIM_ADD` 环境限制、DSH 市场注册表文件缺失）外**无新增 ERR、无 panic**。
顺带确认了「不编造」在实机上也成立：本次用的 `aggregate/*` 规则单价为 0 →
`usage_json` 里**确实没有 `cost` 字段**、界面不显示金额（而不是显示 `$0`）。

**保留但明确记录为「前端不调用」的 13 个**（不是遗漏，逐类说明）：

- **`Hooks()` / `SetHookEnabled()`（P5-1）**：**HookRegistry 在生产路径上从未注册过任何 hook**
  （`Register`/`Unregister` 只被测试调用）。所以它是一处**扩展点**，而不是「用户可开关的功能」；
  这也意味着早期文档里「Hooks()/SetHookEnabled() 供设置页开关」的说法**不该做成 UI**——
  给一个恒为空的列表做开关就是假功能。此处以文档澄清替代实现。
- **`CreateSession` / `ListSessions` / `GetMessagesRaw` / `Close` / `AppendMessageWithUsage` /
  `AppendMessageWithDiffs` / `BatchAppendMessage`**：`SessionStore` 的完整 Go 侧 API，
  被测试大量使用（`Close` 150 处、`CreateSession` 57 处）。前端走的是
  `CreateSessionInWorkspace` 等更细的入口，但这些方法本身有效且被验证，保留。
- **`ActiveRuns()` / `MaxConcurrentRuns()`（P4）**：运行注册表的诊断读数，有测试覆盖。
- **`UndoStatus()`（P2-2）**：快照状态查询，有测试覆盖；时间线 UI 走的是 `UndoTimeline`。
- **`WorktreeForSession()`（P5-4）**：单一会话的 worktree 查询，本 UI 走 `ListWorktrees`。
  它是**唯一零引用**（连测试都没有）的保留项——单独留着是因为它是 P5-4 文档化的 API 之一、
  语义独立且无副作用，删掉只会换来文档改动而非收益；此处如实标注，避免下次又被当成「漏用」。

> 经验：**「Wails 绑定」等于「把方法变成对外 API」**，所以「导出」在这个项目里不是
> 内部可见性问题，而是**产品 API 面问题**。写包装器时尤其要留意——
> 给了新包装就应把被包装的那个降为未导出，否则绑定面会悄悄翻倍。

### P23 · 超大工具输出落盘（ROADMAP 阶段 P1-3 补遗，2026-11-11）

**问题**：`truncateOutput` 只保留头部，超限部分**直接丢弃**。长日志、大 JSON、测试报告这类
场景下，用户与模型都拿不到完整内容——而这类内容往往恰恰是用户最需要的（「刚才那 6 万行日志
里有没有 ERROR」）。原 ROADMAP 把这条记为「未做」，理由是「托管文件需要新的临时文件管理 +
UI 入口，价值低于成本」。

**重新评估**：随着会话变长、工具输出变多，**丢弃**的代价会持续上升；而实现成本其实很低
（一个目录 + 一次写文件 + 一行路径），且**不需要动前端**——路径写进工具结果文本，模型与
用户看到的信息完全一致。

**修复**：新增 `toolspill.go`：

| 项 | 内容 |
|---|---|
| 触发 | 输出超过 `truncateLimit()`（与 `truncateOutput` 共用同一口径，由 `tools.go` 抽出该 helper，避免两处切点不一致） |
| 落盘 | 完整内容写入 `<应用数据目录>/tool-output/<UTC 时间戳>-<4位hex>.txt`；文件名自带时间序，字典序 == 时间序 |
| 结果 | 头部 + `\n…[输出截断，完整内容已存至 <绝对路径>]`——模型可用 `read` 工具按需取用（对齐 Pi / Claude Code 的 spill 行为） |
| 不触发 | 未超限；超过 `spillMaxBytes`（4 MiB，落盘也失去可读性）；目录不可用或写盘失败（**退化为纯截断，工具本身不因附带功能失败**） |
| 规模控制 | 数量上限 100 + 总容量预算 64 MiB，超出按时间序从最旧的删；每次写入后顺手清理，`SettingsService.load()` 启动时再清一次 |
| 接入点 | `tools_exec.go` 的 shell/powershell 两条路径（含超时分支）+ `mcp.go` 的 MCP 工具结果 |

**为什么不做成结构化字段**：工具结果最终就是发给模型的一段文本，UI 展示的也是这段文本。
把路径写在文本里，模型与用户看到的信息一致，且不需要动消息 schema 与前端渲染。

**实机验证（2026-11-11，真实网关）**：让模型执行 `1..60000`（约 350 KB，远超 170 KB 上限）：

1. 落盘文件 `tool-output/2026-11-11T05-27-18.969Z-4758.txt` 生成，**408,894 字节 / 60,000 行**，
   尾部确认为 `59996…60000`——完整内容一字不少。
2. 模型的自述直接印证了 spill 链路生效：
   > 「命令已执行。输出被截断，但完整内容已保存。**让我读取保存文件的最后几行来确认。**」
   随后它用 `read` 工具读落盘文件并正确答出最后 5 行 `59996…60000`。
3. 截断点与落盘触发点一致（同一 `truncateLimit()`），没有出现「切了但没存」或「存了但没切」。

**测试**：`toolspill_test.go` 7 例——未超限不落盘、超限落盘且内容与原文逐字节一致、
超大输出只截断、数量淘汰保留最新一批、非 `.txt` 不被误删、目录不可用时安全退化、
上限调小后同一输出触发落盘。

### P24 · 前端测试框架 + 性能/内存画像（2026-11-11）

**问题一：前端零测试。** 417 个 Go 测试覆盖了后端全部逻辑，但前端只有 `tsc --noEmit`
做静态检查——**运行时行为零验证**。而前端恰恰有容易错、又难靠肉眼回归的部分：
金额格式化契约（「0 不能显示成免费」）、上下文用量量级切换、模态 Esc 语义、
虚拟滚动的窗口边界。

**修复**：引入 `vitest + jsdom + @testing-library/react`（`pnpm test`），并**把虚拟滚动的
窗口计算抽成纯函数** `virtualWindow.ts`——它此前混在 hook 里（要测就得造 jsdom +
ResizeObserver + rAF），抽出来后 9 个边界用例就是普通断言。

| 测试文件 | 覆盖 |
|---|---|
| `cost.test.ts`（10） | 金额格式化契约：0/负数/null/缺币种一律不显示；未知币种带代码前缀；量级切换与 Go 侧 `FormatCost` 口径一致 |
| `utils.test.ts`（7） | `fmtCtx` 的 K/M 量级切换边界；`genId` 唯一性（1000 次不重复） |
| `useEscapeClose.test.tsx`（5） | 绑定 window、非 Esc 不触发、`preventDefault` + `stopPropagation`、卸载解绑、`onClose` 变化时重绑定 |
| `virtualWindow.test.ts`（9） | 全量不裁剪、上下缓冲、`offsetTop + 可见高 + offsetBottom == 总高`（spacer 不重叠不留缝）、默认高度回退、负 scrollTop 不越界、极端小视口不颠倒 |

**过程中修正的自身问题**：`currencySymbol` 的类型签名是 `string`，但实现用 `|| ''` 兜底、
调用方也可能传空——**类型与运行时行为不一致**。已把签名放宽为 `string | null | undefined`，
并加测试固定这个契约（原先写的 `@ts-expect-error` 因签名本就是 `string` 而变成「未使用」，
反而是靠 tsc 抓出来的）。

**问题二：没有性能/内存画像。** 加 `bench_test.go`（10 条热路径）+ `PERFORMANCE.md`，
结论（详见该文档）：

- **纯计算类零分配、亚微秒**（token 估算、切点、权限 glob、定价匹配）——不是瓶颈。
- **`activeBranch` 占 71% 分配量**（数千条消息的最坏会话 1.44 MB/次），但典型会话
  （< 500 条）< 360 KB/次，**可忽略**；三个优化方向按风险排序记录在案，**本次未实施**。
- **运行时**：冷启动 RSS 43 MB；打开 3000 条会话峰值 76 MB、稳定 54 MB——
  **虚拟滚动生效**（UIA 只数到 33 个可见元素，DOM 不随消息数膨胀）。
- **DB ≈ 508 B/条**（10 万条约 50 MB），已有 Vacuum 兜底。
- **benchmark 自身的一个教训**：`BenchmarkActiveBranchTraversal` 最初用 5000 条 + 默认
  benchtime，导致 benchmark 自身产生数 GB 分配压力并触发过一次 OOM——**测不准的 benchmark
  比没有更糟**，现固定为 2000 条 + `-benchtime=200x`。

**结论**：**没有发现需要立即优化的性能缺陷**；前端从「零运行时验证」变成 31 例契约测试。

### P25 · 偶发测试失败排查（2026-11-11，**未定位，如实记录**）

**现象**：P1-3 落盘改动接入后，一次 `go test ./... -count=1` 返回 FAIL（耗时 82.967s，
明显高于常规 44–53s），但**当时未开 `-v`，没抓到失败用例名**。此后：

| 排查手段 | 次数 | 结果 |
|---|---|---|
| 常规 `go test . -count=1 -v` 连跑 | 12 | 全绿 |
| `GOMAXPROCS=1` 调度压力连跑 | 6 | 全绿 |
| 后台 `-v` 连跑（`go test . -count=1 -v`） | **40** | **全绿** |
| P6 分支接入后带名捕获循环（`.flakehunt2.ps1`） | **25** | **全绿** |
| 分支用例定向 `-count=10` + 全量 `-count=3` | 10 / 3 | 全绿 |
| **合计** | **86** | **0 复现**（含此前的 8 次，共 89 次连跑 1 次失败） |

> **2026-11-11 16:20 又复现一次**：P6 分支接入后的计数跑（`go test ./... -count=1 -v`）
> 报 `FAIL=1`，但**仍未捕获到用例名**（下一行命令重跑即通过）。此后 25 次带名循环、
> 10 次分支定向、3 次全量**全部通过**。换言之：失败率约 1/90，且**抓取失败名的
> 尝试本身成了新的偶发源**——因为 `Select-String` 只在 `$LASTEXITCODE != 0` 时打印，
> 而那次刚好没打出来。

**静态扫描**（所有 `time.Sleep`/`time.After`/`NewTimer`、60s 确认计时器、git 超时）：
找到若干时序敏感用例（`run_registry_test.go` 的 sleep/超时、`events_test.go` 的异步分发等待、
`pi_test.go` 的 100–150ms 等待、worktree 的 git 调用），但**没有哪一个能解释 +30s 的耗时**。

**结论**：**未能定位**。可以确定的只有三点：
1. 不是稳定可复现的失败（66 次连跑 / 1 次失败 ≈ 1.5%）；
2. 失败时未捕获用例名与堆栈，因此无法归因；
3. 时间点与本机大量 node 进程（harness 自身）负载吻合。

**下一步的正确做法**（如果还要追）：把 `go test -v` 放进 CI 或长循环，**在失败瞬间抓到用例名与
堆栈**；或者给时序敏感用例加 `-race` + `-count=N` 定向复跑。**在拿到用例名之前，
任何「修了」都是猜测**——因此本轮不做任何改动。

**覆盖率（`pnpm test:coverage`，v8）**：

| 文件 | Stmts | Branch | Funcs | Lines |
|---|---|---|---|---|
| `cost.ts` | 100% | 100% | 100% | 100% |
| `utils.ts` | 100% | 100% | 100% | 100% |
| `virtualWindow.ts` | 100% | 100% | 100% | 100% |
| **全仓** | **0.97%** | 74.69% | 47.5% | 0.97% |

**如实说明**：抽出来做纯函数的三块逻辑是 **100% 覆盖**；但组件层（`App.tsx` / `MessageList` /
`Composer` 等）**仍是 0%**。全仓 0.97% 这个数字本身不说明质量——它只说明
「测试框架刚建立、优先覆盖了最容易错且最容易测的纯逻辑」。**组件层测试是下一步**，
不该被这个数字误导成「已经测好了」。

### P21 · 费用估算与本地定价表（2026-11-10，P0-4 补遗）

**问题**：P0-4 只交付了 token **计量**，用户看得到 `1663 in · 69 out` 却不知道**这次花多少钱**。
OpenCode 只在模型对象上有 `cost` 字段、无 UI 展示；Pi 同样没有 UI 级计价——
`OPENCODE_COMPARISON.md` 自己也把「每请求 usage/费用显示」列为「成本可见是本地客户端的基本责任」。

**为什么不硬编码一张价格表**：模型价格随时变，内置表必然过期，而过期的价格比没有价格更有害
（用户会拿它做预算决策）。因此设计成**本地文件 `pricing.json`**（首次运行写出示例表并带 `note` 标注
「示例价，请按官网校准」），用户可自由增删改，`ReloadPricing()` 或重启生效。

**实现**（`pricing.go`，约 330 行）：

1. **规则匹配三档**：精确 ID → 前缀通配 `deepseek-*`（**最长前缀优先**）→ 兜底 `*`。
   最长前缀优先是硬要求：同时存在 `deepseek-*` 与 `deepseek-reasoner-*` 时，
   更具体的那条必须胜出，否则价格会被更宽的规则**静默覆盖**。
2. **金额口径**：`未命中输入/1e6×输入价 + 命中输入/1e6×缓存价 + 输出/1e6×输出价`；
   缓存价未配置时**按全价计**（保守，可能高估而不低估）。
3. **"不编造"三原则**（与 P5-5 自动更新同一条原则）：
   - 匹配不到规则 → 返回 `ok=false`，UI **不显示金额**（不是显示 `0`；`0` 会被读成免费）；
   - 单价为 0 的占位规则 → 同样视为未配置；
   - 全零占位 usage → 不产生金额。
4. **脏数据防御**：`cachedTokens > promptTokens` 时钳到 `promptTokens`，避免算出**负金额**。
5. **会话累计不混币种**：以第一条带价格条目的币种为准，不同币种跳过不累加，
   并单独给出 `pricedMessages`（有多少条真的计了价），避免「总数里到底含了哪些」说不清。

**接入点**：`streamOnce` 是唯一同时知道「本次请求用的哪个 model」与「本轮 usage」的位置，
在 `recordUsage`/`emitUsage` **之前**调用 `annotateUsageCost(model, lastUsage)`，
保证同步缓存、事件、落盘三处取值一致。`usage_json` 增加 `cost`/`currency`（`omitempty`：
无价格时不写字段，UI 自然不显示）。会话汇总 `SessionUsageSummary` 增加
`cost`/`currency`/`pricedMessages`。

**前端**：新增 `cost.ts`（`fmtCost`，量级切换与 Go 侧 `FormatCost` 同规则，避免两套口径）；
消息脚注追加 `≈$0.000969`，composer `Σ` 后追加金额；两者 `title` 都写明
「按本地 pricing.json 单价线性折算，非 provider 账单」。

**设置页入口（补遗）**：初版只暴露了 `PricingInfo()`/`ReloadPricing()` 两个绑定，
前端**没有任何地方调用**他们——既是死 API，也让「价格表要手改 JSON」这件事无从发现。
已在设置 → 通用追加「费用估算定价表」区块：显示**已生效规则数 / 主币种 / pricing.json 完整路径**，
并提供「重新加载」按钮（改完 JSON 无需重启）。
刻意**不做在线编辑表格**：规则可能几十条、字段含三种单价+币种+备注，做富表格编辑器的成本
远高于收益，而「告诉你文件在哪、现在生效几条、有没有加载失败」恰恰是手改 JSON 时最缺的信息。
特别地，**加载失败必须显式展示**（价格表损坏会静默退回示例表，不显示 `loadErr`
用户会以为「我改的价格没生效」却无从排查）。

实机验证该区块（截图 `.verify_pricing.png`）：初始 3 条/USD → 改写为 1 条 CNY 后点「重新加载」
→ 立即变为 **1 条 / CNY**；再写入损坏 JSON 后重载 → 区块显示
`⚠ pricing.json 解析失败（已用默认示例表）: invalid character 'b' ...` 并回落 3 条示例规则。
两个方向（成功生效 / 失败可见）都验证了。

**验证**（`pricing_test.go` 14 例）：匹配优先级、未知模型不返回金额、零单价不返回金额、
全零 usage 不返回金额、精确算术、缓存价回退、脏数据钳制、坏规则清洗、空表报错、
**BOM 容错**、损坏降级并留原因、`FormatCost` 六档、无价格时 `usage_json` 不含 `cost` 字段、
会话汇总混币种不累加。

**实机验证**：`aggregate/*` 填 `inputPerMTok=0.5 / outputPerMTok=2.0` 后，
一次 1663 in / 69 out 的请求落盘 `"cost":0.0009695,"currency":"USD"`，
与手算 `1663×0.5/1e6 + 69×2.0/1e6 = 0.0009695` **完全一致**；
界面显示 `1663 in · 69 out ≈$0.000969` 与 `Σ $0.000969`（截图 `.verify_cost.png`）。

> 过程中踩到一个构建坑，值得记：只跑 `go build` 而**没先跑 `vite build`**，
> 会把**旧的 dist** 嵌进 exe，表现为「后端已写入 cost，界面就是不显示」。
> 排查时先看 `usage_json` 有没有 `cost` 字段即可区分是后端还是前端问题。

### P16 · 内部钩子体系（ROADMAP 阶段 P5-1，2026-11-10）

**问题**：Pi 把会话生命周期拆成 `session_start`/`turn_end`/`tool_call`/`tool_result`/`compaction`/`prompt`
六类事件；本项目此前没有任何横切点，`runToolLoopObserved` 直接执行工具、`compactContext` 直接把
摘要落库、`buildConversation` 直接组装消息。后续要加的 MCP（P5-2）、撤销栈可视化（P5-3）等
扩展没有干净的接入位。

**影响**：所有横切能力（拦截、改写、审计）只能改主流程源码，风险高且难单测。

**修复**：新增 `hooks.go`：
1. `HookRegistry`（`sync.RWMutex` + `map[HookName][]Hook`）：同一 name 可注册多个 handler，
   按注册顺序执行
2. 语义对齐 Σinter 右偏覆盖：
   - **首个 `Block=true` 即停**（后续 handler 不再执行）
   - **最后一个非空 `Rewrite` 覆盖**（后注册者优先）
   - **handler 报错降级不阻断**：错误收集进 `[]error` 并记录日志，主流程继续（与压缩降级策略一致）
3. `Hook.Handler` 带 `json:"-"`：函数不可序列化，**不暴露给前端**；`Hooks()` /
   `SetHookEnabled()` 走 Wails 绑定，作为**扩展点的查询/开关接口**
   （**注 2026-11-10 澄清**：生产路径从未注册任何 hook，故这两个绑定当前恒为空/无操作；
   详见 §P22 —— 因此**没有**、也不应为此做设置页开关 UI）
4. `Hook.Disabled bool`（而非 `Enabled`）：零值即启用，`{Name, Handler}` 字面量天然启用；
   字段用 `Disabled` 是因为 Go 零值语义下 `Enabled bool` 默认 false 会让新钩子静默失效
5. `applyPromptHooks` 返回**新切片**，绝不修改入参底层数组——避免污染共享的 `contextSource`

**接线**：
- `chat.go` `runToolLoopObserved`：`tool_call`（Block → `blocked[id]`；Rewrite JSON → 替换 `tc.Arguments`，
  发生在 `assistantToolCallMsg` 之前）；`tool_result`（改写返回给模型的文本）
- `chat.go` `streamChat`：`session_start`（`runStarted` 后）、`turn_end`（溢出重试块后、`loopErr` 处理前）
- `chat.go` `buildConversation`：`prompt`（准入前改写，经 `applyPromptHooks`）
- `chat.go` `ChatService`：`hooks *HookRegistry` 字段 + `Hooks()` / `SetHookEnabled()` /
  `dispatchHook()`（聚合错误并记录日志）/ `hookDispatcher()`（nil 安全）
- `compaction.go` `compactContext`：摘要前改写 `CompactionPrompt`、成功后改写 `CompactionSummary`

**验证**：`hooks_test.go` 20 例覆盖注册表语义（Block 停后续、Rewrite 后者覆盖、错误不阻断、
启用/禁用、注销、排序、并发）、`applyPromptHooks` 不修改入参、工具循环的 block/改写/结果改写、
无钩子时行为不变、以及 compaction 两个改写点。

### P17 · MCP local stdio 子集（ROADMAP 阶段 P5-2，2026-11-10）

**问题**：Pi/OpenCode 都支持 MCP（Model Context Protocol），本项目此前只能走 Pi CLI 间接可用。
没有声明式服务器配置、没有工具发现，模型无法调用外部能力。

**影响**：生态面缺失，且 `ToolDefinition()` 只能列内置工具。

**修复**：新增 `mcp.go`，实现 MCP **local stdio 子集**（仅 `initialize` / `tools/list` /
`tools/call`，协议版本 `2024-11-05`）：
1. `MCPRegistry`（`sync.RWMutex`）：声明式 `[]MCPServerConfig`，JSON 比较判定 dirty，
   按服务器启动 stdio 进程、`initialize` 握手、拉取 `tools/list`
2. 工具以 `<server>_<tool>` 限定名暴露，`MCPRegistry.Resolve` 解析回 (server, tool)；
   重名/冲突在 `sanitizeMCPServers` 阶段被规范化（空名、空命令、含空白名被丢弃，重名后者覆盖）
3. `MCPRegistry.Sync` 幂等：配置未变则复用已启动进程；被移除的服务器优雅 shutdown
   （`killProcessTree`，Windows 进程组）
4. `MCPToolSource` 进程级单例（镜像 `SetToolOutputLimits` 模式）：`execMCP` 用它回投调用，
   `truncateOutput` 统一截断（对齐 P1-3 输出上限）
5. 调用失败区分两类：JSON-RPC `isError` 作为**内容**返回（不当作传输错误），
   进程启动失败/超时/上下文取消才是真正的 `error`
6. `MCPToolInfo` 扁平工具信息（Wails 绑定），`MCPServers()` / `MCPTools()` / `ReloadMCP()`
   供设置页 MCP tab 使用
7. `version.go` `appVersion = "0.1.0"` 作为 `initialize` 的 `clientInfo.version`

**接线**：
- `tools.go` `executeToolCtx`：`GetMCPSource()` 命中即走 `execMCP`（在内置工具分支**之前**），
  未知工具名自然 fallthrough 到内置工具
- `chat.go` `StreamChatScoped`：`UseTools` 时 `tools = ToolDefinition()` 后
  `append(tools, c.mcp.ToolDefinitions(runCtx)...)`，MCP 工具进入模型可见列表
- `chat.go` `ChatService`：`mcp *MCPRegistry` 字段 + 启动时后台 Sync + `shutdown` 释放
- `chat.go` `syncMCPAsync` / `ReloadMCP`：设置保存后异步重连（`main.go` 用 `SettingsService.OnSave`
  接线），MCP tab 编辑后即时生效，无需重启窗口
- `settings.go`：`Settings.MCPServers` 字段，`load()` / `SaveSettings` 均经 `sanitizeMCPServers`
- `permissions.go`：`ActionMCP = "mcp"`，资源为限定名，走 P3 权限门禁（`ConfirmFunc`）
- `frontend/src/components/settings/MCPTab.tsx`：设置页新增 MCP 标签页（服务器增删改 +
  已同步工具列表）；`PermissionsTab` 的 ACTIONS 增加 `mcp`

**验证**：`mcp_test.go` 19 例（18 通过 + 1 helper 进程入口跳过），其中 `TestFakeMCPServerHelper`
用环境变量 `FAKE_MCP_HELPER=1` 重执行测试二进制起真实 stdio 假服务器，覆盖：握手 + 工具发现、
disabled 跳过、配置变更触发重连、`echo` 正常调用、`isError` 不当作传输错误、未知工具/服务器、
上下文取消、超时、启动失败、shutdown 幂等、扁平工具列表、确认框拒绝、经 `executeToolCtx`
端到端执行、未知工具 fallthrough、权限动作/资源规范化、`sanitizeMCPServers`、设置保存规范化。

**UI 验证**：设置页 MCP tab（`MCPTab.tsx`）复用已实机验证过的设置弹窗 + Wails 绑定模式
（同 `PermissionsTab`，见 §5 `.verify_permissions.png`），无新的交互路径。本轮复测时应用在
WebView2 控制器创建阶段返回 `800700aa (The requested resource is in use)`——环境级 WebView2
单例锁（前次实例未完全释放），**非代码缺陷**；Go 侧工具发现/调用已由 `mcp_test.go` 的真实
stdio 子进程覆盖。

**端到端实机验证（2026-11-11，真实第三方 server，补齐上表「UI 验证」缺的实机环节）**：
上一个验证周期只有测试二进制自扮的假 server；本轮写了一个**独立的 Node.js MCP server**
（`initialize` / `tools/list` / `tools/call`，工具 `upper(message)` 与 `now()`，62 行），
以 `node mcp-server.js` 为 Command 配进 `config.json`（`mcpServers`），全链路实测：

1. **发现**：设置 → MCP 显示服务器 `live`（node 命令）与已同步工具 `live_upper` / `live_now`
   —— 应用真实拉起子进程、完成握手、拉到 `tools/list`（截图 `.verify_mcp_1.png`）。
2. **门禁**：模型调用 `live_upper` → 审批框显示 `action=mcp / 资源=live_upper`，
   规则预览 `mcp / live_upper`（截图 `.verify_mcp_2.png`）；「仅本次」→ 模型拿到
   `MCP WORKS` 并回复「结果是：MCP WORKS」（截图 `.verify_mcp_3.png`）。
3. **总是允许**：第二次调用选「总是允许」→ `permissions.json` 写入
   `{"action":"mcp","resource":"live_upper","effect":"allow"}`；
   第三次同工具调用**不再弹窗**（allow 短路，回复 `NO PROMPT EXPECTED`）。
   ——这一场景此前在 shell 工具上无法实测（模型不会原样重复命令），MCP 工具上补齐了。
4. **重启恢复**：杀进程重启 → MCP tab 工具列表自动重新同步；
   再调用 `live_upper` → 持久化 allow 规则继续短路、模型回复 `AFTER RESTART`
   （截图 `.verify_mcp_4.png`）。

即 P5-2 的五个环节（声明式配置 → 子进程握手 → 工具发现 → 权限门禁 → 重启重连）
全部在真实第三方 server 上闭环。

### P18 · 撤销栈可视化（ROADMAP 阶段 P5-3，2026-11-10）

**问题**：P2-2 的 `/undo` / `/redo` 只有「单步回退」，用户看不到改动历史，也不知道
「回滚到这里」会丢哪些文件。Pi 的 `context_edit` 只操作消息层，OpenCode 的 `/undo` 也是
单步——两者都没有时间线视角。

**影响**：长会话里文件被多轮工具改动后，无法直观判断某次改动来自哪一轮。

**修复**：`snapshots.go` 新增 `undoTimeline`，把 P2-2 已经持久化的三张表
（`snapshots` / `snapshot_files` / `redos`）合并成一条**时间线**：
1. `UndoTimelineNode` 字段：`kind`（snapshot/redo）、`seq`、`turn`、`keep`、
   `createdAtMs`、`files[]`、`fileCount`、`totalBytes`、`messageSnippet`、`title`、
   `rollbackable`、`reviveMessages`
2. snapshot 节点：`keep` 直接等于该 assistant 轮次在 `visibleMessages` 中的下标，
   即**可直接喂给 `planUndo`**——这是时间线与既有回滚语义的一致性锚点
3. redo 节点：来自 `redos` 表，附「复活消息数」；它是撤销栈上的可重做点，
   **只读不可回滚**（redo 记录本身不能作为回滚目标）
4. 排序：`created_at` 升序，同刻 snapshot 在前（snapshot 比 redo 更「早」于一次回滚）；
   节点上限 500、单节点文件上限 64、摘要按 **rune** 截断 240（中文不产生半个字）
5. `rollbackable` 的判据：`keep >= 0 && 文件数 > 0`；被消费掉的快照 `keep = -1`
6. 空会话 / 无改动 → 返回空切片（不是错误），前端显示空态

**接线**：
- `ChatService.UndoTimeline(sessionID)`（Wails 绑定，唯一公开入口）
- `frontend/src/components/TimelineModal.tsx`：顶栏 `⟳` 入口打开模态；垂直时间线，
  左轨节点（快照=实心圆 + accent、重做=虚线圆）、右体（kind 徽章 / #序号 / turn /
  时间 / 用户提问 / 回复摘要 / 文件芯片（还原=绿、删除=红）/ 文件数+字节 / 回滚按钮）
- `frontend/src/components/Topbar.tsx`：新增 `onOpenTimeline` 入口；`style.css` 追加
  时间线样式
- 回滚动作**完全复用**既有 `handleUndo`（`UndoPreview` → `window.confirm` → `UndoTo`），
  不新增第二条回滚路径，避免出现两套语义

**验证**：`timeline_test.go` 9 例：空会话、snapshot 节点字段与排序、**逐节点回滚不变量**
（节点 `Keep` → `planUndo` 的最早 turn 恰等于节点 `Turn`）、redo 节点只读 + 复活消息数、
部分回滚后快照仍可回滚、snapshot/redo 按时间合并、长摘要 rune 截断（含 UTF-8 校验）、
节点上限、Wails 绑定入口。

**边界**：时间线是**只读视图 + 回滚入口**，不是备份/事务；`undoTimeline` 不写任何表。
shell 副作用仍不可逆（与 P2-2 一致）。

**实机验证**（2026-11-10，本轮 WebView2 阻塞已解除，见 §P19「WebView2 阻塞的根因与修复」）：
应用真实启动（窗口 `DeepSeek Desktop` 1100×720），顶栏 `⟳` 按钮可点，模态渲染
「撤销栈 / 0 个节点 · 0 个文件 · 0 B / 该会话暂无文件改动记录。」空态
（截屏 `.verify_timeline.png`），UIA 可枚举模态内全部元素。

### P19 · Git worktree 隔离（ROADMAP 阶段 P5-4，2026-11-10）

**问题**：P4 之后不同会话可以**并行生成**，但它们共享同一个工作区目录——两个 agent
同时改同一批文件会互相覆盖（工具的 read-modify-write 窗口虽然按文件串行，但语义上
仍然 last-writer-wins，agent A 会看到 agent B 的半成品）。OpenCode 的答案是 worktree：
每个 agent 占一个 Git worktree。

**影响**：支柱④「可并行」只做到了**消息层**并行，**文件系统层**仍共享——这是 coding
场景下最容易出事的地方。

**修复**：新增 `worktree.go`，把 Σiso 隔离层的维度从「上下文」延伸到**文件系统**：

1. **`WorktreeRegistry`**：会话 → worktree 的映射，并发安全（`sync.Mutex`）；
   映射经 `app_config` 持久化，跨重启恢复（目录已消失的映射自动丢弃）。
2. **独占分支**：每个会话分配 `dsd/<sessionID>` 分支。原因是 Git 的硬性约束——
   同一分支不能被两个 worktree 同时检出（实测 `fatal: '<branch>' is already checked out at ...`）。
   独占分支同时避免**触碰用户正在使用的分支**。
3. **worktree 目录放在应用数据目录**（`%AppData%/deepseek-desktop/worktrees/<sessionID>`），
   不在用户仓库里：用户的 `git status` 不会因此变脏，`.gitignore` 也不会误伤。
4. **`resolveWorkRoot`** 是语义落点：工具的工作根从「工作区路径」切换为「worktree 路径」。
   同一处切换覆盖了全部五个使用点——`runToolLoopObserved` 的 workDir、
   `prependToolGuidance` 的工作区提示、`agentsGuidance` 的 AGENTS.md 查找、
   Pi 子进程的 cwd、以及 **P2-2 快照的 containment 根**（回滚只允许触碰 worktree 内路径）。
5. **降级原则**：无 git / 非仓库 / 空仓库 → 返回 `Created=false` + 原因，**不报错**。
   调用方据此保持工作区原路径，行为与 P5-4 之前**完全一致**。
6. **出口（用户审阅 → 提交 → 合并）**：`WorktreeChanges`（porcelain 改动清单）、
   `CommitWorktree`（提交到独占分支，空提交被拒绝）、`MergeWorktree`（合并回基线分支，
   **冲突不自动解决**，把决定权交还用户）。
7. **安全默认**：`RemoveWorktree` 在 worktree 有未提交/未跟踪改动时**拒绝**（不 `--force`），
   避免误删 agent 的产出；目录被手工删除时走 `git worktree prune` 清理元数据。

**Windows 实测结论**（2026-11-10，git 2.31.1.windows.1，均由 `worktree_test.go` 真实子进程覆盖）：
- 空仓库（`git init` 后无 commit）执行 `git worktree add` **失败**：
  `fatal: Not a valid object name: 'HEAD'.` → 必须先有至少一个 commit，故实现里先探测 `gitHasCommits`。
- 同一分支不能被两个 worktree 检出 → 独占分支是**必需**而非可选。
- worktree 有未提交/未跟踪改动时 `git worktree remove` **拒绝**（exit 128）：
  `contains modified or untracked files, use --force`。
- `git worktree remove --force` 成功；**分支保留**（Git 不自动删分支）。
- 手工删除 worktree 目录后 `git worktree prune` 可清理 Git 侧元数据。

**验证**：`worktree_test.go` 15 例（真实 git 子进程）：非 Git 目录降级、空仓库降级、
创建（分支前缀/路径 containment/文件存在/`worktree list` 两个）、幂等复用、
**两会话文件改动互不影响**（隔离核心断言）、脏 worktree 移除被拒 + 干净后可移除、
手工删目录后幂等移除 + prune、`sanitizeSessionID` 路径逃逸防线、`resolveWorkRoot` 切换与降级、
提交 + 合并回基线 + 空提交被拒、`app_config` 持久化与恢复（目录消失则丢弃）、
绑定状态探测、注册表并发安全、`List` 排序、git 调用不经 shell。

**边界（诚实声明）**：worktree 隔离的是**未提交的改动**（工作区文件独立），但
**分支是共享资源**——本实现用独占分支规避了检出冲突，仍要求用户自行决定何时合并。
合并冲突**不自动解决**。

**实机验证**（2026-11-10，完整链路走通）：
1. **降级路径**：非 Git 工作区 → 面板显示「当前环境不支持 worktree 隔离 / 当前工作区不是
   Git 仓库 / 此时工具仍直接作用于工作区目录，行为与启用隔离前一致。」
2. **启用**：指向 Git 仓库的工作区 → 点「启用隔离」→ 面板显示
   `隔离分支 dsd/1794295902225303700-a108d9547e933dbfb2d19b39` /
   `基线分支 master` / `worktree 目录 <应用数据目录>\worktrees\<session>`
   （截屏 `.verify_worktree.png`）。
3. **磁盘层隔离验证**：向 worktree 写入 `agent_output.txt` → `git status --porcelain`
   在 worktree 内显示 `?? agent_output.txt`，**主仓库 `git status` 为空**、
   主仓库目录里没有该文件；`git worktree list` 显示两条 worktree 记录。
4. **改动清单**：面板「改动文件（1）」列出 `??agent_output.txt`（porcelain 状态码）。
5. **提交**：点「提交到隔离分支」→ 隔离分支产生 `b801bcd agent: worktree 改动`。
6. **合并**：点「合并回基线」→ 提示「已合并回基线分支」，`master` 上出现该提交，
   主仓库目录出现 `agent_output.txt`。
7. **跨重启持久化**：退出应用重启后，`app_config.worktree_registry` 里仍保留
   session→worktree 映射，面板直接显示已启用的隔离状态。

**过程中发现并修复的真实缺陷**：合并按钮原本以「工作区有未提交改动」为启用条件，
但**提交之后**工作区已干净、隔离分支却仍领先基线——按钮被错误禁用，导致「提交完就
合不回去」。修复：新增 `WorktreeChanges.commitsAhead`（`git rev-list --count base..head`）
作为合并的真正判据，面板改用 `commitsAhead > 0` 启用「合并回基线」，
并显示「领先基线 N 个提交」。Go 回归测试断言了 `commitsAhead` 在提交后为 1、
二次提交后为 2、合并后基线领先数为 0。

**双会话并行隔离实机验证（2026-11-11，单会话验证之上的进阶场景）**：
真实 Git 仓库作工作区（`master` 有 init 提交），会话 A 启用隔离后让模型改 `notes.md`：
**主仓库文件保持 8080 不变，worktree 内变成 9001（A修改）**——agent 改动物理落在隔离区。
Git 侧确认：`git worktree list` 两条记录、`dsd/<sessionA>` 独占分支存在。
此前验证只覆盖「单会话写 agent_output.txt」；这次是**模型真实调用工具改既有文件**，
更接近实际使用。

**同时暴露一个语义要点（非缺陷，但值得显式记录）**：隔离是**按会话选择性加入**的
（面板逐会话开关），新会话 B 未启用隔离时，它的工具改动**直接落在工作区**——
这正是 B 把 `notes.md` 改成 9002 的原因。也就是说 P5-4 防的是「都启用隔离的会话之间
互相踩踏」，不是「启用者 vs 未启用者」的混合场景；后者里未启用者的写入与 P5-4 之前
行为一致（本来就是直接写工作区）。UI 文案「与其它并行会话互不覆盖」容易被读成前者，
已在下文 UI 提示中补充说明边界。

**合并安全与冲突如实呈现（实测）**：
- A 提交（`36266ec`）后点「合并回基线」→ **被拒绝**：主仓库有未提交改动（B 的 9002），
  git 报 "Your local changes would be overwritten by merge" —— 合并**不覆盖用户工作区**，
  正确的安全行为（错误信息完整透传到 UI）。
- 用户提交 B 的改动后再合并 → git 冲突（HEAD 9002 vs dsd 9001 改同一行）→
  **冲突标记如实写进文件，不自动解决**（设计如此，与 §3.1「不可逆效应显式标注」一致）；
  用户手动解决后 `git log --graph` 显示正确的合并拓扑（`c572a3d` merge commit）。
- 全程面板状态准确：提交前「改动文件（1）M notes.md」，提交后「领先基线 1 个提交」，
  合并后「改动文件（0）/ 隔离区暂无改动」（截图 `.verify_wt_1.png`）。

**WebView2 阻塞的根因与修复**（本轮附带解决，影响 P5-2/P5-3 的实机验证）：
此前多轮实机启动都失败于 `800700aa (The requested resource is in use)` /
`8000ffff (Catastrophic failure)`，当时判定为「环境级 WebView2 单例锁」。
**本轮查明真因**：Wails v3 的 WebView2 用户数据目录默认是 `%AppData%\<exeName>`
（`edge/chromium.go:249`），而该目录下的 `EBWebView\Default\LOCK` 是**残留锁文件**；
换 exe 名会指向新 profile，但旧 profile 的锁与系统级 WebView2 进程状态仍会互相干扰。
**修复**：`main.go` 显式设置 `application.WindowsOptions.WebviewUserDataPath`，
指向**应用数据目录下的固定子目录**（`home.go` `webviewUserDataPath()`），
与其它应用完全隔离，且不再随 exe 名漂移。修复后应用稳定启动、窗口正常渲染。
（该修复同时消除了「换目录/重装后起不来」的隐患，属**根因修复**而非绕过。）

### P20 · 自动更新 + 签名（ROADMAP 阶段 P5-5，2026-11-10）

**问题**：应用没有更新通道——用户拿到新版本只能手动下载替换。
OpenCode 有 `update: notify/auto` + electron-updater 全渠道；Pi 没有内置更新。

**边界（必须先说清楚）**：本阶段标题里写的「+ 签名」包含两件性质不同的事：
- **清单签名**（本项目自己定义、自己实现）：**完全可实现，已完成**。
- **代码签名证书**（Authenticode 的 OV/EV 证书）：**真外部依赖**——需向 CA 购买，
  有效期一年、绑定主体身份、无法在仓库里凭空生成。
- **发布渠道**（CDN / 对象存储 / Release 页面）：**真外部依赖**——需要域名与运维。

因此本实现**不内置任何真实 URL、不假装有证书**：`releasePublicKeys` 与
`releaseManifestURL` **默认留空**，未配置时自动更新整体关闭
（`Available=false` + 明确原因），行为与 P5-5 引入前完全一致。

**修复（机制部分）**：

1. **更新清单格式**（`internal/update/manifest.go`）：
   `Payload`（version / releasedAtMs / notes / exeUrl / exeSha256 / exeSize /
   algorithm / keyId）+ `Signature`。**签名覆盖的是 Payload 的规范 JSON 字节**
   （结构体字段按声明序序列化，无 map 排序问题 → 签名方可复现）。
2. **Ed25519 签名与验签**：`Sign`/`Verify`。**私钥永不进应用二进制**——
   发布方用 `cmd/updater-sign` 离线持有，应用只内置**公钥**。
3. **多密钥轮换**：`PublicKeySet`（`keyId=hex` 表）。按 `keyId` 精确挑选；
   `keyId` 为空且只有一把公钥时选中它；多把公钥且未指定 → **明确报错**（不瞎猜）。
4. **版本比较**（semver 子集）：`v` 前缀可省略；**预发布版低于同号正式版**；
   `IsNewer` 保证**不降级**（当前版本更高时不提示更新）。
5. **两道校验，顺序固定**：
   - ① 清单签名 → 保证「版本号 / 下载地址 / 哈希」没被篡改；
   - ② 产物 SHA-256 → 保证下载到的字节与清单一致。
   **下载地址本身写在被签名的清单里**，因此攻击者即使控制了 CDN，也**无法**投递
   被篡改的产物（改 URL 即改清单 → 验签必失败）。
   这消除了「先下载再校验」的 TOCTOU 窗口。
6. **下载实现**（`internal/update/updater.go`）：边写边算 SHA-256（不二次读盘）、
   写临时文件再 rename（不留半截文件）、体积上限 512 MiB、
   **哈希/体积不符即删除已下载文件**（不把可疑产物留在磁盘上）。
7. **Authenticode 校验**（`authenticode_windows.go`）：`WinVerifyTrustEx` +
   `UIChoice=WTD_UI_NONE`（**绝不弹窗**——后台校验弹窗会挂起等待用户）+
   `RevocationChecks=WTD_REVOKE_NONE`（离线环境不回查吊销）+
   校验后**必须** `WTD_STATEACTION_CLOSE` 释放 wintrust 内部资源。
   语义：**未签名不算「下载失败」**（清单签名 + 哈希已保证完整性），
   Authenticode 是**额外**一层（证明证书持有者身份）。
8. **原子替换**（`updater.go` `applyUpdate`，绑定入口 `ApplyDownloadedUpdate`）：Windows 不能覆盖正在运行的 exe，
   故 `旧 exe → 改名 .old` → `新产物复制到 .new` → `rename 覆盖`；
   任一步失败都**把旧 exe 改名还原**（**逆操作**，与 §3.1 同构）。
9. **下载 ≠ 安装**：下载后需用户确认才替换（`applyUpdate` 是独立一步，绑定入口 `ApplyDownloadedUpdate`），
   避免未经同意就换掉正在运行的程序。
10. **协议策略显式化**（`Policy`）：生产路径用零值 Policy → **只接受 https**；
    测试用 httptest 是明文 http，因此提供**显式开关** `AllowInsecureURL`，
    由调用方主动传入——而不是靠全局变量（避免测试意外放宽生产规则）。
11. **发布方工具**（`cmd/updater-sign`）：`-genkey` 生成密钥对、
    `-key/-keyid/-version/-url/-sha256/-size/-notes/-out` 签发清单。
    私钥文件容忍换行/空白（发布方手写场景）。
12. **前端**（`UpdateTab.tsx`）：设置 → 更新标签页；展示当前版本 / 更新源地址 /
    开关 / 检查按钮 / 新版本卡片（版本号 + 发布日期 + 更新说明 + 体积）/
    下载结果（SHA-256 + Authenticode 说明）/ 安装并重启按钮。

**验证**：
- `internal/update/manifest_test.go` 12 例：签名验签闭环、**篡改 6 个字段逐一验签失败**、
  换公钥失败、结构校验 8 种、公钥表解析与挑选（含「多公钥不瞎猜」）、版本比较 11 组、
  不降级、版本解析错误、体积解析。
- `internal/update/updater_test.go` 9 例：httptest 真实 HTTP 往返——取清单 → 下载 → 哈希一致；
  签名不合法 → 失败；哈希不符 → 报错**且文件被删除**；体积不符 → 同上；
  http 地址被拒；无公钥 → `ErrNoPublicKey`；Check 的版本判断（更新/不更新/不降级）；
  下载器落盘与哈希；`FileSHA256`。
- `updater_test.go` 9 例：未配置渠道 → 关闭且不报错；无公钥 → 关闭；
  设置持久化往返 + https 校验；不降级；替换前置校验；**改名备份↔还原是精确逆操作**；
  Authenticode 对未签名文件 / 不存在文件均不崩溃且给出说明；JSON 字段辅助。
- `updater_e2e_test.go` 2 例：清单文件完整往返（签 → 落盘 → 读回 → 验签），
  以及**篡改下载地址后验签必失败**（整个更新机制的安全支点，用固定种子保证确定性）。
- `cmd/updater-sign/main_test.go` 3 例：密钥生成与签验闭环、私钥文件异常、
  私钥文件容忍空白。

**实机验证**：`cmd/updater-sign` 真实跑通——生成密钥对 → 签发清单 → 落盘 JSON
（含 version / exeUrl / exeSha256 / exeSize / keyId / signature）→ 客户端公钥验签通过。
设置页「更新」标签页在真实窗口中渲染正确（截屏 `.verify_update.png`）：
当前版本 0.1.0 / 更新源输入框 / 两个开关 / 检查更新按钮，并**如实显示**
「未内置发布公钥，无法验证更新清单签名——自动更新保持关闭」与
「本构建未配置发布渠道……自动更新处于关闭状态」——**不伪造「已是最新」**。

**过程中发现并修复的两个真实缺陷**（都是实机截图暴露的）：
1. **设置页标签栏被压窄**：加第 7 个标签（更新）后，`.modal-tab` 被 flex 压到极窄，
   中文标签变成「一个字一行」竖排（通/用、权/限…）。修复：`.modal-tab`
   加 `flex-shrink: 0; white-space: nowrap`，`.modal-tabs` 加 `flex-wrap: wrap`。
2. **字段标签与输入框重叠**：`UpdateTab.tsx` 误写成 `className="field.section"`
   （点号而非空格），导致 `.field` 与 `.section` 两个类**都没生效**，
   `<span>` 标签与 `<input>` 落到同一行。修复：改为 `className="field section"`。
   ——这类错误 `tsc` 查不出来（纯 CSS 类名），只有实机截图能暴露。

**边界（诚实声明）**：本阶段交付的是**机制**，不是**一次真实发布**。
要真正启用自动更新，还需要：① 购买代码签名证书；② 部署发布渠道；
③ 用 `updater-sign` 签发清单；④ 把公钥填入 `version.go` 的 `releasePublicKeys`、
   清单地址填入 `releaseManifestURL` 并重新构建。这四步都依赖仓库外的资源。

### 明确不做（记录，避免范围蔓延）

> 以下为**当前仍不做**的项；已落地的项已从此表移出（P0-4 每请求 token 计量、P0-5 费用估算、
> P5-5 更新清单签名机制、P5-6 Light 主题均已完成，见 §2 对应小节）。

- 远程 MCP OAuth / HTTP 传输 / SSE：本地 stdio 子集之外，属后台服务范畴。
- **代码签名证书与发布渠道**：P5-5 已交付**清单签名机制**（Ed25519 + 产物 SHA-256 +
  Authenticode 校验），但 CA 证书需购买、发布渠道需域名与运维，属真外部依赖。
- Prompt 管理 / 云端同步 / 文件夹分组：README:26 明确暂不做。
- **在线定价表同步**：P0-5 已交付**本地可编辑**的价格表（`pricing.json`）与费用估算；
  但「从某个在线源自动拉取最新价格」需要维护并信任一个远端价格源，属外部依赖，未做。
- `AppContext` 架构级重构（让所有服务真正走 `Set`/`Resolve` 注入）：收益低、回归面大，仅记录偏差。

---

## 3. 验收矩阵（2026-11-10 实测）

| 层 | 命令 | 结果 |
|---|---|---|
| Go 单测 | `go test ./... -count=1` | ✅ `ok deepseek-desktop`（**410** 个测试：407 通过 + 3 跳过，2026-11-11） |
| 竞态检测 | `go test -race ./...` | ✅ `ok deepseek-desktop 55.977s`（2026-11-10 P5-5） |
| 绑定生成 | `wails3 generate bindings` | ✅ `5 Services, 97 Methods, 1 Enum, 62 Models, 13 Events`（新增 `UpdateService` + `SettingsLoadError`） |
| 前端类型 | `tsc --noEmit` | ✅ 0 error |
| 前端构建 | `vite build --mode production` | ✅ exit 0（620.00 kB JS + 1.06 kB CSS） |
| Go 编译 | `go build ./...` | ✅ exit 0 |
| 生产 exe | `go build -o deepseek-desktop.exe .` | ✅ 26,470,400 B，2026/11/11 07:35 |
| **实机 WebView2** | `go run .` + 窗口截屏 + UIA | ✅ WebView2 157.0.4341.42 环境创建、前端资源全服务、1100×720 窗口、首屏渲染、权限 tab 渲染（见 §5）；**P5-4 轮：worktree 隔离全链路走通**（启用→改文件→提交→合并，见 §P19） |
| **实机端到端对话** | 真实 DSH 网关 + UIA 发送 | ✅ 模型返回「收到」、消息落盘、`usage_json` 链路走通（见 §P14） |

**测试构成**：P0–P4/P15/P5-1 既有 332（330 通过 + 2 跳过）+ P5-2 `mcp_test.go` 19
（18 通过 + 1 helper 进程入口跳过）+ P5-3 `timeline_test.go` 9 + P5-4 `worktree_test.go` 15
+ P5-5 `internal/update` 21（9 manifest + 12 updater）+ 应用层 `updater_test.go` 9 +
`updater_e2e_test.go` 2 + `cmd/updater-sign` 3 + BOM 回归 `settings_bom_test.go` 3
= **410**（407 通过 + 3 跳过）。
> 门禁注记：`vite build` 会因宿主注入的 `/page/page_comm/inject.js` 警告打印 stderr，
> 但 **exit code 为 0**（已在本轮用 `$LASTEXITCODE` 单独验证）；此前某轮把
> `wails3 generate` 的退出码误读到 vite 头上，产物本身从未损坏。

> ⚠️ **过程事故记录（2026-11-09 17:2x）**：我用 PowerShell 的 `Get-Content`/`Set-Content`
> 批量替换中文文件时，`Get-Content` 按系统 ANSI(GBK) 解码了 UTF-8 内容，导致 `chat.go`
> 中文全部乱码、且部分换行被吞。GBK 反向还原后仍含非法 UTF-8（PUA 字符与 U+FFFD），
> 最终**以损坏文件为结构参照、完整重写 `chat.go`**，并用现有 233 个测试验证行为一致
> （含 `TestBuildReqMessagesMultimodal` 抓出的附件文本格式差异，已修正）。
> **教训**：批量改写含中文的源文件只能用 `write`/`edit` 工具（明确 UTF-8），
> 不要用 shell 的文本 cmdlet；此类操作没有版本控制兜底时风险极高。

**逐项验收对应**：
- SSE 多行/截断/错误 / 可取消确认 / Close 解锁 → `TestFixA*` 共 9 个测试 + 端到端 `httptest` SSE 服务
- 自动备份并发/非法配置 / DeleteBackup / 导出导入附件与工作区 / 恢复路径校验 / 原子写 → `TestFixB*` 共 7 个
- FTS/LIKE 转义 / 路径 containment / read off-by-one / scoped BaseURL → `TestFixC*` 共 5 个
- **P0-1 会话树 + context_edit** → `sessiontree_test.go` 12 个：
  `TestContextEditAppendOnly`（H2）、`TestDeleteMessageOmitsFromContext`（H3）、`TestLatestContextEditWins`、
  `TestDeleteThenEditIndexShift`（H4）、`TestExportImportPreservesTree`（H8）、
  `TestSchemaMigrationV4ToV5TreeBackfill`（H7）、`TestBackfillIdempotent`（H8）、
  `TestActiveBranchToleratesDanglingParent`、`TestProjectContextIgnoresNonMessageEntries`、
  `TestEditConflictWithOmit`、`TestImportOldFormatWithoutTreeFields`（H8）、
  `TestExportJSONShapeStable`、`TestTrimMessagesUsesProjection`（H6）、`TestTrimMessagesToZero`、
  `TestExportImportPreservesTree`
- **P0-2 上下文压缩** → `compaction_test.go` 19 个：`TestEstimateTokens`、`TestResolveContextWindow`（I5）、
  `TestCompactionLimitsClamp`、`TestNeedsCompaction`、`TestFindCutPointPrefersUserBoundary`、
  `TestFindCutPointNeverCutsToolResult`（I3）、`TestFindCutPointZeroBudget`、
  `TestSerializeConversation`、`TestFileListParseAndMerge`（I7）、`TestIsContextOverflow`、
  `TestCompactionEndToEnd`（I1）、`TestCompactionKeepsRecentVerbatim`、`TestCompactionBelowThresholdNoop`、
  `TestCompactionFailureDoesNotPersist`（I4）、`TestManualCompactionIdempotent`、
  `TestCompactionIncrementalUsesPreviousSummary`（I2）、`TestCompactionContextEditStillApplies`、
  `TestGetContextStats`（I6）、`TestSettingsCompactionDefaults`
- **P0-3 事件语义** → `events_test.go` 9 个：`TestToolLoopEmitsLifecycle`（J2，含 start/update/end 配对与 `durationMS>0`）、
  `TestToolLoopEmitsEndOnRejection`、`TestToolLoopEmitsEndOnError`（J3）、
  `TestAgentSettledNormalCompletion`（J1）、`TestAgentSettledOnAbort`（J1）、
  `TestAgentSettledNotEmittedBeforeRun`（J1 守卫）、`TestCompactionEventsEmitted`、
  `TestCompactionEndEventOnFailure`、`TestCompactionNoEventsOnNoop`（J4）、`TestEventPayloadJSONShape`（J5）
- **P1-1 工具并行 / 每文件串行** → `mutation_queue_test.go` 12 个：`TestSameFileSerialized`（K2，8 写者无丢更新）、
  `TestDifferentFilesParallel`（K1）、`TestSymlinkAliasSameQueue`、`TestNewFileQueueKeyUsesParentRealpath`（K3）、
  `TestQueueReleasedOnPanic`（K6）、`TestEmptyPathRunsInline`、`TestConcurrentEditsSameFileWin`、
  `TestConcurrentWriteFileCompatNoLostUpdate`（K2/K4）、`TestToolBatchParallel`（K1，3×1s 并行）、
  `TestToolBatchSingleCallInline`、`TestToolBatchRespectsContextCancel`、
  `TestCanonicalQueueKeyCaseInsensitiveOnWindows`（K3）
  > 注：两个符号链接用例在本机因 Windows 未开开发者模式而 `t.Skip`（环境限制，非代码缺陷）；
  > 关键路径已被 `canonicalQueueKey` 的直接断言覆盖。
- **P1-4 工具改动 Diff** → `diff_test.go` 17 个：`TestComputeDiffReplacement`（L1）、`TestComputeDiffInsertDelete`、
  `TestComputeDiffNewFile`、`TestComputeDiffDeleteFile`、`TestComputeDiffTooLarge`（L2）、
  `TestComputeDiffBinary`（L3）、`TestComputeDiffNoChange`、`TestComputeDiffCRLFNotAllChanged`（L4）、
  `TestComputeDiffMultiHunk`、`TestComputeDiffLongFileSmallEdit`（L2，3000 行 + 1 处改动 < 500ms）、
  `TestExecEditEmitsDiff`、`TestExecWriteEmitsDiffForNewFile`、`TestExecWriteNoDiffOnIdenticalContent`、
  `TestExecEditRejectedEmitsNoDiff`、`TestToolLoopEmitsDiffEvent`、`TestAppendMessageWithDiffsPersists`（L5）、
  `TestSchemaMigrationV6ToV7`（L5）
  > 实施中由测试抓到两个**真实缺陷**：LCS 返回的中间段相对下标未加 `prefix` 偏移（diff 文本错位到文件开头）、
  > tooLarge 分支的 `added/removed` 顺序写反（新建大文件显示 `+0`）。均已修复。
- **P2-2 快照 / undo / redo** → `snapshots_test.go` 13 个：`TestUndoRestoresBytes`（M1/M3，BOM+CRLF 逐字节）、
  `TestUndoRemovesCreated`、`TestUndoSkipsTooLarge`（M7）、`TestUndoOnlyBoundaryPaths`（M2）、
  `TestUndoTrimsMessages`、`TestRedoRestoresFilesAndMessages`（M5）、`TestRedoNoopWhenNothingToRedo`、
  `TestUndoSnapshotConsumedOnce`、`TestUndoRejectedWhileStreaming`（M6）、
  `TestSnapshotIgnoresVendorDirs`（M7）、`TestSnapshotOncePerTurn`（M3）、
  `TestRestoreFileRejectsRelativePath`（M4）、`TestUndoStatus`
- **P4 并行多会话** → `run_registry_test.go` 12 个：`TestRegistrySameSessionRejected`（N4）、
  `TestRegistryDifferentSessionsConcurrent`（N1）、`TestRegistryConcurrencyLimitQueues`（N3）、
  `TestRegistryQueuedBeginCancelable`（N3）、`TestRegistryCancelPrecise`（N2）、
  `TestRegistryCancelAll`（N5）、`TestRegistryEndIdempotent`、`TestRegistryWait`（N5）、
  `TestParallelSessionsEndToEnd`（N1，两会话耗时≈串行一半）、`TestParallelSessionsStopOne`（N2）、
  `TestSameSessionSecondRequestRejected`（N4）、`TestActiveRunsBinding`（N8）
- **P1-2 / P1-3 / P5-6** → `tools_output_test.go` 12 个：`TestPowerShellToolRegistered`、`TestPowerShellExecutes`、
  `TestPowerShellRejected`、`TestPowerShellTimeoutKillsTree`（O1）、`TestPowerShellDispatchedViaExecuteTool`、
  `TestToolOutputLimitsDefault`、`TestToolOutputLimitsClamp`、`TestTruncateOutputFollowsLimit`（O2）、
  `TestSettingsPersistToolOutputLimits`、`TestThemeDefaultSystem`（O4）、`TestThemePersistAndValidate`、
  `TestThemeCSSHasLightTokens`（O3，断言 light 覆盖了 :root 的全部非 radius 令牌）
- **P3 权限与项目化** → `permissions_test.go` 9 + `projecting_test.go` 10：
  `TestPermEvaluateOrder`（P1）、`TestPermEvaluateDefaultAsk`（P1）、`TestPermWildcardSemantics`（P1）、
  `TestPermActionNormalization`、`TestPermWindowsPathNormalization`、`TestPermAddAllowNeverOverridesDeny`（P4）、
  `TestPermAddAllowIdempotent`、`TestPermPersistRoundTrip`、`TestPermCorruptFileFallsBackToAsk`、
  `TestShellScanSplitsAndDetects`（P2）、`TestShellScanPowerShell`（P2）、`TestShellScanFailClosed`（P2）、
  `TestTrustDecisionPersisted`、`TestIsWorkspaceTrusted`（P5）、`TestAgentsCollectionNearestFirst`（P6）、
  `TestAgentsGuidanceContent`、`TestAgentsEmptyDirNoGuidance`、`TestAgentsOversizedSkipped`、
  `TestPromptTemplateDiscoveryAndOverride`、`TestPromptExpansion`、`TestSplitTemplateArgs`（P7，
  抓到 `$@`/`$ARGUMENTS` 未展开与词内撇号被吞两个真实缺陷）
- **P0-4 每请求 usage** → `usage_test.go` 7 个：`TestParseUsageFrame`（Q1）、
  `TestStreamRequestIncludesUsageOption`（Q1，请求体断言）、`TestUsageEventEmitted`（Q1）、
  `TestUsageAbsentNoEvent`、`TestUsagePersistsWithMessage`（Q2）、`TestUsageJSONShape`
- **P5-1 内部钩子 / P5-2 MCP local 子集** → `hooks_test.go` 20 + `mcp_test.go` 19
  （`TestFakeMCPServerHelper` 以子进程形式跑真实 stdio 假服务器；见 §2 P16/P17）
- 托盘与快捷键：编译期通过 `application.SystemTray.New()` / `GlobalShortcut.Register("Ctrl+Alt+D")` /
  `RegisterHook(events.Common.WindowClosing)` 的签名核对；5 个事件均 `RegisterEvent`，生成器产出
  `ToolConfirm` 常量与 `toolConfirmRequest` 类型化负载。

> 注（2026-11-10 修订）：此前多轮记录写「本环境无 WebView2」是**错误结论**，已通过实机验证推翻
> （见 §5）。托盘/快捷键仍为编译期签名核对（未做真实快捷键按键测试），但 GUI 本身可启动、可截屏、
> 可经 UIA 操作。README 的完整「验证清单」中涉及真实 API Key/模型对话的部分仍建议用户按自身环境执行。

## 4. 已知偏差（明确记录，未改动）

1. **Context 未成为「唯一中介」**：生产路径 4 个服务用 `Register` 直接写 `c.store`，
   `Set`/`PushDisposer`/`IsIndependent`/`GetTyped` 仅测试使用；`Resolve()` 只做存在性校验、
   不注入依赖。与论文 §3.3 的理想形态有差距，但架构重构回归面大、收益低，故仅补
   `Close` 锁外执行（A2）与事件契约（F6），其余保持现状。
2. **导出/导入仍走 `[]byte`**：Wails v3 将其映射为 base64；Go 侧 API 保持不变以兼容既有
   单测，改由前端在 `App.tsx` 显式 base64 解码/编码（`decodeExport`/`encodeImport`），
   并在导入前 `JSON.parse` 校验。
3. **`HubService` 仍是无状态转发壳**：插件安装/启停直接改 DSH profile，无事务回滚；
   属外部副作用（论文 §6 系统边界之外），不在本次范围。
4. **`BatchAppendMessage` 未被前端调用，且不支持附件（是能力边界，不是缺陷）**：
   此前本条写作「INSERT 不含 `attachments` 列，若将来启用需补齐」，读起来像静默丢数据。
   2026-11-10 复核后澄清：标准路径 `AppendMessageFull` 对空附件写 **NULL**，
   读取端 NULL 即 `nil`；而 `BatchAppendMessage` 的签名 `[][4]string` **根本没有附件入参**，
   因此恒写 NULL —— 与「无附件」的表示完全一致，两者读回都是 `nil`。
   结论：它能写的是**不带附件**的消息，而不是「带附件会丢」。
   已补 `batchappend_test.go` 3 例（往返 / 附件恒 nil 且有标准路径对照 / 首条才自动命名）把这条结论固化。
   若将来要用它写带附件消息，正确做法是**扩展签名**，而不是往 INSERT 里补列（那时并没有附件数据可写）。
5. **`<script src="/page/page_comm/inject.js">`**：Vite 构建警告（非 module 脚本无法打包），
   属宿主注入的既有项，预览/实机由 DSH 注入，未改动。
6. **费用估算的固有局限（不是缺陷，是设计边界）**：P0-5 已完成按本地定价表折算金额，
   但金额**只反映「token 数 × 单价」的线性折算**，不含真实计费里的阶梯价、最低消费、
   时段折扣等；且 `pricing.json` 由用户维护，**价格会过期**。因此界面一律标注「估算」，
   并刻意**不提供**「自动从某个在线源同步价格」——那需要信任一个远端价格源，属外部依赖。
7. **早期记为「不做」但现已交付**：Light 主题（P5-6）、更新清单签名（P5-5）、
   MCP local 子集（P5-2）、费用估算（P0-5）——见 §2 对应小节。

---

## 5. 实机 WebView2 验证（2026-11-10 实测，推翻此前「本环境无 WebView2」结论）

**环境实测**：
- WebView2 Runtime **157.0.4341.42**（`HKLM:\...\EdgeUpdate\Clients\{F3017226-...}` + `C:\Program Files (x86)\Microsoft\EdgeWebView\Application\157.0.4341.42`）
- 当前会话 `SessionId=1`，与 `explorer.exe` 同会话 → **交互式桌面**，非无头环境
- `go version` = go1.27.1，Wails v3.0.0

**启动方式的关键结论**（2026-11-10 修订）：
- 早期直接 `Start-Process deepseek-desktop.exe` 会启动即退出：`初始化失败: 会话存储失败: unable to open database file (14)`。
  对照实验（`go build` 出的诊断 exe）显示该进程连 `os.Create` 新文件都返回 `Access is denied`，
  而同一份源码用 `go run` 正常 → 当时判定为「DSH 运行时对直接启动的未知子进程施加了文件写入沙箱」。
- **现状**：设置 `DEEPSEEK_DESKTOP_HOME` 指向工作区内目录后，`Start-Process` **可直接启动成功**
  （P5-3/P5-4/P5-5 三轮均如此验证）。此前失败的真正原因见下方「WebView2 用户数据目录」一条。
- `go run .` 始终可用，是排障时的备用路径。

**实测证据链**：

| 层 | 证据 |
|---|---|
| Wails/运行时 | 日志 `Wails=v3.0.0 Compiler=go1.27.1`、`WebView2=157.0.4341.42`、`[WebView2] Environment created successfully` |
| 前端资源 | AssetServer 依次服务 `/`、`/page/page_comm/inject.js`、`/style.css`、`/assets/index-DXzeF77W.js`、`/assets/index-C8LL_u4z.css` |
| 数据初始化 | `config.json`(396B) + `sessions.db`(106496B) + `-wal`(189552B) + `-shm`(32768B) 全部生成 |
| 真实窗口 | `deepseek-desktop` PID 21484，HWND 5900214，标题 `DeepSeek Desktop`，尺寸 1100×720 |
| 首屏渲染 | `PrintWindow` 截屏见 `.verify_window.png`：侧栏/会话列表/主区 DS logo + API Key 引导、中文字体正常、**Light 主题生效**（`system` 跟随系统）、无白屏/黑屏 |
| DOM 结构 | UI Automation 枚举 45 个元素：新建对话/搜索会话(Ctrl+K)/工作区切换/设置按钮/composer/`0 / 32.8k` 上下文用量条/发送消息等 |
| 新增 UI（P3-1） | 设置弹窗 → `权限` tab：UIA `Invoke()` 后 descendants 280→87，出现 `工具权限规则`、`暂无规则 —— 所有工具执行都会弹确认框`、`新增规则`、`资源模式...` → `PermissionsTab` 真实渲染且 `GetPermissionRules` 绑定返回空规则集无异常 |
| 稳定性 | 应用持续运行 >5 分钟无崩溃；`kill` 后后台 job 正常结束 |

**测试手段限制（非应用缺陷）**：
- 窗口 `BoundingRectangle Y` 为负值、`IsOffscreen=True`（被 harness 移到虚拟桌面外），物理坐标点击不生效；
  改用 UIA `InvokePattern` 可正常触发 React 事件。
- WebView2 内部 input 不暴露为 UIA `Edit`，无法通过 UIA 向「资源模式」输入框写入值 → 未做
  「新增规则 → 保存」的端到端交互；该路径已由 `permissions_test.go` 的 `SetRules`/持久化往返覆盖。
- **已补验**：真实模型对话与工具确认弹窗已分别由 §P14（端到端对话 ✅）与 §P15/P16（三态模态 + 钩子）覆盖；
  本条早期记录的「未验证」结论已过期。

**截图证据**（仓库内）：`.verify_window.png`（首屏）、`.verify_permissions.png` / `.verify_permissions2.png`（设置弹窗）、`.verify_confirm_1.png`（三态确认模态）、`.verify_e2e_1.png`（端到端对话）、`.verify_toolconfirm.png` / `.verify_toolexec.png` / `.verify_toolalways.png`（三态审批三条路径实机）、`.verify_worktree.png`（P5-4 worktree 隔离面板，已启用）、`.verify_timeline.png`（P5-3 撤销栈时间线）、`.verify_update.png`（P5-5 更新设置页）、`.verify_cost.png`（P0-5 每请求费用估算）、`.verify_pricing.png`（P0-5 定价表状态与重新加载）、`.verify_diff_2.png` / `.verify_diff_3.png`（P1-4 Diff 卡片折叠/红绿行）、`.verify_undo_1.png` / `.verify_undo_3.png`（P2-2+P5-3 回滚确认框与 redo 后重建节点）、`.verify_wt_1.png`（P5-4 双会话隔离后面板终态）、`.verify_mcp_1.png` ~ `.verify_mcp_4.png`（P5-2 真实 Node MCP server：发现/门禁/结果/重启重连，服务器源码留档于 `.verifymcp/mcp-server.js`）、`.verify_ps_1.png`（P1-2 powershell 工具 + shell 动作 allow 短路）、`.verify_compact_1.png`（P0-2 压缩触发后 composer 的「已压缩」状态与建议压缩提示）、`.verify_spill_1.png`（P1-3 超大输出落盘：模型自述「输出被截断，但完整内容已保存」并 read 落盘文件取尾部）、`.verify_branch_1.png`（P6 分支面板：⑂2 分叉徽标 + 当前叶子 + 从这里继续/分叉到此）、`.verify_retry_1.png`（P27 自动重试：状态栏 `🔁 请求失败，8s 后重试（第 1/3 次）`）、`.verify_queue_1.png`（P28 排队消息：流式中 composer 可输入 + `📥 已排队` 提示 + 排队/停止双按钮）、`.verify_skills_1.png`（P29 Skills：模型精确列出 refactor/review 两个真实技能）。

**P5-3 / P5-4 / P5-5 轮追加实机证据**（2026-11-10）：
- **P5-3**：应用真实启动（`DeepSeek Desktop` 1100×720，HWND 有效），顶栏 `⟳ 撤销栈` 可经 UIA `Invoke()`
  触发，模态渲染空态（截屏 `.verify_timeline.png`）。
- **P5-4**：顶栏 `⑂ Worktree 隔离` 走通「降级提示 → 启用隔离 → 改动清单 → 提交 → 合并回基线」，
  且 `git worktree list` / `git status` / `git log` 证实磁盘层隔离（主仓库 `git status` 为空）与合并结果正确；
  映射跨重启恢复。详见 §P19。
- **P5-5**：设置 → `更新` 标签页正确渲染（截屏 `.verify_update.png`），并**如实显示**未配置发布渠道
  导致自动更新关闭。详见 §P20。

**WebView2 用户数据目录（本轮根因修复）**：Wails v3 默认把 WebView2 用户数据放在
`%AppData%\<exeName>`，该目录下 `EBWebView\Default\LOCK` 的残留会导致控制器创建失败
（`800700aa` / `8000ffff`）。修复为 `WindowsOptions.WebviewUserDataPath` →
`home.go webviewUserDataPath()`（应用数据目录下的固定子目录），此后启动稳定。
详见 §P19。

### P26 · 会话分支 /tree + /fork（对齐 Pi，ROADMAP P1 遗留项，2026-11-11）

**问题**：ROADMAP 第 50 行写着「**P1：加 `parent_id`，做 `/tree` + `/fork`**」。`parent_id`
在 P0-1 就加好了，`context_edit` / `branch_summary` 等分支原语也齐备——**但 `/tree` + `/fork`
从未实现**。根因是 `activeBranch` 恒取 `entries[len-1]`、`appendMessage` 恒以最后一条为父，
**树永远退化成一条链**，`parent_id` 形同虚设。

**修复**：新增 `branch.go` + `sessions.active_leaf_uid`（schema v10）。

| 项 | 内容 |
|---|---|
| 持久化 | `sessions.active_leaf_uid`；NULL = 未指定 → 回退到最后一条（**历史会话行为不变**，迁移无痛） |
| 读取 | `activeLeafUID()`：优先读该列，为空回退到 `leafUID()`（最后一条） |
| 上下文 | `activeBranch(entries, leafUID)` 改为**从指定叶子回溯**；全部 10 个调用点改为先取活动叶子 |
| 追加 | `doAppendMessage` / `doBatchAppendMessage` 以活动叶子为父，写入后**推进** `active_leaf_uid`；`appendContextEdit` / `appendCompaction` 同样推进 |
| 树视图 | `BranchTree(sessionID)`：只含 message 条目（与 `visibleMessages` 同源过滤），返回 depth / 是否活动叶子 / 是否在活动分支上 / 子节点数 |
| 分叉 | `ForkSession(sessionID, leafUID, workspaceID)`：复制「根 → 指定叶子」到新会话，**新 uid**、父子结构保持，标题加 `(fork)` |
| 前端 | `BranchModal.tsx` + 顶栏 `⎇` 入口；节点按 depth 缩进，显示角色徽标/时间/「当前」/「⑂N」分叉徽标；每节点两个动作「从这里继续」「分叉到此」 |

**一个不显眼但关键的坑（实现中发现并修正）**：`activeBranch` 是从叶子**向上**回溯的。
若把 `context_edit` 挂在叶子上而不推进 `active_leaf_uid`，它就成了叶子的**子节点**、
不在回溯路径上，`effectiveEdits` 看不到它 → **省略/替换全部失效**。
旧实现用「leaf = 最后一条（含控制条目）」天然满足这一点；现在必须显式推进。
这个坑由 `TestUndoTrimsMessages` / `TestRedoRestoresFilesAndMessages` 两个既有测试当场抓住。

**语义边界（与 Pi 一致）**：
- **分支不复制数据**：切叶子只改 `active_leaf_uid`，原始历史一条不删，随时切回。
- **fork 只复制「根 → 指定叶子」**，不带兄弟分支过去（新 uid，后续编辑互不干扰）。

**实机验证（2026-11-11，真实网关）**：6 条问答 → 打开分支面板 → 从第 2 条继续 →
再发一条 → 数据库显示第 2 条**有两个子节点**（原分支 + 新分支），原 6 条一条没删；
切回原叶子 → 6 条完整恢复；「分叉到此」分别产生 6 条（fork 自最新叶子）与
2 条（fork 自第 1 节点）两个新会话，标题带 `(fork)`，各有独立的 `active_leaf_uid`。
截图 `.verify_branch_1.png`。

**测试**：`branch_test.go` 9 例——叶子推进、切分支收缩投影、从中间续写产生兄弟分支、
树结构（分叉徽标 / 活动路径节点数）、fork 两种叶子、跨会话 uid 拒绝、空叶子回退、
v9→v10 迁移补列且数据不丢；`sessiontree_test.go` 补 1 例（从中间叶子回溯）。

### P27 · 自动重试（对齐 Pi 的 retry.*，2026-11-11）

**问题**：此前只有「上下文溢出 → 压缩并重试一次」，**没有通用的 provider 错误重试**。
而 DSH 网关有 355 个模型、偶发 429/5xx 是常态——一次瞬时 503 就让整轮对话失败，
用户看到的是「模型坏了」而不是「稍等一下就好」。Pi 有 `retry.{enabled,maxRetries,baseDelayMs,maxAgentDelayMs}`。

**修复**：`APIError`（带 HTTP 状态码）+ `isRetryableError` + `runTurnWithRetry`（指数退避）。

| 项 | 内容 |
|---|---|
| 类型化错误 | `APIError{Status, Msg}`——此前 `extractAPIError` 在 provider 返回 JSON `error.message` 时会**丢掉状态码**，光看字符串无法区分 429 与 400 |
| 重试条件 | HTTP 429 / 5xx、建连阶段的网络错误（`网络请求失败`） |
| **不重试** | 4xx（除 429）、上下文溢出（走另一条路）、用户取消/超时、**流式中段失败**（用户已看到半成品，重试会重复） |
| 退避 | `baseDelay × 2^attempt`，上限 30s；默认 1s 起、最多 3 次 |
| 设置 | `retryEnabled`（默认 true）/ `retryMaxAttempts`（0–10，默认 3）/ `retryBaseDelayMs`（100–60000，默认 1000），设置页可配 |
| UI | 新增 `chat:retry` 事件，状态栏显示 `🔁 请求失败，Ns 后重试（第 i/M 次）：原因` |

**最重要的一条安全约束**：**工具一旦执行过就绝不重试**。
`bash`/`powershell` 等工具有副作用，整体重跑会让命令**二次执行**——这不是「可能出错」，
是「必然出错」。实现里用 observer 收到的 `tool:start` 计数做闸门（`TestRunTurnWithRetryNoRetryWithoutTools` 钉住）。
同理，流式中段失败也不重试：那时用户已经看到半成品，重试会产生重复内容。

**实机验证（2026-11-11，真实网关 + 模拟网关）**：起了一个「前两次返回 503、之后转发真网关」
的 mock（`.mockgw.py`），应用直连它。结果：
- mock 日志精确显示 **503 → 503 → 200**（两次重试后成功）
- 应用日志：`请求失败，8s 后自动重试（第 1/3 次）`、`…第 2/3 次`
- UI 状态栏：`🔁 请求失败，8s 后重试（第 1/3 次）：mock 503 for retry test #1`
- 重试后的回复正常落盘

**测试**：`retry_test.go` 8 例——可重试性逐类判定（429/5xx/400/401/404/建连失败/流中断/取消/超时/溢出/普通错误）、
退避指数与上限、按上限放弃、**工具执行过不重试**、开关关闭不重试、非可重试不重试、
退避期取消立即返回、设置钳制。

### P28 · 排队消息 steering / followUp（对齐 Pi，2026-11-11）

**问题**：`send` 的第一行是 `if ((!text && ...) || streaming || !currentID) return`——
**流式中发送的消息被直接丢弃**。用户正在看一篇长文生成时想补一句「不，换个角度」，
唯一能做的是等它跑完（或中止）。Pi 有 `steer`（当前轮结束后进入）/ `followUp`（等所有待办结束）。

**修复**（纯前端，后端无需改动——`agent:settled` 已是权威空闲信号）：

| 项 | 内容 |
|---|---|
| 队列 | `queuedRef` + `queuedCount` 状态；**全局**队列（不按会话分），因为「本轮」属于当前 run，切会话不该吞掉已排队内容 |
| 输入 | composer 不再 `disabled`；placeholder 改为「回复生成中… 仍可输入，Enter 排队（本轮结束后自动发送）」 |
| 按钮 | 流式中拆成**两个**：`排队`（主按钮，Enter 触发）+ `停止`（次按钮，红色描边） |
| 排空 | `agent:settled` 且**非中止** → 自动把第一条排队消息作为新一轮发出 |
| 中止 | 按 Pi 语义**退回编辑器**（`requeueToEditor`）——不自动发送，让用户改 |
| 提示 | composer 下方 `📥 已排队：本轮结束后自动发送（队列 N）` |

**实现中发现的一个真 bug（值得记录）**：`drainQueue` 最初用 `runningSet`（`useMemo` 的**渲染期快照**）
判断「是否还在跑」。而 `offSettled` 的顺序是
`setRunningSessions(...)` → 同步调用 `drainQueueRef.current()`——
此时 React 还没重渲染，`runningSet` 仍是**旧值**（含本会话），守卫直接 `return`，
**排队消息永远不会发出**。

修法：引入与 state 同步的**可变 ref** `runningRef`，所有 `setRunningSessions` 调用
统一走 `updateRunning(sid, on)`（同步更新 ref + set state）。`drainQueue` 读 ref。
这是「state 快照 vs 同步可读状态」的又一例（与 P9 N9 同源：**派生状态被当成即时状态用**）。

**实机验证（2026-11-11，真实网关）**：
1. 发起 1500 字长文 → 流式中 composer 可输入 → 输入 `queued: now summarize it in one sentence.` → Enter
2. UI 显示 `📥 已排队：本轮结束后自动发送（队列 1）`，本轮继续生成
3. 本轮结束 → DB 出现 `19:01:18 user: …` + `19:01:30 assistant: 摘要回复`——**排队消息自动作为新一轮发出**
4. 再测中止：排队 `ABORT-TEST: …` → 点「停止」→ composer 里出现该文本（len=33），
   **DB 中没有这条消息**——退回编辑器、未自动发送

截图 `.verify_queue_1.png`。

**复测同一特性时又抓到 3 个真 bug（2026-11-11 晚，全部修复并实机验证）**：
本轮不新增功能，而是**回头实测自己刚做的东西**——结果证明它有三个缺陷。

| # | 缺陷 | 现象 | 修法 |
|---|---|---|---|
| 1 | **排空与落盘竞态** | `offSettled` → `drainQueue` → `sendPayload` 会重置流缓冲；若上一轮的 `finally → finalizeStream` 还没 commit，**整轮助手回复被抹掉**（实测 DB 里文章回复完全消失） | 排空**之前先 `await finalizeStream(sid)`**（`commitStream` 有 `committed` 幂等标志，重复调用安全） |
| 2 | **队列是全局的** | 在 A 排队后切到 B，A 跑完时消息被发进 **B**（`drainQueue` 用 `currentID`） | 队列改为 **按会话** `Map<sid, items[]>`，排空只处理 settled 的那个 sid |
| 3 | **`callStreamChat` 用 `currentID`** | `sendPayload(A,…)` 的用户消息正确进 A，但**助手回复进了当前会话 B**（后端 `StreamChat(sid,…)` 的 sid 取的是 `currentID`） | `callStreamChat(sessionID, history)` 显式传会话 |

三个缺陷的共同根因：**「当前会话」被当成了「这条消息属于哪个会话」**。
这与 P9 N9（`streaming` 按会话派生却被当全局用）、P28 初版（`runningSet` 渲染期快照）
是**同一类错误**——派生/环境状态被误当成即时状态。已在三处分别改为显式传参或同步 ref。

**复测结果**（真实网关，A 排队 → 切到 B → 等 A 跑完）：
- A：`user 文章` → `assistant 11837 字符` → `user QUEUED-IN-A…` → `assistant 1935 字符摘要` ✅
- B：**零消息**（不再有泄漏的回复）✅

### P30 · 组合压力测试 + 又一处 N9 同类残留（2026-11-11 晚）

**起因**：功能面基本完整后，不再堆新功能，改为**回头做跨特性组合压测**——
并行会话 + 排队 + 压缩同时发生，这是最容易暴露「状态归属」错误的地方。

**场景**：小压缩窗口（600）下，会话 A 连发 3 批清单 + 1 篇 1200 字长文，
长文流式期间**排队**一条消息，全程不切会话。

**结果（全部正确）**：
- 3 批清单全部收到回复；
- 长文 1200 字请求 → **回复 2455 字符**（排空/落盘竞态修复持续有效）；
- 排队消息在长文结束后自动发出 → **回复 104 字符**，且归属**发起它的会话**；
- **压缩触发**：`tokens_before=1615`，摘要结构完整，三批清单逐条保留在
  `## Critical Context`——压缩与排队、并行三者叠加时仍未丢数据。

**顺带抓到的第 4 处「N9 同类」残留**：

`Sidebar.tsx` 的 `+ 新建对话` 按钮仍是 `disabled={streaming}`。
而 `newChat` 处理器**早已**去掉了 `streaming` 守卫（P4 明确写了「A 运行中允许新建会话」）——
**UI 层还堵着**，与处理器自相矛盾。实测：流式中点该按钮毫无反应，新会话根本建不出来。

修法：去掉 `disabled={streaming}`。实测修复后：流式中点击 → 新建会话并切换成功。

**同时审计了另外三处 `disabled={streaming}`，判断为应保留**：

| 位置 | 判断 | 理由 |
|---|---|---|
| `TimelineModal` 回滚按钮 | **保留** | 运行中回滚会破坏正在进行的轮次（undo 的边界是按消息索引算的） |
| `Composer` 的「本次 R1」开关 | **保留** | 语义是「**本次发送**」的临时覆盖；流式中不存在「本次」 |
| `ModelPanel` 切换模型 | **保留** | 模型是**全局设置**，运行中的请求已取过模型；此时改动会与排队消息的语义混淆 |

**这四处放在一起看，恰好给出一条判断准则**：
> 「按会话派生的 `streaming`」不该用于**跨会话/全局**的操作（新建会话、切模型）；
> 但**本会话内、与本轮状态强相关**的操作（回滚、本次 R1）应当在流式时禁用。
> 误用的代价是双向的：该禁的没禁 → 状态被破坏；不该禁的禁了 → 能力被堵死（N9 与本次均是后者）。

### P31 · 组合压测脚本化（2026-11-11 晚）

**动机**：§P30 的组合压测当时是**手工搭环境**跑的——每次都要重建 home、seed 工作区、写 UIA 辅助脚本，
成本高到不可能常跑。而这类「状态归属」缺陷恰恰需要**反复跑**才能发现。

**交付**：`scripts/combo-test.ps1`——单文件、可重复、自带断言与清理。

| 项 | 内容 |
|---|---|
| 场景 | 小压缩窗口（600）下：会话 A 连发 3 批清单 → 长文流式期间**排队**一条 → 全程不切会话 → 等全部 run 结束 |
| 断言（15 条） | 消息完整（≥8 条）、每轮都有助手回复、长文回复 >1000 字符、排队消息恰好一条且**归属主会话**、压缩被触发且 `tokens_before` 超阈值、摘要含 `Critical Context` 且保留第一批清单、**无跨会话泄漏** |
| 隔离 | 每次新建 `.verify-combo-<时间戳>` 目录；默认跑完清理，`-Keep` 保留现场 |
| 退出码 | 0 全过 / 1 有失败 / 2 环境或 harness 错误 |
| 稳定性 | `Type-Message` 内置 3 次重试（WebView 流式重渲染期间 UIA 树偶发拿不到 composer）；UI 文案断言用**子串匹配**（提示带动态后缀，精确匹配会漏） |

**踩到的两个环境坑**（已写进脚本注释）：
1. `%TEMP%`（C:）的 ACL 不允许子进程建子目录 → 默认现场改到**工作区内**（D:）；
2. `$Home` / `$pid` 是 PowerShell **只读自动变量**，不能用作参数名。

**稳定性验证**：连跑 4 次全部通过（PASS 计数 15/15/18/18——后两次因为现场目录里多出了前一轮的会话，
断言按主会话过滤，计数略高但 **0 失败**）。

### P32 · /clone 与 LLM 分支说明（Pi 对齐收尾，2026-11-11 晚）

**问题**：对比矩阵里「该学」清单只剩这两项——都是 Pi 明确有、我们明确没有的。

**① `/clone`**：`ForkSession` 早已实现「从指定叶子复制活动分支」，但**缺一个「复制当前分支」的便捷入口**。
Pi 的 `/fork`（指定更早节点）与 `/clone`（复制活动分支）在底层是同构的，差别只在叶子从哪来。

- `SessionStore.CloneSession(sessionID, workspaceID)` = 取 `activeLeafUID` 后转调 `ForkSession`
- 前端 `BranchModal` 底部加「克隆当前分支」按钮

**② LLM branch summary**：`branch_summary` 这个 entry_type 早就定义了（P0-1），但**从未被生产或消费**
——一个纯粹的死常量。Pi 的做法是切分支时可为刚离开的分支生成说明，挂到分支点上。

- 存储：`AppendBranchSummary(sessionID, leafUID, content)`，挂在**被描述的节点**下
- 可见性：`contextView` 收集「父节点在**活动分支**上」的 branch_summary
  → 只在它所属的分支被激活时注入（与 context_edit 的「分支相对」语义一致，不串到兄弟分支）
- 注入：`contextMessages()` 把它作为 **system 消息**放在压缩摘要之后、对话之前
- 生成：`ChatService.SummarizeBranch(sessionID, leafUID)` → LLM 生成（150 字以内，要求列目标/关键动作/当前状态）
- 前端：每个分支节点加「生成分支说明」按钮

**实机验证中发现并修掉的一个真缺陷（重要）**：`SummarizeBranch` 最初直接用 `settings.BaseURL`，
但**网关模式**下生效端点是本地 DSH 网关——拿网关的 key 去打 `https://api.deepseek.com` 必然 401。
聊天路径早就走 `resolveChatEndpointFor()`，我的新代码漏了。改为走同一解析后实机通过。

> **这是一个可复用的教训**：**任何**新增的 provider 调用（不只是聊天）都必须走
> `resolveChatEndpointFor()`，不能直接用 `settings.BaseURL`。已写进代码注释。

**实机验证（真实网关）**：
- `/clone`：克隆产生新会话、消息数与原会话一致、**条目使用新 uid** ✓
- branch summary：LLM 生成的说明落库为 `branch_summary` 条目，内容抓住分支主题
  （「为分布式键值存储设计提供一致性与可用性取舍建议」，列出已完成动作与当前状态）✓

**测试**：`branch_test.go` 新增 4 例——克隆复制活动分支、分支说明只在该分支激活时可见、
跨会话节点拒绝、提示构造。

### P29 · Skills 技能体系（agentskills.io / Pi，2026-11-11）

**问题**：Pi 有完整的 Skills 体系（agentskills.io 规范），本项目只有硬编码 system prompt +
AGENTS.md。没有「可复用、可分享、按需加载」的 agent 能力单元。

**修复**：新增 `skills.go` + `ListSkills`/`ExpandSkill` 绑定 + `/skill:<name>` 斜杠命令。

| 项 | 内容 |
|---|---|
| 形态 | 一个 skill = 一个目录 + `SKILL.md`（frontmatter：name/description/license/compatibility/allowed-tools/disable-model-invocation） |
| 发现 | 全局 `<应用数据目录>/skills/` + 项目 `<工作区>/.agents/skills/`；**项目优先**（同名保留先发现者） |
| 注入 | **只把 name+description+path 放进 system prompt**——正文不注入（否则 N 个 skill 的完整正文会撑爆上下文）。模型按需 `/skill:<name>` 拉正文 |
| 信任 | 项目级 skill 只在工作区**已信任**时加载（与 `.agents/*` 下其它内容一致） |
| 容错 | 缺 name/description 的畸形条目跳过；无 SKILL.md 的目录忽略；结果按名称排序保证可预期 |
| 斜杠命令 | `/skill:<name> [args]` → 正文 + `## 用户参数` 追加，放进 composer 供用户编辑后发送 |

**实机验证中发现并修掉的两个真缺陷**：

1. **BOM 导致技能被静默跳过**。`Set-Content -Encoding UTF8`（PS 5.1）与 Windows 记事本
   都会写 UTF-8 BOM，而 `strings.TrimSpace` **不把 U+FEFF 当空白** →
   `HasPrefix(content,"---")` 失败 → frontmatter 整个解析不出来 → 两个技能**一个都发现不了**
   （`discoverSkills` 返回 0）。修法：解析前剥 BOM（`stripBOMString`）。
   **同一个坑也存在于 `parsePromptTemplate`**（Prompt 模板的 frontmatter），一并修掉。
   这是继 `settings.go` 之后本项目第三次遇到 BOM 问题——**凡是解析「用户可手改的文本文件」都要先剥 BOM**。
2. **技能注入挂在 `if settings.UseTools` 里**。技能是 agent 能力，正文可能完全不涉及工具
   （例如 review 只做分析）。挂在工具开关下会让「关掉工具」连带丢掉整个技能体系。
   实测 `useTools:false` 时模型回答「我无法直接获取技能列表」并**编造**了 7 个不存在的技能；
   移出后同一问题下模型**精确列出** `refactor`(global，仅可 /skill 显式加载) 与
   `review`(project，允许 read/grep)——与真实清单完全一致。

**测试**：`skills_test.go` 9 例——项目覆盖全局、未信任不加载项目技能、畸形条目跳过、
**带 BOM 必须能解析**、元数据不含正文、`/skill` 展开含参数、未知技能报错、
名称大小写不敏感、frontmatter 各字段解析。

### P34 · 收尾打磨与最终验收（2026-11-12 凌晨）

P32 之后复核出两处不一致，加上偶发失败抓取器的固化，随后做了一次干净状态下的串行全验收。

**① `branch_summary` 漏出 token 计量**。`contextMessages()` 会把分支说明作为 system 消息发给模型，
但 `entriesTokenEstimate` 只统计 `EntryMessage`——composer 显示的占用偏低、压缩阈值判断偏晚。
修法：计量把 `EntryBranchSummary` 一并计入（「计量 = 实际发送的内容」）。回归 `TestBranchSummaryCountedInMeter`。

**② clone/fork 标题不可区分**。两者都加 `(fork)` 后缀，侧栏无法分辨「当前分支的副本」与
「从更早节点分出来的」。修法：抽 `forkSession` 共用实现，标题后缀由入口决定
（`(clone)` / `(fork)`）。回归 `TestCloneTitleSuffix`。

**③ 偶发失败抓取器固化**：`scripts/flake-hunt.ps1`——`go test -v` 循环，失败瞬间把用例名/堆栈/
完整输出落盘 `.flake-<时间戳>.txt`，每轮汇总进 `.flake-summary.log`。支持 `-Race`、`-Package`。
针对 §P25 那次约 1/90 的偶发失败——**已挂 25 轮长跑全绿未复现**（累计 114 次连跑 1 次失败）。

**④ 排队提示也按会话隔离**：`queueNotice` 原来是全局字符串——在 A 排队后切到 B，B 的 composer
会显示 A 的排队状态（`queuedCount` 早已按会话派生，notice 却没有，同一不一致的第二处）。
修法：`queueNotices: Record<sid, string|null>`，与队列同生命周期。实机验证：A 排队显示提示、
切到 B 后无提示；A 跑完排队消息照常自动发出。

**⑤ 第 5 处之后的全量自查**：列出 App.tsx 全部 useState，逐个核对「是否有会话维度却存成全局」。
结果：`lastUsage`/`streamText`/`streamReason`/`streamDiffs` 已由 `openSession` 从 `streamsRef` 恢复、
`toolActivity`/`activeTools` 由事件带 sessionID 过滤、`editingMessageId` 在切换时显式清空——
**无第 6 处**。状态归属类问题至此系统性清零（共修复 5 处：§P9 N9、§P28 竞态、§P28 队列归属、
§P28 callStreamChat、§P30 按钮、§P33 提示）。

**最终验收（干净状态串行执行）**：

| # | 门 | 结果 |
|---|---|---|
| 1 | `go vet ./...` | ✅ 0 |
| 2 | `go test ./... -count=1` | ✅ 447 PASS + 3 SKIP |
| 3 | `go test -race ./... -count=1` | ✅ 63.411s |
| 4 | `tsc --noEmit` + `vitest` + `vite build` | ✅ 0 / 31 例 / 630.63 kB JS + 1.06 kB CSS |
| 5 | `wails3 generate bindings` + `go build` | ✅ 106 Methods / 65 Models / 14 Events / 26,570,240 B，exe 内嵌 bundle = dist |
| 6 | `scripts/combo-test.ps1` | ✅ 15/15（压缩 tokens_before=2942、排队归属正确、无跨会话泄漏） |
| 7 | `scripts/branch-test.ps1` | ✅ 11/11（克隆消息数一致+新 uid、LLM 说明落库且抓主题） |

**⑥ 队列管理 UI**（11-12）：排队消息此前「只进不出」——看不到队列内容、也无法撤回。补齐：
composer 的排队提示下列出**每条明细**（文本 + ✕ 按钮），点击撤回（队头撤回时文本回编辑器，与 abort 同语义）。
实机验证用 slow-gateway（延迟 90s 返回固定响应的 mock，`scripts/slow-gateway.py`）把一轮拖到足够长：
排 KEEPME/REMOVEME 两条 → 撤回 REMOVEME → 队列 UI 只剩 KEEPME → 本轮结束后 **DB 统计 KEEPME 恰好 1 次、REMOVEME 0 次**。
（注：快模型一轮只要 8–15s，排队 UI 操作根本来不及做——slow-gateway 是专门为此造的验证工具。）

### P37 · question 工具（GAP_PLAN A1，2026-11-12 凌晨）

**问题**：模型只能「在回复文本里问」，用户答完要手动开新一轮——交互断链。

**修复**：新增内置工具 `question`（对齐 DSH `dsh-tool-ask-user` / OpenCode `question`）：
- Go：`toolquestion.go`（独立注册表，与 confirm 注册表分离——回填语义不同）+
  `sessionID` 穿透 `executeToolBatch`/`runSingleTool`/`runToolLoopObserved`（事件路由用）
- **fail informative 而非 fail closed**：超时/取消/无 UI 返回「用户没有回答，请基于已有信息继续」
  给模型——模型据此自行决策，而不是把「拒绝」误读为否定答案（实机验证：模型 reasoning 明确复述降级说明）
- 不走权限规则表（问用户不是危险操作）；计入确认队列串行（一次只弹一个，与 confirm 互斥渲染）
- 前端：`QuestionDialog`（选择按钮组 + 开放回答 + 倒计时 + 跳过）；绑定 `question:ask`/`question:answer`（16 事件）

**实机验证**：模型按指令调用 question → 弹窗渲染（三选择 + 240s 倒计时）→ 未点击超时 →
模型 reasoning 复述降级说明并**自行发起新工具调用继续本轮**。

**测试**：`toolquestion_test.go` 7 例。

**结论**：自建功能面完整、Pi 对齐完成、全部已知缺陷修复、可重复验证脚本就位'
（`combo-test.ps1` / `branch-test.ps1` / `flake-hunt.ps1` / `lib/ui-harness.ps1`）。
剩余事项均不在代码内：等偶发失败再现（工具已挂）、外部发布条件（CA 证书 + 渠道）。
### P36 · 导出/导入保真活动叶子（2026-11-12 凌晨）

**问题**：导出/导入在 P0-1 时补齐了树字段（uid/parent_id/entry_type/context_edit），
但 **`sessions.active_leaf_uid` 没有随行**——导入后所有分支会话都退回线性行为，
用户切过的分支状态静默丢失。这是 P6 分支落地后的**数据保真缺口**。

**修复**：
1. `Session` 增 `ActiveLeafUID` 字段（`omitempty`，仅供导出/导入使用；运行时读取走 `activeLeafUID()` 的回退语义）
2. `ExportSessionsJSON` / `ExportSessionJSON` 导出时补查活动叶子（`ListSessions` 不查该列，逐会话补一次——导出非热路径，正确性优先）
3. `ImportSessionsJSON` 恢复该列（NULL 时保持 NULL，由 `activeLeafUID()` 的「回退最后一条」兜底；引用悬空 uid 由 `activeBranch` 的悬空叶子兜底，不会崩）

**回归**：`TestExportImportPreservesActiveLeaf`——4 条消息切中间叶子 → 导出 → 全新库导入 →
断言活动叶子恢复、投影只剩 2 条（分支语义完整）。**首跑就抓到了 `ExportSessionsJSON` 走 `ListSessions`
不带叶子的第二层问题**——测试写对时它就是活的。

**另**：`scripts/branch-test.ps1` 的克隆断言首版按标题过滤（`(clone)` 后缀），
但克隆当时还没有后缀——修复后断言改为「非主会话且消息数与主会话一致」。
这是「先写断言再看实现」反而漏掉实现变更的例子，如实记录。

**横向排查：会话数据流经的全部路径**（本次经验固化为检查表——
新增任何会话级状态时，以下每条路径都要过一遍）：

| # | 路径 | 本次状态 |
|---|---|---|
| 1 | `GetMessages` / `contextView`（运行时上下文） | ✅ P6 时已按活动叶子 |
| 2 | 导出/导入 | ❌→✅ 本次修复（P36） |
| 3 | 整库备份/恢复（`VACUUM INTO`） | ✅ 整库复制，天然保真 |
| 4 | `branch_summary` 条目往返 | ✅ messages 表全条目导出，自然覆盖 |
| 5 | worktree containment | ✅ 与会话树无关 |
| 6 | 撤销栈 `undoTimeline` | ✅ P6 时已按活动叶子 |
| 7 | 快照 `planUndo` / `messagesBeyond` | ✅ P6 时已按活动叶子 |
| 8 | FTS 索引 rebuild | ✅ P6 时已按活动叶子 |

**教训**：P6 改造了 10 个调用点，但「导出/导入」不在任何调用点清单里——
它是**独立的旁路**，只有从「数据还会流经哪里」的角度扫一遍才能找到。
下次新增会话级状态（如队列持久化、分支颜色标记），按此表逐条过。'
### P38 · todo 工具（GAP_PLAN A5，2026-11-12 凌晨）

**问题**：长任务里模型没有「计划板」——要么在回复文本里列步骤（用户看不到进度），
要么跑偏了无法回看。DSH `tool-todo` / Claude Code `todoWrite` / Pi 都有，本项目缺。

**设计取舍**（与 DSH 语义一致）：
1. **每会话一份、整体覆盖**（last-write-wins）：模型每次给**完整列表**。
   增量式 API（add/remove）会让「模型漏掉某条」变成静默丢失。
2. **独立 `todos` 表（schema v11）而非消息条目**：
   - 不进消息树 → 不参与分支/投影、不计 token 估算、重启可见；
   - `messages` 表只承载对话——把清单塞进消息会让树语义复杂化并污染投影。
3. **只读展示**：清单由模型维护，用户不改（改了会与模型认知不一致）。

**实现**：
- `todostore.go`：`SetTodoList` / `GetTodoList` / `ClearTodoList`（清空删行而非写空数组）
- `tooltodo.go`：`parseTodoItems`（对象数组 / 字符串数组 / JSON 字符串三种形态，
  空条目跳过）、`normalizeTodoStatus`（大小写与常见变体归一，未知回退 pending）、
  `renderTodoResult`（回显完整清单，模型据此确认写对了）
- **store 经 `toolExecOpts` 注入**（`withStore`），与 `sessionID` 同一机制——
  工具层拿不到 ChatService，opts 是既有的上下文注入通道
- 前端 `TodoPanel`：未完成在前、已完成/已取消折叠底部；空清单不渲染

**两个实机发现**：
1. **首版清单写入后 UI 不显示**：`refreshTodos` 只挂在 `agent:settled`，
   而模型常在一轮**中途**写清单（后面还要继续工作几十秒）→ 面板晚几十秒才出现。
   修法：`ToolEnd` 事件里识别 `tool === 'todo'` 立即刷新（settle 刷新保留为兜底）。
2. **测试隔离假设错误**：`TestAskQuestionDegradesWhenUnanswered` 假设
   `application.Get() == nil`，但 `events_test.go` 在同一测试二进制里创建真
   application（并行下非 nil）→ 走「发事件+超时」分支，措辞不同导致断言失败。
   修法：断言**语义不变量**（不是用户回答 + 提及未回答）而非具体路径。
   **教训**：跨测试文件共享全局状态（Wails application）时，任何「测试环境无 X」
   的假设都不可靠。

**回归**：`tooltodo_test.go` 7 例 + `TestSchemaMigrationV10ToV11`——
迁移建表/版本推进/数据不丢、往返与整体覆盖、**清单不进消息投影**、
三种参数形态、状态归一化表、无 store 降级、显式清空。

**实机验证**：真实网关下模型按指令调用 todo → DB 落库 3 条（in_progress/pending/pending）
→ 面板渲染「📋 任务清单 / 3 项进行中」+ ◐/☐ 状态标记。
### P39 · 文档写入事故与重建（2026-11-12 凌晨，过程记录）

**事故**：更新 README 的测试计数时，一次 `ReadAllText → Replace → WriteAllText`
把 `README.md` 写成 **0 字节**。工作区**无 git、无备份**，其它 9 份文档完好。

**定位**：不是编码问题（UTF-8 无 BOM 写入本身正常），而是**链式读改写缺少结果校验**——
命令只检查了「命令是否报错」，没检查「文件是否还是那个文件」。写失败后无任何信号。

**恢复**：从本会话上下文中重建（顶部分钟 positioning 块多次读过、
§功能 清单有一段曾被误提取到别处而完整留在上下文里、其余章节按项目实际状态重写），
并**逐条核对事实**：内置工具数（10，含 powershell——原稿「8 内置 + powershell」重复计数）、
测试文件数（44）、Benchmark 数（14）、exe 体积、bundle 体积、绑定面数字、PASS/SKIP 数。
重建后 18.7 KB / 118 行，交叉引用与脚本引用全部有效。

**教训（固化为操作规范）**：
1. **文档写操作必须「写后验证」**：写完全量读回，断言关键标记仍在、长度合理。
   只验证退出码不够——0 字节写入同样返回成功。
2. **重要文档改动前先备份**：`Copy-Item README.md README.md.bak` 一行成本，
   换掉一次不可逆损失。
3. **优先用 `edit` 工具做定点替换**，而不是 PowerShell 全量读改写——
   后者把整个文件当作变量搬运，任何环节出错都是全量损失。
### P40 · PDF 附件提取 + 大图缩放（GAP_PLAN A2，2026-11-12 凌晨）

**问题**：附件只支持图片（base64）与文本（内联），PDF 被直接拒绝
（「暂不支持的附件类型」）；且图片不做降采样，一张 6000×4000 的手机照
base64 后能到 8MB 上限，撑爆上下文。

**实现**：
1. **PDF → 文本**（`pdftext.go`）：纯 Go 库 `github.com/ledongthuc/pdf`（BSD-3，无 CGO）。
   **在附加时提取**而非请求时——提取确定性、附加后即普通文本附件（DB 小、payload 小、
   逻辑与 .txt 一致）；若在请求时提取，每轮重复解析且 DB 要存原始字节。
   三条硬边界：≤20MB、文本 ≤500KB（超出截断附说明）、**加密/无文本层明确报错**
   （fail informative：告知「可能是扫描件/图片型 PDF」，不静默变空附件）。
2. **大图降采样**（前端 canvas）：长边 2048px、JPEG q0.85、有 alpha 回退 PNG；
   仅在「体积 >4MB 或 长边 >2048」时触发；缩放后反而更大则用原图。
3. **路由逻辑抽成纯函数** `frontend/src/attachments.ts`：FileReader/canvas 在 jsdom
   跑不了，但「这个文件走哪条路、超限了没有」是纯判断，必须钉住。

**验证**：
- ✅ **真实 PDF 端到端**：系统上真实 PDF（含 CJK 字体与压缩流，mygo testdata，MIT）
  跑完整绑定路径（data URI → base64 → 提取）→ 提取出中文文本。
- ✅ 7 个 Go 测试（`pdftext_test.go`）：正常/多页/data URI/超限/损坏/无文本层/真实 fixture。
- ✅ 15 个前端测试（`attachments.test.ts`）：四类路由、超限拒绝、边界值、缩放判定。
- ⚠️ **未验证的一环**：原生文件对话框对 UIA 自动化有抗性
  （`SetValue` 超时、`SetFocus` 报「无法接收焦点」），「点击附加 → 选 PDF → 出现在输入框」
  这一步没有端到端实机验证。Go 绑定与前端路由已各自验证；缺口仅在原生对话框交互本身。

**两个实测发现**：
1. **PDF 字体的康熙部首问题**：缺 ToUnicode 映射时，部分汉字被提取为部首码位
   （⼈ U+2F08 而非 人 U+4EBA）——字形正确、码位不同，模型仍可阅读，精确匹配会失败。
   测试断言已据此调整，**如实记录为已知局限**。
2. **空 MIME 回退为文本**：`TEXT_MIME` 的 `|$` 分支使空/未知 MIME 走文本路径
   （best-effort，原始实现既有行为）。测试补了一条钉住该行为，
   避免日后被「顺手清理」掉而改变语义。
### P41 · instruction globs（GAP_PLAN A3，2026-11-12）

**问题**：项目指引只有固定文件名的 AGENTS.md 分层发现（nearest-first），
无法把 `docs/`、`spec/` 等目录下的约定纳入上下文。OpenCode 的 `instructions`
支持 glob，本项目缺失。

**实现**：
1. `settings.go` 增 `InstructionGlobs []string` + `sanitizeInstructionGlobs`
   （trim/去空/限长 256/去重/上限 16；非法条目丢弃不报错）。
2. `projecting.go` 的 `collectInstructionFiles`：在 AGENTS.md 之后追加 glob 命中，
   **共用 5 个文件预算**（不额外撑爆上下文），单文件 ≤2MiB 同边界。
3. **自己实现 `**` 递归 glob**——这是本项最有意思的发现：
   **Go 的 `filepath.Glob` 不支持 `**`**，它把 `**` 当两个 `*`（只匹配单层），
   于是 `spec/**/*.md` 匹配不到 `spec/api/v1/x.md`。而 `**` 正是 OpenCode
   instructions 文档里的标准写法，不支持就等于没实现。
   自实现的 `globFiles`：`**` 匹配**零个或多个**目录段（与 doublestar 一致），
   其余段沿用 `filepath.Match` 的 `*`/`?`/`[...]`。
4. 安全边界：pattern 先清洗，**含 `..` 的 glob 直接跳过**
   （`filepath.Glob` 不做 `..` 归一化，会逃逸出工作区）。
5. 确定性：命中文件按路径排序——顺序本身是隐含优先级，不能随机。

**顺带修的同一类缺陷**：AGENTS.md 原本挂在 `if settings.UseTools` 里。
这与 P29 的 Skills 是**同一类错误**：项目上下文（命名约定、目录结构、编码规范）
与「有没有工具」无关，挂在工具开关下会让「关掉工具」连带丢掉整个项目指引。已移出。
（这是「状态/能力归属」判别式的第 7 处应用——前 6 处是 §P9 N9、§P28 三处、§P30、§P33。）

**实机验证（捕获真实请求体）**：用 `scripts/capture-gateway.py` 记录发往模型的请求：
- `instructionGlobs:["docs/*.md"]` → system prompt 含 AGENTS.md（在前）+
  `docs/api.md`、`docs/conventions.md`（字典序在后），三份内容完整。
- `useTools:false` → 指引仍注入（`tools: 0`，system 仅指引）——归位修复得到验证。

**测试**（8 个）：基础追加与顺序、`**` 递归与零段语义、`dir/**`、字典序稳定性、
**与 AGENTS.md 共用预算**、**`..` 逃逸被拒**、超大跳过、坏 pattern 不中断。

**工具**：新增 `scripts/capture-gateway.py`（记录请求体 + 固定响应）——
比观察模型回复更直接的验证手段：直接看「模型到底收到了什么」。
### P42 · Windows ACL 沙箱（GAP_PLAN A4，2026-11-12）

**问题**：路径 containment（`checkToolPath`）只覆盖 read/write/edit/ls/grep/find；
**bash/powershell 完全没有文件系统约束**——模型可以 `Remove-Item -Recurse C:\`。
确认框只显示命令文本，用户未必意识到它会写到工作区之外。

**机制**（读 DSH `dsh-sandbox-windows-acl` 源码后对齐，非凭空设计）：
1. 造**能力 SID**（`S-1-4-<hash>`，NonUnique 授权机构）——由工作区路径**确定性派生**，
   同一工作区永远同一 SID（ACE 可跨重启复用，不堆积）；
2. 在工作区与私有临时目录的 DACL 上**显式允许**该 SID（读写执行 + 继承）；
3. `CreateRestrictedToken` 造受限令牌，RestrictedSids = `{登录 SID, Everyone, 能力 SID}`；
4. 用该令牌启动 shell（`exec.Cmd` + `SysProcAttr.Token`）。

**两个只有实测才能发现的实现细节**：
1. **`CreateRestrictedToken` 返回的句柄权限不足**——直接交给 `CreateProcessAsUser`
   一律 `ERROR_ACCESS_DENIED`（连 `cmd.exe` 都启动不了）。必须先
   `DuplicateTokenEx(TOKEN_ALL_ACCESS, TokenPrimary)` 复制一次，限制列表随复制保留。
   （诊断路径：对照「当前令牌 / DuplicateTokenEx / CreateRestrictedToken」三种句柄，
   只有 Duplicate 的成功。）
2. **必须带 `WRITE_RESTRICTED` 标志**（DSH 用 `Flags=9`）。漏掉它（Flags=0）时，
   受限 SID 列表作用于**所有**访问检查——实测现象是「cmd 能启动，但 whoami/dir 全挂」，
   连 System32 都读不了。带上后读走令牌自身 SID（不受限）、写要求受限 SID 也被授予。
   **这正是「读不受限、只约束写」的关键开关**。

**设计边界**：
- **只约束写**：shell 仍能正常读系统文件、加载 DLL（否则什么都跑不起来）；
- **fail closed**：令牌创建/授权失败 → 返回错误，**绝不**退回无约束执行
  （这是 degrade-not-block 原则在安全特性上的例外：沙箱静默失效比不跑更糟）；
- 私有临时目录 + TMP/TEMP 重定向：工具写临时文件落到受控目录；
- 工作区 ACE **刻意留存**（只授予一个无人具备的 SID，不扩大任何真实账户的权限）。

**顺带交付**：
- `DiagnoseAclSandbox` / `RepairAclSandbox` 两个绑定（113 Methods）；
- 内置技能 `diagnose-windows-sandbox-acl`（`//go:embed` 发行，幂等安装，
  已存在则不覆盖）——告诉模型「被拒时先诊断、别直接关沙箱」；
- 设置项 `sandboxAclEnabled`（默认 false，会挡住 `npm i -g` 这类合法命令）
  + 通用设置页开关。

**测试**（9 个，全部真实功能测试——真的造令牌、真的起进程，不是 mock）：
授权与 SID 稳定性 / 工作区内可写 / **工作区外被拒** / 读系统正常 /
私有 TMP / 撤销-修复往返 / 无令牌时不无约束启动 /
**经 `execBashWithProgress` 的端到端接线**（开与关两种）。

**实机观察**：真实应用里模型**三次拒绝**执行写向工作区外的命令
（含相对路径 `..\outside\...`）——它读到了工作区指引并判断越界。
这既是好现象（指引有效），也说明「靠模型自觉」与「靠 OS 强制」是两层互补的防线：
模型可能妥协，ACL 不会。
### P43 · 计划模式（GAP_PLAN A6，2026-11-12）

**问题**：复杂任务里模型容易「边调研边改」，等用户看到时已动了七八个文件。
计划模式让模型**先只调研规划**，把完整计划交用户审阅，批准后才动手——
把「方向错了」的成本从「改一堆文件」降到「改一段计划」。

**语义**（读 DSH `dsh-plan-mode` 实现后对齐，非凭空设计）：
1. 开启后每个模型请求注入「只调研与规划、不得改动」的指引；
2. `exit_plan_mode` 工具提交完整计划 → 用户审阅 →
   批准 = 退出计划模式并开始执行；保留 = 带反馈回到模型修订后再次提交；
3. `/plan off` 直接退出；
4. 状态**随会话持久化**（DSH 的 "logged per-agent collaboration state"）。

**实现**：
- `sessions.plan_mode`（schema v12）——**从一开始就同步导出/导入**
  （P36 的教训：新增会话级状态必须走完整条数据流，有回归测试钉住）；
- 指引放在工具开关之外（「只调研不执行」与有没有工具无关）；
- `exit_plan_mode` **条件准入**：仅计划模式开启时加入工具集（DSH 的 progressive admission）；
- 计划形态校验：必须以 `# 标题` 开头（与 DSH 一致）；
- 前端 `PlanReviewDialog`：渲染计划全文 + 反馈框 + 批准/继续规划。

**与 DSH 的差异（如实说明）**：DSH 把状态做成会话日志投影（projection），
fork/resume 天然恢复；本项目用一列 DB 状态——语义等价、实现更轻。

**实机验证（完整闭环）**：
`/plan` → 徽标出现 → 模型提交计划 → 审阅窗渲染（标题取自第一个 `#` 标题）
→ 批准 → `plan_mode=0` 且徽标立即消失 → 重启后状态正确恢复（关闭）。

**实机抓到并修复的缺陷**：批准后端已关闭（DB 里 `plan_mode=0`），
但**前端徽标仍然显示**——`onRespond` 只调了 `SetPlanMode` 后端接口，
没有同步 `setPlanModeOn(false)`。这是「状态双写只写了一边」的典型：
本地 state 与 DB 各存一份，UI 读的是本地，后端改的是 DB。
修复：批准时先 `setPlanModeOn(false)` 再调后端。

**测试**（9 个）：v11→v12 迁移、SetPlanMode 往返（含 GetSession 模型）、
**导出/导入保真**、指引注入与否、计划形态校验、非计划模式拒绝、
工具条件准入、`firstMarkdownHeading`、审阅回填通道。
### P44 · 持久 shell（GAP_PLAN A7，2026-11-12）

**问题**：bash/powershell 每次都是新进程（`cmd /c` / `powershell -Command`），
`cd X` 下次就忘、`set/export` 不保留、激活 venv 后 PATH 不保留——
长会话里模型必须把「进入目录 + 激活环境」重复写进每一条命令。

**实现（低风险版 = 观察而非解析）**：
不起长驻进程（ConPTY/PTY 方案的进程管理与超时清理风险高），改为：
1. 每条命令后追加一段探针（cmd：`& echo <随机标记>& cd& set`；
   PowerShell：`-EncodedCommand` 跑 `Write-Output <标记>; Get-Location; env:` dump），
   一次性拿到命令执行后的**最终 cwd 与环境变量**；
2. 把「与基线（os.Environ）的**差集**」记到该会话的状态里，下次调用应用回去；
3. `probeSplitter` 按行分流：用户输出照常实时流向 UI，探针输出单独收集——
   **不污染实时输出与最终结果**（否则 cwd + 全量环境变量会出现在每条命令的输出里）。

**为什么是「观察」而不是「解析命令文本」**：venv / conda 激活脚本造成的 PATH 改动
**无法靠文本解析可靠捕获**；执行后 dump 一次环境变量，任何改动能被看见。

**三个实测踩出来的细节**（都是「不踩就不知道」级别）：
1. **cmd 的 `&` 前不能留空格**：`set VAR=value & echo …` 会把 value 设成 `value `
   （带尾空格）——cmd 把 `&` 之前的文本整段当作上一条命令。必须 `command& echo …`。
2. **标记后紧跟 ` \r\n`**：cmd 的 `echo MARKER &` 会带上 `&` 前的空格，
   解析时若不剥掉，cwd 会被解析成空串——**表现为「状态永远不更新」**，
   且症状（shell 不保持）与「功能没实现」完全一样，极易误判。
3. **PowerShell 探针必须用 `-EncodedCommand`**：实测多层参数传递下
   PowerShell 会吞掉脚本里的 `=` 与引号（`-Command` 直接传脚本会语法报错）。

**测试**（10 个）：
- 4 个真实功能测试（真起进程）：cwd 跨调用保持、环境变量跨调用保持、
  会话间隔离、关闭时行为与引入前一致。调用的是**生产入口** `execBashWithProgress`
  ——与真实工具调用同一条路径，不是另写的测试专用入口。
- 6 个单元测试：探针解析、分流器（含标记跨 Write 边界、标记与用户输出同行）、
  缺标记、空行跳过、env 差集。

**一处如实记录**：实机模型驱动的端到端演示**未成功**——模型在本次会话里反复发出
**空参数的工具调用**（`<invoke name="bash"></invoke>`）直至撞上 25 轮上限。
这是模型侧的工具调用格式问题，与 A7 无关（同会话其它工具调用同样受影响）。
已验证的是：设置项从 config 正确流到工具路径、命令免确认执行成功
（allow 规则生效后 `bash 完成 · 31ms`）。
### P45 · 工具结果修剪（GAP_PLAN A8，2026-11-12）

**问题**：一次 `go build` 或大文件读取可能产生 50–200KB 的工具结果。
它们在历史里**已经看过了**，但整段重发既贵又挤占窗口。
此前只有 LLM 摘要一条路——为「回收一点空间」付一次模型调用。

**实现：两级压缩**
```
超预算 → ① 确定性修剪长工具结果的中间跨度（零 LLM 成本）
        → ② 仍超 → LLM 摘要（compaction.go）
```
- 保留首尾各 25%，中间替换为 `[... tool result middle pruned ...]`（与 DSH 一致）
  ——模型仍能看到「这段输出讲什么」与**结尾的结论/错误**（错误常在末尾）。
- **非破坏性**：只作用于发给模型的副本；存储/导出/undo 看到的都是原文
  （与 context_edit 的「存储是权威、发送是投影」一致）。
- 保护最近 4 条消息；短于 2000 字符的不剪（收益不抵可读性损失）。
- 抽成 `applyLevelZeroPruning` / `needsLevelOneCompaction` 两个函数：
  两级决策值得被单测覆盖，而闭包内的代码无法直接测。

**实测踩出来的 bug（挂死，不是失败）**：
外层资格判定用**字节数**（`len(out[i].Content)`），内层 `pruneMiddle` 的守卫用
**rune 数**（`len(runes)`）。中文内容 6000 字节只有 2000 rune →
「外层说还够长、内层说不必再剪」→ 同一条被无限次选中且原样返回 → **测试挂死**。

这个 bug 值得记：它不会以「失败」的形式出现，而是以「卡住」出现——
如果没有 `-timeout`，它会一直跑到天荒地老。而根因是**同一个概念（长度）
在两层里用了两种度量**，这类不一致在纯英文内容下永远暴露不出来。

修法：统一按 rune 计，并加「无进展保护」（内容没变就终止）——
即使将来再出现类似的度量不一致，也不会挂死。

**测试**（14 个）：超预算才剪、首尾保留、保护最近 N 条、短消息跳过、多轮削减、
**非破坏性（原切片不变）**、多字节不切断、无内容可剪、
两级决策（关闭时不剪 / 超预算触发 / 达标后不需第 1 级）、统计与标记辅助。

**实机验证未完成的说明（如实记录）**：
尝试用 `scripts/capture-gateway.py` 捕获真实请求体来验证修剪是否出现在发给模型的
内容里，但**被外部条件阻断**：DSH 网关间歇性拒绝同一个可用 key（返回
`Authentication Fails`），且 Go 的 `log.Printf` 未出现在重定向的 stderr 里
（无法从应用日志确认那一行）。机制的验证由 14 个测试承担，其中集成层测试
（`applyLevelZeroPruning` / `needsLevelOneCompaction`）直接覆盖 chat.go 的调用点。
### P46 · Code Mode（GAP_PLAN B1，2026-11-12）

**问题**：模型做批量任务（「把 10 个文件的旧 API 换成新的」）需要 N 轮工具调用，
每轮一次请求 + 一次流式往返。Code Mode 让模型**写一段 JS**，一次跑完。

**实现**：
- **引擎**：goja（纯 Go JS 引擎，无 CGO）。代价：exe 从 27.2 MB → **36.7 MB**（+9.5 MB）
  ——这是引入「任意 JS」的固定成本，如实记录。
- **沙箱边界**：只注入 `tools.call` / `tools.callAll` / `tools.list` / `console`；
  **不注入** fs / net / process / require / 宿主全局。
  脚本拿不到任何「绕过工具层直接动文件系统」的能力——所有副作用仍走
  既有的权限门禁、快照、mutation queue、输出上限。
- **双执行器**（DSH 的 PTC / native 可切换）：原生 = 现有「一次一个 tool_call」；
  PTC = 本特性。两者**共用同一套工具实现**（`executeToolCtx`）——
  这是「换执行器不换安全模型」的关键。
- **并行**：`tools.callAll([...])` 在 **Go 侧并发**（而非 JS 侧异步）。
  理由：尊重既有的每文件串行队列；JS 侧异步需要在 Go 函数里创建/解析 Promise，
  复杂度高且收益相同。结果按输入顺序返回（并发但有序）。
- 防护栏：超时 60s（goja `Interrupt` + ctx deadline 取更早者）、
  调用次数上限 200、栈深度上限 200、输出上限 200KB、console.log 捕获上限 500 条。

**三个实测踩出来的细节**：
1. **顶层 `return` 是语法错误**：goja 的 `RunString` 求值的是「程序」而非函数体，
   直接写 `return "x"` 报 `Illegal return statement`。
   修法：用 IIFE 包裹 `(function(){...})()`——顺带让脚本顶层的 const/let
   作用域不外泄，正合沙箱语义。
2. **超时会被外层 ctx 覆盖**：`execCodeMode` 里 `context.WithTimeout(env.ctx, 60s)`
   会**忽略** env.ctx 上更早的 deadline。实测超时测试跑了 60s 而非 1.5s。
   修法：先取 `min(现有 deadline, 默认 60s)`。
3. **工具错误作为「值」返回**（而非抛出 JS 异常）：与原生工具循环的行为一致——
   模型需要看到错误文本继续推理/改脚本，而不是整段脚本失败。

**测试**（14 个）：return/console.log 回退/表达式、JSON 内建、`tools.call` 真读文件、
`tools.list`、工具错误作为值、**沙箱封闭性**（require/process/import 均不可用）、
脚本异常上报、空脚本、围栏剥离、缺参、调用上限、超时中断、
`callAll` 端到端（并行读 4 文件算长度，断言 14）。

**实机验证**：模型写脚本用 `tools.callAll` 并行读 4 个文件并返回 JSON，
**一次调用完成**（原本需 4 轮）。
模型报告的文件长度全是 1（实际 14）——**是模型脚本算错了，不是实现问题**：
补了 `TestCodeModeCallAllEndToEnd` 复刻同场景，长度正确。
这次实机暴露的不是 bug，而是「模型在 Code Mode 里也会写错代码」——
与原生工具调用里模型会传错参数是同一类事。
### P47 · 后台子代理 subagent（GAP_PLAN B2a，2026-11-12）

**问题**：项目已有「多会话并行」与 worktree 隔离，但不能从**一个会话内部**派生后台子任务。
这是「多会话并行」到「真并行 agent」的最后一步。

**实现**：`subagent = 一个真实会话`（复用压缩/undo/权限/worktree/RunRegistry 全部基础设施），
外加 `sessions.parent_session_id`（schema v13）。工具 `spawn_agent` / `agent_status` / `agent_result`
条件准入（设置默认关），`SpawnSubagent` 立即返回 childID，后台 goroutine 跑 `streamChat`。
单层约束由 `streamChat` 读 DB 的 `parent_session_id` 实现——子会话不发 subagent 三件套，
**重启后仍生效**。父会话侧通知走新事件 `subagent:settled`（18 个事件）。

**四个实测踩出来的坑**（都属于「不踩就不知道」级别）：

1. **后端不落库 assistant 消息**：`streamChat` 只 `Emit("chat:delta", …)`，
   assistant 消息由前端 `finalizeStream` 持久化（项目既有分工）。子代理**没有前端**，
   所以子会话里只有 user 消息、结果恒为空。修法：子代理自己订阅 `chat:delta`，
   把增量收下来并补落库。对照 `regression_test.go:93` 的既有注释才定位到根因。
2. **Wails `Event.Emit` 是异步分发**：`streamChat` 返回后最后一帧 delta 可能还在途中。
   第一版「直接读累积值」→ 同一测试连跑两次，一次有结果一次为空；
   第二版把「排空直到安静」写成外层 `defer` → 在 `SpawnSubagent` 返回时立即执行，
   那时子代理还没开始跑，排空的是空气，**从偶发失败变成必失败**。
   正解：退订与排空都放在 goroutine 内、`streamChat` 返回**之后**，用 channel 收集 +
   120ms 静默窗口（上限 3s）。`-count=8` 全绿。
3. **`getSubagent` 返回指针 = 数据竞争**：注册表里存指针，`setSubagentState` 在锁内
   通过指针原地改字段，读方在锁外读 `st.State` 就构成竞争。`go test -race` 明确捕获
   （`TestSubagentEndToEnd` / `TestSubagentFailurePath`）。修法：返回 `subagentState`
   **值副本**（全标量字段），读方拿到一致快照；`SubagentResult` 也改成单次快照构造，
   去掉二次查询的 TOCTOU。
4. **单层约束不能只靠「基础工具集里没有 spawn」这种同义反复**：工具集在
   `streamChat` 里由**全局 settings** 构造，子代理跑同一个 `streamChat` → 照样能拿到
   `spawn_agent`。改成读 DB 父子关系判定，并写测试用 mock 网关**截获请求体的 tools 字段**
   验证：父会话含 `spawn_agent`、子会话不含但仍含 `read` 等普通工具。

**配额**（GAP_PLAN B2 风险项）：每父会话同时最多 2 个运行中，超限在建会话之前拒绝（避免孤儿会话）；TestSpawnSubagentCap 覆盖。

**回归测试**（13 个，`subagent_test.go`）：v12→v13 迁移、父子关系往返、
**导出/导入保真**（P36 教训的直接应用）、单层约束（真跑 streamChat 截获请求体）、
端到端（mock SSE：spawn → running → done + 结果文本 + assistant 落库）、
失败路径、取消、未知 ID、空任务、工具参数校验、列举、`subagent:settled` 事件、配额。

**顺带修掉的既有问题**：4 个旧迁移测试把最终版本号硬编码成 12
（`WHERE version=12` / `if ver != 12`），schema 升到 v13 后全挂。
改成用 `currentSchemaVersion`，未来再升版本不会再重演。

**设计偏离（如实记录）**：GAP_PLAN 写 `agent_result` 「阻塞至 settle，带超时」，
实现为**非阻塞轮询**。理由：对话流式可中断，阻塞式 API 会让「取结果」变成不可取消操作；
轮询 + 状态可见更安全。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` / bindings（122 Methods /
70 Models / 18 Events）/ `tsc --noEmit` / vitest 46 / vite build / `go build` 全过。
### P48 · Agent 团队 agent teams（GAP_PLAN B2b，2026-11-12）

**问题**：B2a 是「一父一子」，但 DSH 的 `experimental-agent-team` 是
**多个子代理共享一个目标**的协作团队。这是 B2 剩下的半块。

**实现**：团队 = 调度器 + N 个**真实子会话**，**零 schema 变更**。
B2a 已确立「运行时状态在内存、会话本体在 DB」；团队是运行时调度概念，
重启后「某团队正在跑」没有意义，而成员本体（会话 + `parent_session_id`）在 DB 里。
因此沿用 B2a 的注册表 + 终态钩子，不新增表 —— 也就不必再为导出/导入保真打补丁
（P36 的教训：每加一张表，都要同步 export/import，漏一次就静默丢数据）。

工具 `team_create(goal, tasks[])` / `team_status` / `team_results` / `team_cancel`
条件准入（设置默认关）。`TeamPanel` + `team:settled`（19 个事件）。

**四个设计决策（都写进代码注释）**：

1. **不新增 schema**：先写了 v14 的 `teams`/`team_members` 表，随后**主动回退** ——
   发现它既破坏 export/import 契约、又与 B2a 的「运行时状态在内存」重复。
   回退时踩到一个真 bug：替换迁移块时把 `if current < 13` 整段吞掉了，
   **全量 `go test` 抓到 `TestSchemaMigrationV12ToV13` 失败**。已恢复。
2. **自己限流，不依赖 RunRegistry 排队**：全局上限是 3，若把 8 个成员一起丢进去，
   多余 5 个会在 `slots` 通道排队 —— 排队期间它们已登记为 running，
   且先到先服务让团队失去顺序控制。改为团队内同时最多 2 个，
   200ms 轮询放行下一个；终态钩子只负责「全员 settle 时尝试汇总」。
   刻意不把调度放进钩子：钩子在 `finalizeSubagent` 里锁外调用，
   与 `CreateTeam` 的注册顺序交错会出现「成员还没注册完就触发调度」。
3. **汇总确定性**：结果按任务 Seq 排序，与完成先后无关。
   测试让第 1 个请求睡 300ms（完成顺序反转），断言 Seq 0 仍是「A」。
   不做 agent 间消息传递/共享黑板：每个成员独立，汇总由调度器做，
   避免 N² 上下文与互相等待（与 DSH 更深协作语义的边界）。
4. **终态 first-wins**：取消与 goroutine 失败路径会竞争 —— 取消是同步的，
   失败要等 `streamChat` 返回 + 排空 delta（≥120ms）才写状态。
   原 `finalizeSubagent` 允许覆盖，最终状态取决于谁跑得慢（必 flake）。
   改为「只有非终态才改写 + 锁内取快照」，取消稳定胜出，
   且多个成员的终态钩子同时到达时 `finishTeam` 也只汇总一次。

**通知收敛（bounded output）**：8 个成员逐个发 `subagent:settled` = 8 条 UI 噪音。
给 `subagentState` 加 `Notify` 字段，团队成员置 false，由 `team:settled`
统一通知；事件载荷只带计数与终态，明细走 `team_results`。
这是 `agent-experience` 技能里「prefer bounded outputs」的直接应用。

**单层约束的复用**：团队成员是子代理（`parent_session_id` 非空），
自动继承 B2a 在 `streamChat` 里读 DB 的判定 —— 看不到 `spawn_agent` / `team_create`。
测试用 `UseTools=true` + mock 网关截获请求体的 `tools` 字段验证，
并先断言请求体**确实含** `tools`（否则「不含 team_create」是空洞断言）。

**中途失败不留 pending 泄漏**：`CreateTeam` 逐个建成员，若第 k 个失败，
前 k-1 个会永远卡在 `pending`。加 `failCreated` 把它们全部 `finalizeSubagent`
成 failed（钩子此时还没注册，不会误触发团队汇总），并有回归测试。

**测试**（13 个，`team_test.go`）：参数解析（含 `[]map` 与字符串退化形式）、
共享目标注入、端到端（3 成员 mock SSE → 全部 settle → 汇总 + 父子关系在 DB）、
汇总确定性、部分失败 → `partial`、取消（first-wins 不被后续 failed 覆盖）、
单层约束、成员上限 + 中途失败清理、first-wins 单测、`team:settled` 事件、
工具参数校验、bounded output（不回显任务全文）。
团队测试另跑 `-count=5 -race` 全绿。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` /
bindings（127 Methods / 72 Models / 19 Events）/ `tsc --noEmit` /
vitest 46 / vite build / `go build` 全过。
### P49 · 项目级 config.jsonc（GAP_PLAN B3，2026-11-12）

**问题**：项目级只有目录式资源（AGENTS.md/prompts/skills/permissions），
没有统一的配置文件表达「本项目用什么模型/哪些指引文件/工具上限」——
每个项目都要手动改全局设置。

**实现**：`<工作区>/.deepseek-desktop/config.jsonc`，`Settings` 的**白名单子集**。
合并顺序：default ← global ← project ← request-override（与 OpenCode 四级一致）。
需项目信任才生效；每轮重读（热重载不做，P3-3 验证过的取舍）。

**三个实测抓出来的问题**：

1. **合并顺序第一版是错的**：`wrapProjectSettings(scoped)` 把项目层包在
   scoped override **外面**——「请求级覆盖」反而被仓库配置文件覆盖。
   测试 `TestProjectConfigUnderScopedOverride` 抓到；修正为 scoped 存在时
   把项目层插到 scoped 的 **base 之内**（`scoped(project(global))`）。
2. **P32 缺陷在包装层复发**：`resolveChatEndpointFor` 用
   `provider.(*scopedSettings)` 硬断言识别「请求显式指定了 baseURL」，
   包装后断言失败 → `ScopedBaseURL` 丢失 → 网关探测会覆盖用户的临时地址。
   改为 `scopedBaseURLMarker` 接口 + `projectSettingsProvider` 透传，
   `TestScopedBaseURLMarkerSurvivesProjectWrapper` 回归。
   **教训**：对 provider 链做类型断言，等于假设链的形状不变——每加一层包装都要复审。
3. **`filepath.IsAbs("/abs")` 在 Windows 返回 false**（无盘符）：
   instructionGlobs 的绝对路径检查必须补 `strings.HasPrefix(g, "/")`，
   否则 `/abs/path` 形态的逃逸静默通过。

**白名单为什么是独立结构体**：`projectConfig` 刻意不复用 `Settings`——
「从 Settings 里挑字段」意味着未来新增敏感字段（如新的凭据字段）会**默认**
进入项目可覆盖范围，类型系统帮不上忙。独立结构体 + 测试逐一断言
apiKey/baseURL/useGateway/mcpServers/sandboxAcl/persistentShell/useTools
不可被覆盖，把白名单变成显式维护的硬边界。

**JSONC 剥注释用手写状态机而非正则**：URL（`http://`）与正则转义出现在
字符串里必须保留；未闭合块注释吞到文件尾；注释内的换行保留使 JSON 解析
错误的行号不漂移。

**测试**（11 个，`projectconfig_test.go`）：注释剥除（6 断言 + 行号）、
解析与钳制（含 `..`/绝对路径拒绝）、浅合并无副作用、信任门槛（未信任忽略/信任生效）、
解析失败降级、文件不存在、白名单硬边界（8 个敏感字段逐一）、
合并顺序（override 赢项目 + 无 override 时项目生效）、P32 回归、
端到端（真实 streamChat，mock 网关截获请求体验证 `model` 字段用了项目值）。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` / bindings
（127 Methods / 72 Models / 19 Events）/ `tsc --noEmit` / vitest 46 /
vite build / `go build` 全过。`$schema` 随前端分发
（`schemas/project-config.schema.jsonc`），编辑器可获得补全。
### P50 · 定时任务 schedule（GAP_PLAN B4，2026-11-12）

**问题**：DSH 有 `dsh-schedule`（cron 式调度，模型可创建）。B2a/B2b 解决了「现在并行」，
B4 解决「人不在时也跑」——定时检查构建、周期巡检这类需求。

**实现**：`scheduled_jobs` 表（schema v15）+ `Scheduler` tick 循环（1s 精度）。
三种触发：once / daily / interval——**cron 刻意不做**（攻击面与测试面，够用为先）。
到点 = prompt 落库为 owner 会话的用户消息 + 跑一轮 streamChat（复用权限/压缩/快照/usage
全部基础设施），结果就是普通会话历史。工具 `schedule_create/list/cancel/resume/delete`
条件准入（`jobEnabled` 默认关）。

**状态归属判别式的第三次应用**：§P34 的判别式「状态属于运行时还是持久态」
现在是本项目最有效的设计工具——
- todos 表（P38）：清单是持久态 → DB（schema v11）
- subagent/team（P47/P48）：「运行中」是运行时概念，重启无意义 → 内存注册表
- **定时任务（本项）：作业的全部意义就是「人不在时也跑」→ 必须回 DB（schema v15）**
同一个判别式得出相反的存储选择，说明它判的是「归属」而非「存储方式」。

**三个实测抓出的问题**：

1. **time.Duration（纳秒）对毫秒时间戳**：补跑窗口比较写成
   `now-RunAtMs > int64(maxCatchUpWindow)`——`24*time.Hour` 是 8.64×10¹⁴（纳秒），
   毫秒差值永远小于它 → 过期作业永远不停用。加 debug 日志才发现
   （`now-RunAt=108000001 ms, window=86400000000000 ms`）。修为 `.Milliseconds()`。
2. **Scheduler.Stop 未启动路径双重解锁**：`if !started { Unlock; close; Unlock }`
   —— `sync: unlock of unlocked mutex` panic。删掉多余的 Unlock。
3. **max_runs 检查放错位置**：第一版在 tick 的「到点检查」里查——interval 作业
   触发后 next_run 在一分钟后，「用完即停」要等一整轮才生效。移到 fire 内
   （MarkJobRan 之后立即查 RunCount+1 >= MaxRuns）。测试 `TestSchedulerMaxRuns`
   先暴露现象（触发 1 次后 3s 内不停用）再驱动修复。

**先写 DB 再异步执行（at-most-once）**：fire 先 MarkJobRan（推进 last_run/next_run/
run_count）再 `go runJob`。若执行崩溃，作业不会立即重复触发——宁可少跑不重跑
（与 at-least-once 的取舍：定时巡检少跑一次无害，重跑可能重复改动文件）。

**测试**（11 个，`scheduler_test.go`）：参数校验、nextRun 计算（跨天/缺省/钳制）、
持久化往返、会话删除级联、端到端（真实 tick 触发 + owner 会话收到 prompt +
assistant 结果落库）、max_runs 用完即停且停后不再触发、过期窗口（30h 前的 once 停用）、
**重启后作业仍在**（关 store 重开同一 home）、工具校验与 bounded output、Stop 幂等。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` / bindings
（140 Methods / 73 Models / 19 Events）/ `tsc --noEmit` / vitest 46 /
vite build / `go build` 全过。
### P51 · 外部插件 stdio JSONL（GAP_PLAN C2，2026-11-12）

**问题**：P5-1 的六类钩子只能 Go 编译期注册——用户/第三方无法在不改源码、不重编译
的情况下扩展 agent 行为（审计工具调用、改写提示、注入组织规范）。OpenCode 用
进程内 TS（jiti）；Pi 明确不做插件。

**实现**：插件 = 用户显式配置的**本机可执行文件**，长驻子进程，**单行 JSON**
请求/响应（不是 JSON-RPC——插件作者不必实现 RPC 栈；与 MCP 的分工：
MCP 暴露**能力**（工具/资源），插件暴露**干预点**（事件 + 可改写））。
`dispatchHook` 在内部钩子之后调用插件；插件 Block 覆盖一切（安全闸门最后说话），
rewrite 仅在内部未改写时采纳；失败降级为放行（degrade-not-block）；
单次 5s 超时；连续 5 次失败自动停用。

**安全模型**：项目级不可配置（P49 的 config.jsonc 白名单里刻意没有它——
clone 仓库 ≠ 执行任意代码）；与 MCP 同级信任（用户显式配置本机程序）。

**测试抓出的三个产品缺陷**（全链路真实子进程测试的回报）：

1. **start() 的 TOCTOU**：原实现「持锁检查 cmd==nil → 解锁 → 启动 → 再持锁登记」
   ——8 个并发 dispatch 时各自看到 nil、生成 8 个进程，只有最新的 stdin/stdout
   被登记，其余成**孤儿**：永不退出、Shutdown 杀不到、exe 句柄不释放
   （Windows TempDir 清理报 Access is denied 就是它的症状）。
   `TestExternalPluginSerialDispatch` 抓到。修法：整个启动过程持锁——
   exec.Start 耗时是一次性的，串行换来「进程唯一性」这一不变量。
2. **外部插件被内部钩子的空注册表挡死**：`dispatchHook` 开头的
   `!c.hooks.Enabled(name)` 提前返回——没注册任何内部钩子的用户，
   外部插件**永远不会被调用**（配置了也静默无效）。修法：插件的分发
   独立于内部钩子的注册状态。
3. **Windows 进程句柄异步释放**：kill 后立刻删 exe 目录报 Access is denied
   （延迟可达秒级）。产品侧：Shutdown 等待 `cmd.Wait()` + 缓冲；
   测试侧：`t.TempDir()` 的清理时序不可控 → 改用 `os.MkdirTemp` 独立目录
   + 显式重试删除。

**顺带的取舍**：并发 dispatch 用 `writeMu` 串行化（单行协议按行配对天然成立，
串行避免行交错）——插件是观察/干预点，不是高吞吐通道，串行足够。

**测试**（10 个，`externalplugin_test.go`）：协议解析（空行/block/rewrite/坏 JSON）、
真实子进程端到端（Go 编译的 mock 插件：block、rewrite、Events 过滤）、超时降级
（挂住 30s 的插件 5s 放行）、自动停用（连续 5 次坏 JSON）、配置生命周期
（同配置沿用实例 / 命令变更重建 / 禁用移除 / Shutdown 幂等）、分发语义
（插件 Block 传导、内部 Block 优先、rewrite 采纳）、settings 往返、绑定校验、
8 goroutine 并发 dispatch 不交错。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` / bindings
（142 Methods / 74 Models / 19 Events）/ `tsc --noEmit` / vitest 46 /
vite build / `go build` 全过。

**C1 暂缓 + C3 不做的决策记录**：C1（远程 MCP）自标「依赖真实远程 server 验证」，
OAuth 还需要浏览器回调 loop——无法闭环验证的功能不做（与 C3 同一逻辑）。
C2 用 Go 编译的 mock 插件即可全链路自测，所以先做 C2。C1 待有真实远程 server
再启动；C3 维持「明确不做」。
### P52 · 远程 MCP：Streamable HTTP + OAuth PKCE（GAP_PLAN C1，2026-11-13）

**问题**：P5-2 只做 stdio——MCP 生态里大部分高价值 server（GitHub、Linear、
Sentry 托管服务）是远程 HTTP + OAuth。GAP_PLAN C1 标注「依赖外部验证环境」，
上一轮（P51）据此暂缓。

**破局**：mock 远程 server 与 mock OAuth AS 全部用 httptest 实现即可验证**客户端侧
全部行为**——这是本项目已验证过三次的模式（B2a mock SSE 网关、C2 mock 插件、
本次 mock AS+server）：**外部依赖用协议对等物替代，验证客户端侧行为**。
「暂缓」的前提消失，C1 启动。

**三层实现**：

1. **传输**（`mcphttp.go`）：Streamable HTTP（MCP 2025-03-26 规范）。
   POST + `Mcp-Session-Id`；响应两种形态（application/json 单响应 /
   text/event-stream 帧序列——取第一个带 result/error 的 data 帧）；
   通知 = 202 Accepted；404 = 会话过期 → **重置 + 重新 initialize 重试**；
   401 → 自动 refresh 一次，仍失败明确报错（不无限重试——授权需要人）。
   与 stdio 的分工在 registry 层：`MCPServerConfig.URL` 非空即 HTTP，
   `ToolDefinitions`/`Tools` 合并两种服务器的清单（限定名不分传输）。
2. **OAuth**（`mcpoauth.go`）：Authorization Code + PKCE S256（公开客户端必用）+
   随机 state + 127.0.0.1 随机端口回环回调（单次 code、10 分钟超时）+
   token 落盘（0600，路径穿越防护）+ refresh。client_id 显式配置（DCR 不做）。
3. **Resources/Prompts**（可选暴露）：逐项只读工具（各上限 32），
   refTable 把安全化后的工具名映射回 URI/模板名——**安全化不可逆，
   所以映射表在暴露时建立**。

**两个实测抓出的问题**：

1. **mock server 的会话登记键错误**：initialize 时把**请求自带的空会话头**
   登记为会话，而真正要登记的是**响应下发的新会话头**——首个 tools/list 永远 404。
   修 mock 的过程把 Streamable HTTP 的会话语义（服务端在 initialize 响应头里
   下发、后续请求必须原样回传）彻底吃透——这正是 mock 测试的价值：
   错在测试基建上，但理解沉淀到了协议本身。
2. **registry 的 ToolDefinitions 漏掉 HTTP 服务器**：byTool 里有
   remote 的 3 个工具，但工具清单为空——`ToolDefinitions`/`Tools` 只遍历
   stdio 表。加 `httpServers` 遍历 + `mcpHTTPClient.storeTools` 缓存。
   这个缺陷的形态与 P41 的「AGENTS.md 挂在 UseTools 下」同类：
   **能力进了注册表但没进暴露面**。

**另抓一个 PowerShell 陷阱（重复出现，记为团队惯例）**：单引号 here-string
里嵌 `'''` 会静默失败（replace 不生效且无报错）——`storeTools` 调用第一次
就没写进去，靠 defs=0 与 byTool=3 的对照才定位。**结论**：跨行 Go 代码
修改一律用 edit 工具，不用 PowerShell 字符串替换（与 §P39 的
「README 被 0 字节覆盖」同根源）。

**测试**（10 个，`mcphttp_test.go`）：JSON/SSE 解析（心跳+通知+响应混排）、
HTTP 传输端到端（initialize/会话头/tools/list/tools/call）、会话过期 404 重试、
OAuth 全链路（AS 校验 PKCE challenge + 回环回调回 code + verifier 换 token +
磁盘往返 + refresh）、401 自动刷新恰好一次、Resources/Prompts 暴露与
refTable 路由调用、registry 集成（限定名 + Resolve + Call 走 HTTP）、
sanitize 放行 URL 型、token 路径穿越防护、token 文件落盘。

**验收**：`go vet` / `go test ./...` / `go test -race ./...` / bindings
（142 Methods / 74 Models / 19 Events）/ `tsc --noEmit` / vitest 46 /
vite build / `go build` 全过。

**边界（如实记录）**：真实第三方托管 server（GitHub/Linear 等）的联调未做——
分页、乱序通知、重连风暴等真实服务边界行为只能联调发现，发现后再补。
**补充（同日）：真实第三方 server 联调（P52 边界项闭环）**——

联调对象：官方参考实现 `@modelcontextprotocol/server-everything`（streamableHttp 模式，
Anthropic 维护、官方 TypeScript SDK 构建）。探针 `TestLiveRemoteMCP` 默认 SKIP
（`go test ./...` 不受影响），由 `scripts/verify-remote-mcp.ps1` 起 server、注入
`MCP_LIVE_URL`、跑探针、回收进程。脚本须 UTF-8 带 BOM（§P39 的坑第三次出现）；
探活用 TCP 连接而非 HTTP 请求（JSON-RPC 错误体会绊倒 PS 5.1 的解析）。

**7 项全过**：真实会话 ID、13 个真实工具、echo 参数往返、7 资源 / 4 提示模板
暴露并调用成功、会话过期自动重初始化、重初始化后连续多轮稳定。

**抓到并修复的真实协议差异**：官方 TS SDK 对无效会话返回 **HTTP 400 +
JSON-RPC -32000**，不是规范推荐的 404——客户端只按 404 处理，真实联调立刻暴露。
修为 400/404 都按会话失效处理，`TestMCPHTTP400InvalidSession`（mock 复刻 SDK
形态）回归。**教训**：mock 写得再像也只能覆盖想象中的边界；「真实 SDK 与规范
文本的偏差」只能靠联调暴露——这一条验证了 P51 暂缓决策里「联调发现后再补」
的路径是有效的，也说明 mock 与联调是互补而非替代关系。

**联调后的状态**：C1 的「依赖外部验证环境」顾虑解除（官方测试 server 本地可起），
客户端侧协议实现与一个真实第三方 SDK 实现完成互操作验证。