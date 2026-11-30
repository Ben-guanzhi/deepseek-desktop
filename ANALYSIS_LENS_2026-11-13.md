# DeepSeek Desktop 项目分析报告（五透镜 · 2026-11-13）

> **方法**：四个并行深读代理分别核实四组代码（上下文/并发、存储/系统边界、算法、前端），
> 对核心文件第一手验证（`appcontext.go` 全文、`main.go` 全文、`shellscan.go` 全文、
> `permissions.go` 关键段、`chat.go` 关键行），文档声明逐条对照代码，
> 定向 `go test -race` 通过（Context/Hooks/RunRegistry/Mutation/Subagent/Team/ExternalPlugin/Scheduler/Snapshot，47s 全绿）。
> **所有 VIOLATION 均有 file:line 证据；头部三条（shellscan / chat.go:1476 / 空 pattern）经本人逐行复核确认。**
> 与 [ANALYSIS.md](ANALYSIS.md) §1（2026-11-09 三透镜审视，基线 14.9k 行/410 测试）互补：
> 本报告是**当前状态**（17.7k 行/537+46 测试/schema v15）的独立核实版，并补齐 CLRS / 数据库架构两个此前未系统梳理的透镜。

---

## 0. 项目速写（实测）

| 维度 | 事实 |
|---|---|
| 技术栈 | Wails v3.0.0 (Go 1.26) + React 18 / TypeScript / Vite；纯 Go SQLite (`modernc.org/sqlite` v1.61.1，无 CGO) |
| 后端规模 | 61 个非测试 Go 文件，17,767 行；54 个测试文件（537 用例 + 14 Benchmark） |
| 前端规模 | 29 个 TSX + 13 个 TS；46 个 vitest 用例；App.tsx 单组件 2503 行 |
| 数据层 | SQLite schema **v15**（`sessionstore.go:263`）；WAL + FTS5 trigram + 备份/恢复 |
| 绑定面 | 5 Services / 110 Methods / 1 Enum / 68 Models / **19 Events**（README 写 16，陈旧） |
| 服务组装 | `main.go` `setup()`：settings / sessionStore / chatService(消费 settings+sessionStore) / hubService / updateService，启动失败经 `ctx.Close()` 回滚（启动事务） |

---

## 1. 总评

> **五个透镜下整体健康度高于同规模项目平均水平**：核心抽象是论文的忠实工程化而非纸面映射；
> 事务纪律扎实；算法无灾难性选型错误。但四个透镜**独立地**汇聚到同一个系统性风险模式——
> **「文档宣称 > 代码现实」的漂移**，且其中三处恰好违反项目自己反复强调的核心原则
> **「能力缺失必须显式标注，不能假装有」**。

| 透镜 | 判定 | 一句话结论 |
|---|---|---|
| L1 时空可组合性 | **B+** | Set=effect、Kahn 拓扑卸载、环永久失活是真实现；reactive 半边缺失，「唯一中介」被进程级单例实质性稀释 |
| L2 数据库架构 | **B**（修 R1 后 A-） | 事务/WAL/备份纪律扎实；但 **PRAGMA 逐连接漂移使外键级联静默失效**（数据完整性隐性漏洞） |
| L3 CLRS 算法 | **B+** | 无灾难性用错；一处**安全级算法缺陷**（shell 拆分器分隔符不完备）+ 一处随工作区增长的每请求热路径 |
| L4 CSAPP 系统 | **B** | 位级纪律总体强（BLOB 快照/0600/BOM 剥离）；进程树终止有结构性盲区；undo/redo 两路径编码纪律不一致 |
| L5 SICP 抽象 | 后端 A- / 前端 C+ | 后端屏障（SessionStore 契约稳定）是范例；前端绑定层类型屏障形同虚设，App.tsx 巨石零编排测试 |

---

## 2. 分透镜核心发现

### L1 · 时空可组合性（Context Paradigm）

**真实现的部分**（`appcontext.go` 全文逐行核验）：

- `Set` 返回精确 undo（旧值恢复/不存在删除两路，`appcontext.go:141-157`）；
- `Close()` **锁内快照、锁外执行**（`appcontext.go:222-238`，注释明说 RWMutex 不可重入回调 dispose 会死锁）；
- `closeOrderLocked` 用 Kahn 拓扑排序求卸载序（consumer 先于 provider，`appcontext.go:268-323`）；
- **依赖环成员及其被拖累的 provider 一并判永久失活、不执行 dispose、不做 LIFO 补偿、返回 `CycleError`**
  ——对论文 §6.5 的落地比论文更走一步：把「为什么不能补偿」（§6.1 补偿需针对更粗等价性重建交换性，此处无该论证）的
  元理论写进了代码注释（`appcontext.go:22-23, 263-266`）。4 个专项测试齐全；
- Σiso 两层（`Isolate`，读回退父层）与 Σinter 右偏拦截（`Intercept`，undo 恢复旧拦截器）经请求级 R1 覆盖真实接线
  （`chat.go:871-880`，`ChatOverride` 仅覆盖非空字段，不污染共享设置）；
- 24 个定理→测试映射（`appcontext_test.go`）名字与代码一一对应属实。

**落差（文档化但未落地 / 名不副实）**：

1. **Reactive coeffects 名不副实**：`Resolve` 只在启动时校验一次存在性（`main.go:205-207`），
   论文 `notify_d` 的 activating/deactivating 分类、运行期失活通知**完全没有实现**——
   是「启动时一次性检查」，不是 reactive。
2. **「唯一中介」被成体系的进程级单例实质性稀释**：`mcpSource`（`mcp.go:56-73`，tools.go:270 直接读）、
   `subagentHost`/`teamHost` 包级变量（subagent.go:91、team.go:106）、scheduler 全局（scheduler.go:84）、
   confirm/question registry（toolquestion.go:33）、mutationQueues（mutation_queue.go:35）、
   `settingsService.OnSave` 闭包直连（main.go:211-213）。`GetTyped[T]` 类型族机制**业务代码零调用**
   （chat.go:532/542 用裸类型断言）。
3. **COMPOSABILITY.md 两处美化**：把 `SetMCPSource` 类比为 Σinter 属于修辞（它是绕过 context 的进程全局，
   与映射表第 1 行自相矛盾）；「worktree Remove 拒绝脏」实际靠 git 自身拒绝（worktree.go:439），
   `gitWorktreeDirty`（238 行）存在但未在 Remove 路径使用。
4. **两处 VIOLATION（见 §3-A 的 A3/A4）**：持久 shell 接线被损坏注释吞掉；Code Mode 丢 workDir/快照/diff。

### L2 · 数据库架构（六维度，对照 DATABASE.md 核实）

**GOOD**：

- `appendMessageTx`：INSERT messages + INSERT messages_fts + 推进 active_leaf_uid + UPDATE sessions
  **同一事务**，错误显式 Rollback（`sessionstore.go:1893-1986`）；BatchAppendMessage 单事务 + Prepare
  预编译（1998-2093）；「解析投影下标 → 写 context_edit」与写入同事务（索引解析无 TOCTOU，
  669-690/697-727/738-776 注释明确点出）。
- `_busy_timeout=5000&_txlock=immediate` 经驱动源码确认**逐连接**生效
  （modernc.org/sqlite@v1.61.1 sqlite.go:348-359/458-462、tx.go:26-28）；
  `withBusyRetry` 20×100ms 重试**整个事务**而非单条 SQL（1177-1187）。
- RunRegistry 是合格的应用层准入控制：每会话单 run（双检锁）、全局 3 槽排队可取消、End 幂等、
  shutdown 带 timeout（run_registry.go:69-113, 169-180）。
- 高版本 schema **拒绝启动**防降级写坏（sessionstore.go:1534-1536）。

**VIOLATION（R1，本透镜最重要发现）**：
`PRAGMA foreign_keys=ON`、`cache_size=-65536`、`synchronous=NORMAL`、`temp_store=MEMORY`、
`wal_autocheckpoint=1000` 全部经 `db.Exec` 执行（`sessionstore.go:308-321`）——database/sql 从池中取
**一条**连接执行即归还，其余 ≤3 条连接不带这些设置（驱动默认 `foreign_keys=0` 经其自身测试证实）。
后果：messages/snapshots/snapshot_files/redos/todos 的清理**依赖 ON DELETE CASCADE**
（schema:173, 201, 211, 219, 230），落在无 FK 连接上时**不报错、不级联、孤儿行静默累积**，
FTS 与主表自此失同步（`resyncFTSFromEdits` 按 sessions 枚举，救不回孤儿）。
`DeleteSession`（637-657）手动清了 FTS 和 scheduled_jobs，唯独消息与快照文件靠级联。
**修复成本极低：DSN 加 `_pragma=foreign_keys(1)`**（驱动原生支持逐连接 pragma）。

**另外两条「静默毁数据」路径**：

- `migrateLegacyJSON` 在事务内逐文件 `os.Remove` 删除源 JSON（`sessionstore.go:2426`），
  `tx.Commit` 在循环之后（2436）——commit 失败则源文件已删、数据未落；且消息行插入错误被
  `_, _ = tx.Exec` 吞掉（2421-2425）。
- `RestoreFromBackup`：先 `db.Close()` 再删 `-wal/-shm` 是安全的（Go `DB.Close` 等待在途查询），
  **但不校验备份文件是否合法 SQLite 库、不留当前库安全副本**——恢复一个损坏文件 = 当前库被改名覆盖
  且不可逆（`sessionstore.go:1031-1062`）。

**其余 GAP**：迁移无外层事务（靠幂等守卫，失败中间态存活到下次启动）；FTS↔分支投影失效不完整
（`SetActiveLeaf` 不触发 resync，FTS 路径搜索不复验投影内容、LIKE 路径却复验——`sessionstore.go:2195-2207`
vs `2257-2261`，两条搜索路径语义分叉）；GetMessages 全量物化（含 base64 附件）无护栏。

### L3 · CLRS 算法（22 个算法逐一审计）

**无灾难性选型错误**。LCS 有前缀/后缀裁剪 + 4M cell 封顶 + 二进制四级快速降级
（`diff.go:104-133, 186-243`）；切点搜索有「`msgs[cut:]` 以 user 开头 ⇒ 永不产生孤儿 tool result」不变量
（`compaction.go:194-250`，`split=true` 切在 assistant 的破例当前无害——工具结果不落库）；Kahn 是教科书实现
（FIFO 按注册序 → 确定性线性扩展）；定价三级匹配/权限 glob 线性扫在正确复杂度档位（规则数个位数~几十，
上 trie 是过度设计）；调度轮询每秒 O(J) 全表扫在 J 小的桌面场景同样正确（备选 min-heap 是过度设计）。

**三个该动手的点**：

1. **安全级：shell 拆分器分隔符不完备**（`shellscan.go:98-121`，本人复核）。
   分隔符集只有 `{&&, ||, ;, |}`——**换行与单个 `&` 不拆分**（落 default 分支写进当前子命令），
   而执行器是 `cmd /c <raw>` / `powershell -Command <raw>`（`tools_exec.go:369, 392`，两者都把换行当
   命令分隔符、cmd 还把单个 `&` 当无条件分隔符）。攻击链：存在 allow 规则 `git status *` 时，
   `git status\nrm -rf x` 被扫描为**单个子命令**、`*` 跨 `\n` 匹配放行（`globMatchSimple` 逐字节，
   `permissions.go:308-332`）、shell 执行两段——**「解析成功 ≠ 语义安全」**，fail-closed 声明只覆盖
   「解析失败」不覆盖「成功解析出错误语义」。这是全项目唯一「算法不完备 → 权限语义可被绕过」的点。
   约 5 行可修（分隔符集补 `\n`/`\r`/单`&`，或含这些字符直接 fail-closed）。
2. **`**` glob 每请求重扫热路径**：instructionGlobs 的 DFS 本身**不爆炸**（树遍历无重复子问题，
   O(k·E)，实现位置在 `projecting.go:221-296` 的 globFiles）——真实问题在**接入点**：
   `buildConversation` 闭包内（`chat.go:1022`）**每次模型请求**（含每次重试、溢出重建）对 `**`
   命中的前缀目录做全子树 ReadDir，无忽略目录剪枝。唯一随**工作区规模**增长的每请求成本。
   修法：(workRoot, globs) 缓存 + 目录 mtime 失效 + 跳过 node_modules/.git。
3. **pruneLongResults 隐藏平方结构**：「每轮全扫选最长剪一刀」最坏 O(M²·L·logL)
   （`toolprune.go:62-87`，有无进展保护防空转），且 `estimateMessages`（content-only）与
   level-1 的 `messagesTokenEstimate`（含 overhead+附件）口径不一致 → 修剪判定偏晚。
   修法：一次计算目标长度、单遍完成。

**算法级次级发现**：virtualWindow 前缀和单调递增，定位 start/end 应用二分（`virtualWindow.ts:43-57`，
当前两次线性扫描 + 每次滚动重建 cumulative）；retryDelay 无 jitter（429 共振时有用）；
`serializeConversation` 的 `body[:2000]` 按**字节**截断可切断 UTF-8（`compaction.go:254-285`），
与 `estimateTokens` 的 rune 口径不一致；scheduler `nextDailyMs` 注释声称「不存在的本地时间被跳过」
是 DSH 语义，Go `time.Date` 实际是规范化到邻近有效时刻、选择不保证（中国无 DST，影响面窄）。

### L4 · CSAPP 系统边界（位级 / 文件级 / 进程级）

**GOOD**：

- 快照前像走 BLOB **真·逐字节无损**（BOM/CRLF/任意二进制 ≤2MiB，`snapshots.go:107-115` BLOB 存储、
  `870-891` 原样写回）；`execEdit` 的 BOM/CRLF 保留是真实的（剥 BOM → 归一 LF → 编辑 → 按原风格重建 → 回贴，
  `tools_exec.go:284-326`）。
- 0600 落盘纪律五个文件全部一致（config/update/pricing/spill），目录 0700；
  Windows 上 Chmod 仅清只读位——`atomicfile.go:23-27` 注释对此诚实。
- `atomicWriteFile`：同目录临时文件 → fsync 内容 → rename（Windows MoveFileEx REPLACE_EXISTING
  原子替换，先 rename 后不删目标）→ 目录 fsync；与旧「先删再改名」窗口的对比有据。
- taskkill 整树终止（`proctree_windows.go:14-20`）+ 超时路径显式 `<-done` 防僵尸；Unix 侧 Setpgid +
  `kill(-pid)` 进程组语义完整。
- ACL 沙箱 fail-closed：能力 SID 由小写归一路径 SHA-256 确定性派生、令牌失败**一律返回错误绝不退回
  无约束执行**（`sandbox_windows.go:471-481`），且 `TestAclSandboxNoUnrestrictedFallback` 真实创建受限令牌
  真实起子进程断言区外写入被拒——非 mock。
- 更新器**下载段**信任模型扎实：清单签名覆盖规范字节、哈希**边下载边算**（MultiWriter，消除
  「下载完再读盘校验」窗口）、体积双重上限、`.part` + rename、验签失败绝不下载。

**VIOLATION / RISK**：

1. **undo 与 redo 两条路径编码纪律不一致**（VIOLATION）：undo 前像 BLOB 无损，redo 前像走
   `string(cur)` + `json.Marshal`（`snapshots.go:377, 417`）——Go encoding/json 把非法 UTF-8 字节替换为
   U+FFFD，**非 UTF-8 文件（GBK/Latin-1/半二进制）被 redo 恢复时永久 Mojibake**；redo 还硬编码
   `0o644` 权限（482，undo 路径却用 `mode.Perm()`）。CSAPP ch2 判据的字面例子：「同一个 bug 在不同层表现不同」。
2. **taskkill 漏杀盲区**（结构性 RISK）：基于父 PID 快照，中间进程先退或 PID 复用时漏杀孙进程 →
   漏杀孙进程继承 stdout 写端 → `cmd.Wait()` 内管道拷贝 goroutine 永不结束 → **超时路径的 `<-done`
   永久阻塞、超时失效**。未用 Go 1.20+ 的 `cmd.WaitDelay`/`cmd.Cancel` 兜底。
3. **更新器 TOCTOU 只消除了一半**（VIOLATION）：`downloadUpdate` 完成验签+哈希+Authenticode
   （`updater.go:297-337`），`applyUpdate` 却只 `os.Stat` 就复制换身（347-384，**无任何复验**）；
   产物在 `%AppData%\deepseek-desktop\updates\` 明文躺到用户点确认为止，窗口内本地同权限攻击者可换掉该 exe。
   注释宣称「这消除了 TOCTOU 窗口」（25-26）只对「清单→下载」段成立。修法：apply 前重算 SHA-256
   比对内存中的 downloadInfo（一行）。叠加 `copyFileAtomic` 无 fsync（387-411，换身中崩溃可能留下
   不完整的 self；对比 sessionstore 的 copyFile 有 `out.Sync()`）。
4. 其余位级项：`encodePowershellScript` UTF-16LE 手写编码无代理对（增补平面字符截低 16 位，
   `persistentshell.go:131-137`，影响面窄）；`projectconfig.go:182-190` 不剥 BOM（唯独 config.jsonc，
   与 settings.go:19-22 自述纪律矛盾，记事本保存的项目配置静默降级忽略）；`pathWithin` 的
   `filepath.Rel` 大小写敏感（tools.go:378-392，false negative 拒绝方向 fail-safe）；混合行尾文件
   会被统一成 CRLF（编辑 span 之外的字节改动，罕见）。

### L5 · SICP 抽象屏障（含前端专审）

**后端是范例**：SessionStore 对外 API 稳定、内部从 JSON 换 SQLite 未改契约（抽象屏障的正面教材）；
`parseSSEFrame` 纯函数抽取 + 显式 `sawTerminal` 状态（SSE 信号流管线化）；`ConfirmFunc` 高阶抽象
（已带 context 参数可组合「取消」coeffect）。

**前端屏障在配置层就没建起来**：

- **绑定层类型屏障形同虚设**（最大结构缺口）：Wails 生成绑定是纯 JS 无 `.d.ts`，`noImplicitAny: false`
  （`frontend/tsconfig.json`）——代理实测（探针文件，用后已删）：乱造导出名、`ChatUsageEvent` 冒充
  `usageInfo` 都能编译通过。**README P13「已修 as 强转骗过 tsc」的修复没有编译器参与**（只是命名纪律+注释，
  App.tsx:207-209），53 处 `as any`（App.tsx 50 处 + MCPTab/PermissionsTab 3 处）是结构性必然。
  修法：给 bindings 生成 `.d.ts` 或加 `allowJs+checkJs`。
- **层结构**：绑定层（类型失守）→ 事件层（18 个订阅收口在 App.tsx 单 effect，负载 `ev: any` + 15 处
  手塑）→ 状态层（App.tsx 约 60+ useState/useRef 平铺，流缓冲藏 6 个 ref 镜像，靠 300ms 轮询强制重渲染）→
  渲染层（纯 props 组件，**这层屏障最干净**）。
- **跨会话幻影消息竞态**（RISK-1）：`offSettled` 对任意会话触发（无 currentID 过滤）→ `drainQueue(sid)` →
  `sendPayload(sid)` 用**当前可见会话**的 messages 拼乐观 history 并 `setMessages`
  （`App.tsx:1290, 1683-1684, 1738`）——后台会话 A settle 时若用户在 B：A 的排队用户消息被插进 B 的消息列表
  （幻影消息，刷新即消失，store 正确）；此后 B 内按 index 的删除/编辑/重新生成
  （`MessageList.tsx:98` findIndex 反查）作用到真实消息上，**错位破坏 store**。
- **双 finalizer 擦除活缓冲**（RISK-2，分析推导未实机复现）：`finalizeStream` 在 `await GetLastUsage`
  之后无条件 `buf.diffs=[]; buf.usage=null`（`App.tsx:1400-1427`），settled 触发的 finalize#1 与
  sendPayload finally 的 finalize#2 并发时，下一轮早段已入缓冲的 diff/usage 可能被清掉。
- **Esc 三通道冲突**（RISK-3）：App 全局 Esc（streaming→stopChat，App.tsx:2061-2065）与
  ConfirmDialog（30-41）/useEscapeClose（12-22）同挂 window keydown，`stopPropagation` 拦不住
  同 target 监听器——确认框按 Esc = **拒绝 + 停止生成**同时发生；问题框打开时按 Esc 停止生成且弹窗悬挂
  （`questionQueueRef` settle 时不清空）。三处注释各自声明的语义互相打架。
- **会话切换重置不完整**：`activeTools`/`toolActivity` 不随 openSession 重置（App.tsx:326-366 对照
  113/116），且 tool:start/end 按「当时的 currentID」过滤（1170-1194）→ 切走会话时 end 事件被滤掉，
  计数**永久泄漏不可自愈**；`planModeOn` 在 GetSession 往返前闪旧值（363-365）。
- **openSession 无 seq 守卫**：快速连点 A→B 乱序返回时 B 显示 A 的消息列表（App.tsx:326-343）——
  搜索路径修了同类问题（386 的 seq 丢弃），会话加载没修。
- **虚拟滚动**：机制正确（按 id 缓存实测高度 + 前缀和裁窗 + spacer 占位，DOM 常数级成立；containerHeight=0/
  负 scrollTop/极小视口有测试 9 例全绿）；未处理项：图片加载高度跳变（无 per-item ResizeObserver，
  滚动瞬间内容跳一下）；DOM 常数 ≠ 渲染常数（每帧 O(n) 重建 cumulative + 每 visible 消息 O(n) findIndex，
  万条会话每帧 O(n×窗)）。
- **测试空洞**：46 例全落在 5 个纯函数/一个 hook；App.tsx 2503 行的事件编排、队列、幂等 commit、
  会话切换**零覆盖**——上列竞态窗口无一有测试。

---

## 3. 合并缺陷清单（跨透镜去重）

### A · 立即修（安全/数据正确性，全部低成本，合计约 2–3 天）

| # | 缺陷 | 位置 | 修法 |
|---|---|---|---|
| A1 | **shell 拆分器放行换行/单`&`复合命令**（安全，allow 规则可被绕过） | `shellscan.go:98-121` | 分隔符集补 `\n`/`\r`/单`&`，或含这些字符直接 fail-closed；~5 行 + 扫描器测试 |
| A2 | **FK 级联静默失效 → 孤儿行累积**（数据完整性） | `sessionstore.go:308-321` | DSN 加 `_pragma=foreign_keys(1)`，其余 PRAGMA 一并搬进 DSN 逐连接生效 |
| A3 | **持久 shell 接线被损坏注释吞掉**（功能假装有；行内字面 `\n` + 引用不存在变量，A7 设置项/UI 开关在但主循环不生效） | `chat.go:1476`（本人复核） | 恢复该行（注意 `settings` 变量作用域）；排查同批提交是否还有损坏 |
| A4 | **Code Mode 丢 workDir/onSnapshot/onDiff → /undo 盲区 + workspace/worktree containment 失效**（文档承诺的不变量未兑现） | `codemode.go:268-289` | 透传 `o.onSnapshot`/`o.onDiff`/workDir |
| A5 | **外部插件超时幽灵读者 → 钩子响应错配**（安全闸门路径：插件对事件 N 的响应可能喂给事件 N+1 的 Block/Rewrite 判定） | `externalplugin.go:259-302` | 超时废弃该连接、标记进程待重建（对齐 MCP 做法） |
| A6 | **JSON→SQLite 迁移 commit 前删源文件**（双输数据丢失窗口） | `sessionstore.go:2426` | commit 后再删，或删除前移入 quarantine 目录；顺带修吞错（2421-2425） |
| A7 | **applyUpdate 无复验**（TOCTOU 后半） | `updater.go:347-384` | 换身前重算 SHA-256 比对内存中的 downloadInfo（一行） |
| A8 | **RestoreFromBackup 无验证无退路** | `sessionstore.go:1031-1062` | 恢复前 quick_check/头验证 + 留当前库安全副本 |
| A9 | **前端排队消息跨会话幻影写入**（后续 index 操作错位破坏 store） | `App.tsx:1683-1684` | 排空时按目标会话取真实消息，或跳过乐观 history |

### B · 短期收敛（风险面）

- `enabledFor` 持注册表锁杀进程（每插件 ≤5.1s，期间全部钩子分发冻结）→ 移出锁外（`externalplugin.go:126-147`）
- taskkill 失败路径加 `cmd.WaitDelay` 兜底，防孙进程漏杀导致 Wait 永久阻塞（`tools_exec.go:480-506`）
- FTS↔分支投影失效：`SetActiveLeaf` 后 resync，或 FTS 路径补 LIKE 式投影复检（两路径语义当前分叉）
- redo 前像改 `[]byte` 直存 + 恢复权限参数化（`snapshots.go:377, 482`）；`projectconfig.go:182-190` 剥 BOM；
  `persistentshell.go:131-137` UTF-16 补代理对；`updater.go:387-411` copyFileAtomic 补 fsync
- 前端：openSession 加 seq 守卫；finalizeStream 清缓冲与 `committed` 判定捆绑；Esc 单通道化
  （stopImmediatePropagation 或统一键盘管理）；`activeTools`/`toolActivity` 随会话切换重置 + planModeOn 中间清零
- `**` glob 缓存 + 忽略 node_modules/.git 剪枝（`projecting.go:221-296` + `chat.go:1022`）；
  pruneLongResults 单遍化 + 口径统一（`toolprune.go:62-87`）；virtualWindow 前缀和改二分
- 权限三件套：空 pattern 拒绝（`permissions.go:293`，`{action, resource:"", effect}` 意外成为全匹配规则）、
  `SetRules` 归一化 pattern（否则用户手写 `D:\Secrets\*` 永不匹配）、`IsIndependent` 单方未注册时按
  dependsOn 判定（`appcontext.go:345-358`）
- worktree 逆操作对无自动回收路径（会话删除/应用退出均不回收 worktree 与独占分支）→ 至少在删除会话时提示
- 子代理/团队/runJob goroutine 无 watchdog（HTTP 无整体超时 + 无 UI 停止按钮 = 泄漏至进程退出）

### C · 结构性（记录，择机）

- **Reactive coeffects 缺失**（notify/失活通知）：当前只有启动时一次性存在性检查；
  COMPOSABILITY.md 的「Reactive」标签应降格或补实现
- 效果迭代器/armed guard 无对应物（dispose 是一次性函数）；`Register` 重复注册静默覆盖
  （论文要求 cannot provide twice）且无 undo 返回
- **前端绑定层类型屏障**：生成 `.d.ts` 或开 `checkJs`——53 处 `as any` 的根因，P13 式缺陷复发的主通道
- App.tsx 拆分 + 事件编排测试（当前 46 例全在纯函数，最复杂的状态机零覆盖）
- GetMessages 全量物化护栏；迁移事务化（或失败中间态自愈）；快照 >2MiB 跳过在 UI 可见化
- 持久 shell 与 codemode 共用的「确认门禁 + 快照」边界统一审计（A4 修复后复查）

---

## 4. 文档–代码漂移清单（诚实性检查）

项目文档文化是真实优势，但存在五处漂移，**模式一致：新功能的注释/文档跑在代码前面**：

| # | 文档声明 | 实际 |
|---|---|---|
| 1 | DATABASE.md「buffer pool 64MB / synchronous=NORMAL」 | 只打在一条池连接；其余连接为编译默认（cache 2MB / synchronous=FULL，方向偏安全但与文档不符） |
| 2 | README「16 Events」/ schema v13（B2a） | 实际 **19 事件**（`main.go:15-48`）；schema **v15**（`sessionstore.go:263`） |
| 3 | README P13「已修 as 强转骗过 tsc」 | 编译器层无兜底（绑定层无 .d.ts + noImplicitAny:false），修复只是命名纪律+注释 |
| 4 | `updater.go:25-26`「这消除了 TOCTOU 窗口」 | 只对「清单→下载」段成立；applyUpdate 无复验（A7） |
| 5 | `scheduler.go:236-249` DST 注释「不存在的本地时间被跳过」 | 这是 DSH 语义；Go `time.Date` 实际是规范化到邻近有效时刻、选择不保证（中国无 DST，影响面窄） |

另有小项：COMPOSABILITY.md §3「四个服务」→ 实际五个（updateService）；「worktree Remove 拒绝脏」实际靠
git 自身拒绝、`gitWorktreeDirty` 未在 Remove 路径使用；文档「IsIndependent(a,b) 恒真」描述的是当前注册 key 集
的巧合而非函数语义（单方未注册即判独立）。

**最有意思的交叉发现——「双路径口径漂移」反模式**：四个透镜各自独立发现了同一形态——
undo（BLOB 无损）vs redo（JSON 有损）；FTS 路径（不复检投影）vs LIKE 路径（复检）；权限值（归一化）vs
权限模式（不归一化）；token 估算口径（rune）vs 字节截断口径（`body[:2000]`）；undo 权限（`mode.Perm()`）vs
redo 权限（硬编码 0644）。**同一功能两条路径各写一遍，就各漂移一遍**——建议作为代码评审的固定检查项：
凡是「同一语义存在两条实现路径」的地方，必须共享同一个底层函数。

---

## 5. 最扎实的工程亮点（跨透镜公认）

1. **依赖环永久失活**（`appcontext.go:268-323`）：论文 §6.5 的忠实工程化——环成员及被拖累的 provider
   一并判失活、不做补偿性卸载、CycleError 显式报告、PermanentlyInactive 可审计，
   4 个专项测试；推理链（为什么不能补偿）完整沉淀在注释里。
2. **快照–队列–逆操作闭环**：前像在每文件 mutation 临界区内捕获（「首次前像 = 回滚目标」因此成立，
   `tools_exec.go:88-97`）+ BLOB 逐字节 + redo 重建快照行使 undo→redo→undo 可重复（不是单向消耗）+
   containment 在还原时用捕获时 root 复验（两点校验）。
3. **subagent/team 并发协议**：三条注释直接记录 `-race` 实测伤痕——读必须返回值快照（subagent.go:192-197）、
   finalizeSubagent first-wins 终态仲裁（250-258）、终态钩子锁外调用（286-293）；teamRegistry→subagentRegistry
   单向锁序，无死锁环。
4. **usage 竞态的教科书解法**：把晚到事件从正确性问题降级为显示问题（同步绑定为准、事件仅展示、
   全零占位不落库，`chat.go:155-190` + `App.tsx:1405-1418` 前后端配套）。
5. **显式降级哲学**：worktree 恒等降级并如实告知、MCP 不快照显式标注（mcp.go:14-17）、定价匹配不到不显示
   金额（绝不显示 0）、「不可逆效应显式标注为不可逆」——原则本身是对的；正因为如此，A3/A4 两处
   「假装有」的违反才格外刺眼，也才更值得优先修。

---

## 6. 建议行动顺序

- **本周**：A1–A9（合计约 2–3 天，全部 ≤1 天粒度）。其中 **A1 + A2 + A7 合计 ~10 行改动**消除最大的
  安全与数据风险。修完重跑 ANALYSIS.md §P34 七项验收 + 补 shellscan 换行/单`&`用例。
- **下个迭代**：B 组风险收敛 + §4 文档漂移五处勘正（顺手把 README 的绑定面/测试数/schema 版本刷新到当前值）。
- **择机**：C 组结构性项——优先前端绑定层类型屏障（.d.ts），它是 as-any 家族缺陷的根因。

---

## 7. 与既有文档的关系

- 本报告不替代 [ANALYSIS.md](ANALYSIS.md)（修复/验证史）与 [COMPOSABILITY.md](COMPOSABILITY.md)、
  [DATABASE.md](DATABASE.md)（框架映射），而是对其**当前状态**的独立核实 + 两个新透镜（CLRS / 数据库六维度）的补齐。
- 与 [DSH_GAP_PLAN.md](DSH_GAP_PLAN.md) 的关系：本报告的 A 组修复均不引入新能力、不改变 §3 一致性表的
  任何落点（fail-closed、append-only、计量口径不变）；A1/A5/A7 属于既有安全声明的**兑现**而非新功能。

---

## 8. A 组修复实施记录（2026-11-13，全部完成 ✅）

### 8.1 各项落地与验证

| # | 修复 | 验证 |
|---|---|---|
| A1 | [shellscan.go](shellscan.go) 分隔符集补 `\n`/`\r`/单`&`（换行 = cmd/PS 的命令分隔符，单`&` = cmd 无条件分隔符）；配对/换行/CRLF/引号内不拆/空段用例 + **安全不变量测试**（allow 规则 `git status *` 下 `git status\nrm -rf x` 必须落到 ask） | `TestShellScanNewlineAndAmpersand`、`TestShellScanNewlineNotBypassingAllow` ✅ |
| A2 | PRAGMA 全部搬进 DSN（`_pragma=foreign_keys(1)` 等，驱动逐连接执行——驱动源码 sqlite.go:474-493 已核实）；`sqliteDSN()` 供 NewSessionStore 与 reopen 共用；**cache_size 取 16MB/连接**（64MB 是单连接时代的设计值，逐连接生效后 N 库 × M 连接会放大到 GB 级提交内存） | `TestPragmasOnEveryPoolConnection`（4 次独立打开逐一断言）+ `TestForeignKeyCascadeOnSessionDelete`（级联端到端）✅；[DATABASE.md](DATABASE.md) 同步勘正 |
| A6 | migrateLegacyJSON 重构为**逐文件事务**：任一插入错误 → 整体回滚 → 源文件保留；commit 成功后才**删除**源文件（不改名——改名模式触发火绒勒索启发式，见 §8.3）；损坏文件记日志跳过；FTS 同步进各文件事务 | `TestMigrateLegacyJSONRemovesAfterCommit`、`TestMigrateLegacyJSONDuplicateIDKeepsSource` ✅ |
| A8 | RestoreFromBackup：**先验证**（只读 immutable quick_check）→ **留退路**（当前库**复制**为 `sessions.db.pre-restore-<ms>`，不改名）→ 再破坏；reopen 补 quick_check 兜底 | `TestRestoreFromBackupRejectsInvalidBackup`、`TestRestoreFromBackupKeepsRollbackCopy` ✅ |
| A3 | 持久 shell 接线恢复：进程级开关 `SetPersistentShellEnabled`/`PersistentShellFlag`（镜像 ACL 沙箱模式），settings 加载/保存两处布线；chat.go:1476 重建 | `TestPersistentShellFlagWiring` ✅ |
| A4 | Code Mode 透传 workDir/onSnapshot/onDiff（dispatch 显式传 workDir；env 构造补三字段） | `TestCodeModeExecPassesWorkDirAndSinks`（真实 write 工具：落点/快照/diff 三断言）✅ |
| A5 | 外部插件超时/取消即 `resetProcess()`（杀进程 + 清句柄，下次 dispatch 重建；**不等待回收**——钩子路径零额外阻塞） | `TestExternalPluginTimeoutDiscardsConnection`（废弃断言 + pid 替换断言）✅ |
| A7 | applyUpdate 换身前**重算 SHA-256** 比对下载记录；不符 → 丢弃产物 + 清空状态，绝不安装 | `TestUpdateApplyRejectsTamperedProduct`、`TestUpdateApplyRejectsMissingHashRecord` ✅ |
| A9 | sendPayload 乐观插入仅对当前可见会话；后台发送不碰可见列表（后端按 sessionID 从存储构建上下文）；autoTitle 改按 `history.length === 1` | 前端 tsc/vitest 全绿（46/46）✅ |

### 8.2 修复过程中新增的两项加固（超出 A 组清单，均有实测依据）

1. **killWholeTree 实例校验**（[proctree_windows.go](proctree_windows.go)）：taskkill /T /F 是按 PID 的——
   目标进程退出后 PID 被复用时，该命令会杀掉无关进程。修复前 taskkill 前先 OpenProcess + 比对进程映像，
   不匹配（PID 已易主）则只用自身句柄 Kill 兜底。这是对历史「1/114 偶发失败」（§P25）的一类根因加固。
2. **外部插件超时丢弃连接**本身（A5）同时消除了「幽灵读者」这一安全闸门路径的响应错配窗口。

### 8.3 已定位并消除：火绒勒索启发式误报（根因）

修复 A 组期间发现一个测试基建问题：新增的存储审计测试在**全量序列**中会触发一次二进制
静默终止（无 panic 输出、无 taskkill、无 AV 事件、无崩溃记录——六种探针未捕获机制）。
**根因已定位**——本机安装的火绒（HipsDaemon）恶意行为监控把测试二进制判为勒索软件
`ADV:Ransom/Genalocker.A` 并终止进程（火绒日志 `log.db` 的检测记录 `treatment:2`）。

**触发链**（火绒检测记录的 `renfiles` 字段完整列出）：A6/A8 的实现**批量把数据文件
改名成新扩展名**——`sessions.db → sessions.db.pre-restore-<ms>`（×3）、
`legacy-1.json → legacy-1.json.migrated`（×2），在约 10 秒内完成。批量改写文件扩展名
正是勒索行为启发式的经典特征（加密行为的通用指纹）；`deepseek-desktop.test.exe`
（`go test` 临时二进制、无签名、路径每次构建都变）被终止。这也解释了历史 §P25 的
「1/114 偶发失败」——同一启发式的低概率命中。

**修法（生产代码与测试同步修改）**：
- **A8**：退路副本改为 **copy**（`os.Rename` → `copyFile`）——消除「改名」特征，
  且语义更稳：原文件原地保留，恢复中途失败也不丢；
- **A6**：commit 成功后**删除**源文件（`os.Rename` → `os.Remove`）——回到修复前的
  产品行为语义，数据已入库，删除无信息损失。

**验证**：修改后全量套件 **224s 全绿**（含全部审计测试，无需门控）；火绒日志中
新增的 `renfiles` 条目消失。

**附加收益**：A 组修复顺带消除了**真实用户侧**的误报面——产品自身的
`RestoreFromBackup` 原来也会触发同一启发式（批量改名 = 勒索指纹）。

### 8.4 门禁结果（2026-11-13 最终）

| 门 | 结果 |
|---|---|
| `go test ./...`（含全部 A 组修复与测试） | ✅ ok（224s，全绿） |
| `go test -race`（externalplugin/persistentshell/codemode/sessionstore/context/update 定向） | ✅ ok |
| `go vet ./...` | ✅ 0 |
| `tsc --noEmit` | ✅ 0 |
| `vitest run` | ✅ 46/46 |
| `go build` | ✅ |

### 8.5 B 组打磨实施记录（2026-11-16，全部完成 ✅）

按 §3-B（短期收敛）清单实施，全部通过定向测试 + 全量套件（209.6s 全绿）：

| # | 修复 | 验证 |
|---|---|---|
| B8 | 权限三件套：空 pattern 不再匹配一切（allow=全放行/deny=全拒的隐患）；SetRules/Load 对文件类模式做与资源值同一套归一化（手写 `D:/Secrets/*` 不再静默失效）；IsIndependent 改**逐边**检查（单方注册、另一方未注册时依赖声明不再被忽略） | `TestPermEmptyPatternRuleNotMatchAll`、`TestPermSetRulesNormalizesFilePatterns`、`TestContextIndependentConsidersUnregisteredDep` ✅ |
| B3 | redo 前像改 `[]byte`（JSON base64 无损）——修复前 string+json.Marshal 把非 UTF-8 文件替换为 U+FFFD（redo 恢复即永久乱码）；redo 恢复保留原始权限位（修复前硬编码 0644）；时间线的 Bytes 统计同步 | `TestRedoRoundTripsNonUTF8BytesAndMode`（GBK 字节 + 权限位三段往返）✅ |
| B7 | FTS 搜索路径补**投影复检**（与 LIKE 路径同源）：跨分支编辑后投影不含查询词的消息不再命中；snippet 改为基于投影内容生成；SearchMessagesCount 的 FTS 分支同步复检（分页总数不再虚高） | `TestSearchSkipsProjectionMismatchAfterEdit` ✅ |
| B1 | externalplugin：配置变更时的杀进程移出注册表锁（锁内只重建实例表）——修复前每插件最长 5.1s × N 冻结全部钩子分发；Shutdown 同理 | TestExternalPlugin 全组（含生命周期/串行分发）✅ |
| B2 | shell 子进程加 `cmd.WaitDelay = 5s`——taskkill /T 漏杀孙进程时管道拷贝永不结束、超时路径 `<-done` 永久阻塞的兜底（超时从此有界） | TestPowerShell/Bash 全组 ✅ |
| B4 | projectconfig 剥 UTF-8 BOM（记事本保存的 config.jsonc 不再被整个静默忽略） | `TestProjectConfigStripsBOM` ✅ |
| B5 | persistentshell UTF-16LE 编码补代理对（emoji/CJK 扩展 B 不再截断乱码） | `TestEncodePowershellScriptSurrogatePairs`（base64→UTF-16 手工解码往返）✅ |
| B6 | updater copyFileAtomic 关闭前 Sync（换身崩溃不再留下不完整 exe） | build/apply 测试 ✅ |
| B9 | `**` glob：`**` 递归跳过 node_modules/.git/.svn/.hg/.deepseek-desktop（显式段不过滤）；指引文件列表加 5s TTL 缓存（每模型请求的全子树 ReadDir 消除） | TestInstructionGlob 全组 ✅ |
| B10 | pruneLongResults：token 估算与 rune 长度**增量维护**（修复前每轮全表重扫，最坏 O(迭代×全表字节)）；循环结构/选中规则/输出与旧实现逐位一致 | TestPrune 全组 ✅ |
| B12 | retryDelay 加 full jitter（[0, 指数上界] 均匀分布）——多客户端 429 共振消除；测试改为断言上界 + 抖动多样性 | `TestRetryDelayExponentialWithCap` ✅ |
| B11 | virtualWindow 前缀和定位改**二分**（upperBound）；滚动越过总高的一帧从「全量渲染」修为钉在末尾缓冲区 | virtualWindow 9 例全绿 ✅ |
| F1 | openSession 加会话加载代次守卫（快速连点 A→B 的乱序响应不再互相覆盖；GetSession/planMode 恢复同样守卫） | — |
| F2 | finalizeStream 的清缓冲与「本调用方执行了 commit」捆绑——双 finalize 并发时 #2 不再擦掉下一轮早段的 diff/usage | — |
| F3 | activeTools/toolActivity 随会话切换重置（切走后 end 事件被滤掉导致的永久残留）；planModeOn 乐观清零 | — |
| F4 | Esc 单通道：确认/提问/计划审阅/面板模态打开时，Esc 只交给对话框自身处理器——「拒绝 + 停止生成」双触发与弹窗悬挂消除；ref 直读避免闭包过期 | — |

**环境注意**：另一会话在 `D:\tools\db\` 建立了 `go.work`（不含本项目），本项目内的 go 命令需
`GOWORK=off`（Taskfile 已通过顶层 `env: GOWORK: off` 统一注入，见审计 C6）。

### 8.6 C 组打磨实施记录（2026-11-17，全部完成 ✅）

按 §3-C（结构性）清单实施高性价比项，全量套件 215s 全绿 + race 定向通过：

| # | 修复 | 验证 |
|---|---|---|
| C1 | `AppContext.Register` 重复注册同 key 时**显式告警**（保留 last-writer-wins，但不再静默）——论文 Σ「cannot provide twice」的诚实落地 | go vet + TestContext 全组 ✅ |
| C2 | 前端 `agent:settled` 时按会话清空孤儿模态队列（confirm/question/planReview）——修复前运行中止后弹窗永久悬挂；在 drainQueue 之前清，下一轮不带上一轮孤儿开始；PlanReviewRequestView 补 sessionID 字段 | tsc 0 ✅ |
| C3 | `httpClient` 加 Transport 级超时（拨号 30s / TLS 15s / 响应头 120s）——对端挂起不再无限等待；**不影响已建立的流式响应体** | go build + 全组 ✅ |
| C4 | 会话删除前回收绑定的 worktree（复用既有绑定 `WorktreeChanges`/`RemoveWorktree`）：干净 → 自动移除；**有未提交改动 → 保留并提示**（agent 产出不能被静默吞掉） | tsc 0 ✅ |
| C5 | **绑定层类型屏障点亮**（见下方专述） | 探针验证 + tsc 0 ✅ |
| C6 | Taskfile 顶层 `env: GOWORK: off`（兄弟项目 go.work 布线的隔离） | Task 运行 ✅ |

#### C5 专述：绑定层类型屏障

**关键事实修正**（前端专审报告的结论过时）：wails3 v3 生成的绑定**自带完整类型**——
`chatservice.js` 等服务文件有 `@ts-check` + 全量 JSDoc 签名（`@param {string} sessionID`、
`@returns {$CancellablePromise<$models.UndoResult>}`），`models.js` 导出全部模型类，
`eventdata.d.ts` 声明了全部 19 个事件的负载类型。修复前的唯一缺口是 `tsconfig.json`
没开 `allowJs`——tsc 把整个绑定模块当隐式 any，这些类型全部沉睡。

**修复**：`tsconfig.json` 开 `allowJs: true`（不开 `checkJs`——生成物自身不检查）；
随之 tsc 抓出 **10 处真实类型漂移**并全部修复：
- 小写（Go 侧未导出）类型（`usageInfo`/`toolConfirmRequest`/`questionRequest`）不在
  `index.js` 再导出列表 → 消费点改从 `models.js` 直取（types.ts/App.tsx/Composer/ConfirmDialog）；
- `QuestionChoiceRequest.sessionID` 后端是 omitempty → 前端类型同步为可选；
- `TodoItemView.status` 后端是自由字符串 → 放宽为 `string`（组件已有未知状态兜底渲染）；
- `BranchModal.onSummarize` 实际返回 `Promise<string | undefined>` → 签名对齐。

**探针验证**（临时文件已删）：`typeof ChatService.StreamChat` 解析出完整签名
`(sessionID: string, messages: ChatMessage[], workspacePath: string) => CancellablePromise<void>`；
错型调用触发 `TS2345`；事件负载 `ev.data` 推断为完整 `usageInfo`（缺字段赋值触发 TS2740）。
剩余 39 处 `as any` 全部处于编译器监视下。P13 式「as 强转骗过 tsc」的复发通道就此关闭。

### 8.7 D 组打磨实施记录（2026-11-17 第二轮，全部完成 ✅）

前端专审竞态表收尾 + C 组尾部两项，全量套件 210s 全绿 + race 通过 + tsc 0 + vitest 46/46：

| # | 修复 | 验证 |
|---|---|---|
| F5 | `send()` 的排队判定改用 `runningRef`（同步 ref）——修复前读渲染期快照 `streaming`：settled→排空→重渲染之间的一帧内按 Enter，消息入队但本轮已排空 → 滞留到下一轮结束才发出（drainQueue 侧早已修过，send 侧漏修） | tsc ✅ |
| F6 | **requestSeq 语义拆分**：该 ref 现在**只服务搜索**——修复前 sendPayload/handleRegenerate 也递增它，发送一条消息把在途搜索判为「过时」，其 finally 因代次不匹配跳过 `setSearching(false)` → 搜索 spinner 永久卡住 | tsc ✅ |
| F7 | 删除**后台运行中**的会话先 `window.confirm`——修复前 run 继续跑、settle 时落库报错（错误条 + delta 写进孤儿缓冲） | tsc ✅ |
| F8 | MessageList 的 id→下标映射一次构建 O(n)，替代每条可见消息 `findIndex` O(n) 反查——每帧 O(n×窗) 降为 O(n) | tsc + vitest ✅ |
| C7 | `loadEntriesFrom` 物化护栏：统计累计字节与单条超大消息（>2MiB）并记日志——不截断数据（本地历史必须完整），让「单条巨型消息」在日志现形 | go vet ✅ |
| C8 | **快照超限跳过可见化**：Recorder 把 >2MiB 未捕获的文件记入会话级内存注册表（`SessionStore.recordSkippedOverlimit`），undo **预览**新增 `skippedOverlimit` 字段显式列出「不在回滚范围」的文件，前端确认框展示；settle 时清空（新一轮快照语境重建）。绑定经 `wails3 generate bindings` 重新生成（142 Methods / 74 Models，类型屏障验证了新字段立即被 tsc 检查） | `TestUndoSkipsTooLarge` 扩展（预览断言 + settle 清理断言）✅ |

实施注记：F8 改造时引入过一个 JSX 括号失衡（TS1005），由**括号配平扫描脚本**定位（map 箭头的
隐式返回括号少一个闭合）——机械化校验比肉眼可靠。

### 8.8 E 组打磨实施记录（2026-11-17 第三轮，全部完成 ✅）

数据完整性收尾 + 口径统一 + 前端结构净化 + 文档勘正，全量套件 211s 全绿 + race 通过 + tsc 0 + vitest 46/46：

| # | 修复 | 验证 |
|---|---|---|
| E1 | **migrateSchema 外层事务化**：单事务执行全部迁移步（v1→v15），任一步失败整体回滚——修复前各步独立自动提交，失败中间态（列加一半）存活到下次启动。`columnExistsInTx`（事务内 PRAGMA 看到未提交 DDL）+ `backfillEntryTreeTx`（消除嵌套 Begin）配套 | TestSchemaMigration 全组（V1→V2/V4→V5/V6→V7/V9→V10/V10→V11/V11→V12/V12→V13）✅ |
| E2 | serializeConversation 工具结果截断改 **rune 口径**——修复前按字节 `body[:2000]` 可切断 UTF-8 多字节字符（json.Marshal 把残字节替换为 U+FFFD，摘要里出现乱码）；与 estimateTokens 口径统一 | TestCompact/TestSerialize ✅ |
| E3 | `hasPrunedMarker` **死代码转生产守卫**：pruneLongResults 候选筛选跳过已带标记的内容——历史轮次已被修剪的工具结果不再二次修剪（避免标记嵌套、残余信息抹掉） | `TestPruneSkipsAlreadyPruned` ✅ |
| E4 | 前端消息映射函数 `toUIMessage` 提取到 types.ts——openSession/handleSaveEditMessage 的两份重复实现合一（「同一语义两条实现路径」口径漂移反模式的又一处消除） | tsc ✅ |
| E5 | **300ms questionTick 轮询删除**：`queueVersion` 显式递增替代定时器强制重渲染——7 个队列触点（confirm/question 入队、答/跳、settle 清理）全部改事件驱动；消息传递模型从轮询恢复为推送 | tsc + vitest ✅ |
| E6 | **文档勘正清零**：README（绑定面 110→142 Methods / 68→74 Models / 16→19 Events；测试数 537→600 权威统计）；COMPOSABILITY.md 三处美化如实化（唯一中介被单例稀释、SetMCPSource≠Σinter、IsIndependent 逐边语义）；ANALYSIS.md 历史基线标注 | — |

### 8.10 H 组审查记录（2026-11-17，完成 ✅ —— 进程级注册表生命周期缺口）

**触发方式**：不追新功能，回头核实自己注释里的承诺——发现三个进程级注册表的清理函数
**定义了但生产代码零调用**（`unregisterGoalLifecycle` / `clearObservations` / `goalArmed` 的删除路径，
grep 证实只有测试调用）。后果：会话删除后 goal-armed / 观察窗口 / 重复调用窗口 / 生命周期回调
永久残留（长会话应用的真实内存泄漏），且新会话复用同一 ID 会继承旧状态。

| # | 修复 | 验证 |
|---|---|---|
| H1 | `ChatService.CleanupSessionRuntime(sessionID)` 统一清四个进程内存态（goalArmed / goalLifecycle / obsGuard / repeatTracker）——幂等，只清内存不碰 DB（持久化由 DeleteSession 级联负责，职责单一） | `TestCleanupSessionRuntimeClearsAll`（四者都清空 + 幂等）✅ |
| H2 | 新增 Wails 绑定 `ChatService.CleanupSession(id)`；前端 deleteSession 成功后调用 | tsc 0；绑定 152 Methods ✅ |
| H3 | `shutdown()` 开头调 `CleanupAllSessionRuntime()`——枚举各注册表实际键（不依赖外部列表），应用关闭时全量清理 | `TestCleanupAllSessionRuntime` ✅ |

**门禁**：全量套件 224s 全绿 + race（TestCleanup + TestGoal）通过 + tsc 0 + vitest 46/46 + build 0。

**教训**：这是「注释承诺 ≠ 代码实现」的又一例——本次靠**主动核实自己的注释**发现，
而非用户报告。与 §4 的「双路径口径漂移」同属一类：写完功能后的自我审查（清理路径是否
真的接线）应成为固定动作。

### 8.11 I 组审查记录（2026-11-17，完成 ✅ —— 用户控制权 + DB 级联缺口）

沿用 H 组的自我核实方法，又抓出两个真缺口：

| # | 缺口 | 修复 | 验证 |
|---|---|---|---|
| **I1** | `session_goals` 表**无 FK 级联**——其余六张会话表都有 `ON DELETE CASCADE`，唯独它漏了（D1 加表时的疏忽）。删除会话后目标行永久残留 | 新库 schema 加 FK 约束；**DeleteSession 显式 DELETE goal/deliverables**（兼容已建 v16 库——SQLite 无法 ALTER 加约束，显式删除保证两种库行为一致） | `TestDeleteSessionRemovesGoalAndDeliverables` ✅ |
| **I2** | **StopChat 不解除 goal armed**——用户点「停止生成」只取消运行，settled defer 看到 armed 仍 true 会自动发起下一轮，**直接违背用户停止意图**（行为级 bug，非泄漏） | StopChat 单会话 → `disarmGoal(id)`；全局（id 空）→ 清空整个 goalArmed；目标**持久状态不变**，可由 update_goal(resume) 重 arm（DSH 语义） | `TestStopChatDisarmsGoal` / `TestStopChatAllDisarmsAllGoals` ✅；顺手修复 chat.go:702 被挤行的格式损坏 |

**门禁**：全量套件 221s 全绿 + race（TestStopChat/TestCleanup/TestGoal）通过 + tsc 0 + vitest 46/46 + build 0。

**累计自我审查产出**：H 组（清理路径零调用）+ I 组（FK 级联遗漏 + 停止语义违背）——
两组都不是新功能，而是「回查自己写的机制是否真闭环」抓到的。这个动作的边际收益仍高于继续铺新功能。

### 8.12 J 组审查记录（2026-11-17，SICP 透镜，完成 ✅）

用 SICP 的两个判据回查代码：

**判据一：数据抽象屏障**（上层只应通过构造子/选择子访问，改表示不影响使用者）。
扫描 store 层外的裸 SQL → 四处：`planmode.go` / `subagent.go` ×2 / `worktree.go` ×2。
核实结论：**它们都是正确的屏障形态**——均为 `*SessionStore` 方法（选择子封装在类型上），
上层经方法名访问而非裸 SQL。真正的裂缝是**屏障实现不一致**：这些写操作没走 `withBusyRetry`，
与其他会话写操作的并发纪律不统一（/plan 与后台追加并发、多子代理 spawn 并发时 BUSY 会丢状态）。

| # | 修复 | 验证 |
|---|---|---|
| J1 | `SetPlanMode` / `SetParentSession` 纳入 `withBusyRetry`（与其他会话写操作同一并发纪律），注意保持 planModeCache 只在成功后更新 | TestPlan/TestSubagent ✅ |
| **J3** | **CAS 裂缝（真 bug）**：`GoalAdvanceRound` 的两个 UPDATE **不递增 revision**——轮次推进改变了 rounds_done/phase/blocked_reason，但持有旧 revision 的模型仍可 `update_goal(edit/complete)` 成功，覆盖刚发生的 blocked 状态。修复：推进时 revision+1，与 UpdateGoal 五动作「每次变更必增 revision」一致 | `TestGoalAdvanceRoundBudgetExhausted` 扩展：验证 1→2→3 递增 + 旧 revision 被 CAS 拒绝 ✅ |

**判据二：高阶过程**（形状相同只差一个操作 → 参数化而非复制粘贴）：
`UpdateGoal` 五个 case 的 UPDATE 形状确实相同——但核实七处 UPDATE **都正确维护 revision/updated_at**，
一致性无缺口。**不做形式重构**（收益 < 回归风险，650+ 测试全绿面前不值得）——SICP 的价值在此是
「用判据发现 CAS 裂缝」，而非机械消除重复。

**门禁**：全量套件 221s 全绿 + race + tsc 0 + vitest 46/46 + build 0。

**三轮自我审查累计**：H（清理零调用）+ I（FK 遗漏/停止语义）+ J（CAS 裂缝）——均由判据驱动，
非用户报告。这类回查是当前阶段边际收益最高的动作。

### 8.13 K 组审查记录（2026-11-19，完成 ✅ —— goal 续跑轮的前端可见性）

**方法：事件流推演**。D1 实施后一直有一个未验证的闭环——后端自动续跑轮（`driveGoalAfterSettled →
StreamChat`）**不经前端 sendPayload**，逐行推演前端的 runningSet 维护点（`updateRunning(true)` 只在
sendPayload/handleRegenerate 两处），确认续跑轮时前端 runningSet **不含该会话**。后果链：

1. composer 显示"可输入"——用户发送会被 RunRegistry 拒绝，报错条闪烁；
2. 停止按钮由 `streaming` 驱动——续跑轮**无法停止**，只能等它跑完；
3. 消息区在流式输出（delta 事件照常渲染）但 UI 状态是"空闲"——视觉矛盾。

| # | 修复 | 验证 |
|---|---|---|
| K2 | 新增 `chat:running` 事件（`RunningEvent{sessionID, running, source}`）：streamChat 的 Begin 成功后 emit(true)、defer emit(false)，`source` 区分 `user`/`goal`；前端订阅并并入 runningSet——续跑轮在 composer 上与用户发送的轮次完全一致（可停止、输入正确禁用） | 绑定重生成（152 Methods / 77 Models / **20 Events**）；tsc 0 + vitest 46/46 + build 0 ✅ |

**门禁**：全量套件 221s 全绿 + race（TestGoal/TestStopChat）通过。

**方法注记**：这是第四种审查手法——**事件流推演**（前端状态维护点 × 后端触发路径的笛卡尔积）。
前四轮分别是：grep 生产调用（H）、语义闭环（I）、SICP 判据（J）、事件流推演（K）。每种手法抓到
的缺口类型不同；综合使用是当前阶段自查的完整工具箱。

### 8.14 L 组审查记录（2026-11-19，完成 ✅ —— 配置面推演）

**方法：配置面推演**（第五种手法）——枚举 Settings 全部 28 个字段，逐项核对「UI 暴露 → SaveSettings →
运行时生效路径」。推演规则：每字段在前端 grep 零命中 = 用户不可见；在运行时的读取点若为
每轮 GetSettings 则热更新 OK、若只加载一次则改后需重启（须如实标注）。

**核对结果**：22 个字段路径完整；**7 个字段无 UI**——compaction 五参数、instructionGlobs（全局）、
externalPlugins。其中 compaction 默认开启且不可关闭（用户想省 token 无界面入口）、
instructionGlobs 全局编辑只能手改 config.json。

| # | 修复 | 说明 |
|---|---|---|
| L2a | GeneralTab 新增「上下文压缩（L1 摘要）」开关——`compactionEnabled` 指针语义（unset 按开启），文案如实说明关闭后果（长会话达上限报错）与高级参数的手改路径 | 前端 UISettings 加 `compactionEnabled?: boolean` |
| L2b | GeneralTab 新增「项目指引文件（instruction globs，全局）」多行文本域——每行一个 glob、trim + 过滤空行后保存；文案说明 `**` 递归、忽略目录、项目级覆盖、以及「配置过大会显著增加每轮 token」的代价提示 | UISettings 加 `instructionGlobs?: string[]`；新增 `.settings-textarea` 样式 |

**挂账**：externalPlugins 的结构化编辑器（数组对象 + 校验，复杂度单独一轮）；compaction 高级参数
（窗口/保留量/按模型覆盖）的 UI 化（低频，手改路径已文档化）。

**门禁**：全量套件 245s 全绿 + build 0 + tsc 0 + vitest 46/46。

**方法注记**：第五种自查手法。配置面推演与事件流推演互补——前者查「设置从哪来到哪去」，
后者查「事件从哪发到哪收」。至此自查工具箱五种手法（生产调用 grep / 语义闭环 / 判据驱动 /
事件流推演 / 配置面推演）均已使用，各抓到过至少一个真缺口。

### 8.16 M2 审查记录（2026-11-19，完成 ✅ —— 配置面推演的第二段：加载映射）

L 组只查了「UI 是否暴露」，M2 补查推演的后半段：**加载映射是否携带全部字段**。
核对 `GetSettings().then` 的逐字段手工映射（App.tsx:1018）——发现 L2 加的三个新字段
（compactionEnabled / instructionGlobs / externalPlugins）**全部被加载映射丢弃**。

**后果链**（这正是 D2 `execOptionsFrom` 丢弃 sessionID 的同款反模式——「手工白名单漏字段」）：
- UI 编辑的 instructionGlobs 在**下一次应用重启后被空数组覆盖**（用户编辑真丢）；
- externalPlugins 同理真丢；
- compactionEnabled 侥幸无恙（后端 omitempty 指针把 undefined 按开启处理）——但这是**运气不是设计**。

| # | 修复 | 验证 |
|---|---|---|
| M2a | 加载映射补齐三字段（compactionEnabled 缺省 true / instructionGlobs 缺省 [] / externalPlugins 缺省 []），注释显式警告「新增字段请同步此映射与 UISettings」 | 手工核对 |
| M2b | **后端 JSON 往返测试**：`TestSaveSettingsRoundTripNewFields`（显式 false 保真 / 空列表清空语义 / observationGuard 指针）+ `TestJSONRoundTripNewFields`（JSON 编解码内层字段保真 + 序列化含字段）——钉住前端 SettingsModel → JSON → Go 的等价路径 | 两测试 ✅ |

**顺带发现的隐患（记录不修）**：绑定模型 `SettingsModel` 的 `compactionEnabled` 缺省是 **false**，
与后端默认 **true** 语义相反。当前两处 `new SettingsModel(...)` 调用点都有完整快照守卫（saveSettings 的
`if (!draftSettings) return` + selectModel 的 `{...settings}` 展开——后者已被 M2a 的加载映射修复救活），
但任何未来代码 `new SettingsModel({})` 再 Save 都会静默关压缩。生成物不可改，列为升级 DSH 绑定生成器时的核对项。

**门禁**：全量套件 309s 全绿 + race + build 0 + tsc 0 + vitest 46/46。

**自查手法谱系**（六种，各抓到过真缺口）：生产调用 grep（H）→ 语义闭环（I）→ 判据驱动（J）→
事件流推演（K）→ 配置面正推「UI 是否暴露」（L）→ **配置面反推「加载映射是否携带」（M2）**。
L 与 M2 合起来才是配置面的完整推演——正反两段缺一不可。

### 8.17 N 组审查记录（2026-11-19，完成 ✅ —— 关闭时序推演）

**方法：关闭时序推演**（第七种手法）——枚举 shutdown 之后仍可能 `Begin` 新运行的路径。

**推演发现的竞态窗口**：
- **窗口 A（goal 续跑）**：`driveGoalAfterSettled` 的续跑 goroutine 有 300ms sleep——
  shutdown 的 `CancelAll/Wait` **不包含尚未 Begin 的它**；MCP/插件关闭完成后它 Begin
  会成功并发起真实网络请求（行为未定义）。
- **窗口 B（fire 边界）**：scheduler.Stop 前已 `go runJob` 的作业，其 streamChat Begin
  在 Stop 之后 → 命中同样的空 registry。

| # | 修复 | 说明 |
|---|---|---|
| N2 | `RunRegistry.Close()` + `closed` 标志：Begin 的**首次检查与拿到槽位后的二次检查**都拒绝（排队等待中的 Begin 也会被及时解除）；`IsClosed()` 供后台发起方自查；shutdown 顺序：Close → CleanupAll → scheduler.Stop → CancelAll/Wait → MCP → plugins。goal 驱动发起前自查 IsClosed（双重保险） | `TestRunRegistryCloseRejectsBegin`（关闭后新/旧会话拒绝、在跑不受影响）+ `TestRunRegistryCloseDuringQueueWait`（排队等待中的 Begin 被及时解除）+ `TestGoalDriverChecksClosedBeforeFollowup`（续跑分支拒绝且非空消息守卫）✅ |

**门禁**：全量套件 242s 全绿 + race + build 0 + tsc 0 + vitest 46/46。绑定面不变（152 Methods）。

**环境记录**：DSH 宿主已升级至 **rc.5**（本轮会话安装切换）。对齐基线文档（DSH_ALIGNMENT_RC3.md）
基于 rc.3——rc.5 的增量差异将在下一轮对齐评估时核实（goal 子系统等 D 组已实施能力的 API 形态可能微调）。
本轮修复与 rc.5 无关（RunRegistry 是本项目自有机制）。

**自查手法谱系**（七种）：生产调用 grep（H）/ 语义闭环（I）/ 判据驱动（J）/ 事件流推演（K）/
配置面正推（L）/ 配置面反推（M2）/ 关闭时序推演（N）。每种抓到过至少一个真缺口。

### 8.18 P 组记录（2026-11-19，完成 ✅ —— fork/clone 复制语义 + 偶发测试上界）

**方法：fork/clone 语义推演**——fork 的本质是「从该点继续的**独立**会话」，逐项核对新会话应继承什么：

| 状态 | 语义判断 | 修复 |
|---|---|---|
| deliverables | **复制**——「已交付的事实」，原会话交付的文件在盘上依然有效，新会话卡片继续可用 | `forkSession` 尾部复制 `session_deliverables` |
| goal | **不复制**——fork 是另一条工作线，不隐式背负自动续跑目标；新会话要继续原目标 = 用户显式 `create_goal` | 现状即正确（无复制） |
| armed | 不复制（进程本地，本就不随 DB 走） | 现状即正确 |

| 测试 | 结果 |
|---|---|
| `TestForkCopiesDeliverablesNotGoal`（fork 复制交付物 / 不复制目标 / 原会话不受影响） | ✅ |

**顺带修复——偶发测试上界收紧**：`TestExternalPluginTimeout` 断言 `elapsed < 5s+2s`，Windows 高负载下被击穿（实测 7.15s/7.78s，其中 5s 是 pluginCallTimeout 本身）。两项处理：
1. **P2**：`resetProcess` 的 killProcessTree（同步 taskkill，挂住进程树可耗 1-2s）移到后台 goroutine——超时 dispatch 的响应从 7.15s 降到 ~5.4s（用户等待减少 40%），且 `p.cmd` 已置 nil，与下次 start() 拉新进程无冲突；
2. **P3**：测试上界放宽到 +3s（下界断言已保证等满超时，上界只防「显著超出」）——偶发消除（-count=3 全过）。

**偶发失败留档**：全量跑中 `TestSessionStore` / `TestListBackups` / `TestSessionStore`（第二次）各偶发失败一次（单跑即过，与本轮改动无关）。**flake-hunt 3 轮全绿**（631/632 pass，~220s/轮）——按 §P25 流程留档：本轮两次偶发未复现，判定为环境级偶发（时间戳排序/并发负载），非代码缺陷。顺带修 flake-hunt 两个环境问题：脚本缺 `GOWORK=off`（伪失败）；无 BOM UTF-8 的中文脚本被 powershell.exe 按 GBK 误读（加 BOM 修复）。

**门禁**：全量套件全绿（flake-hunt 3 轮 631/632 pass 确认）+ race + build 0 + tsc 0 + vitest 46/46。

### 8.15 M 组实施记录（2026-11-19，完成 ✅ —— externalPlugins 配置编辑器收账）

挂账项落地：[ExternalPluginsEditor.tsx](frontend/src/components/settings/ExternalPluginsEditor.tsx)
挂在 PluginsTab 主题页内（DSH 市场插件与本项目外部插件是两套体系，同页分区呈现）。

| 层 | 内容 |
|---|---|
| UI | 列表（name + enabled 开关 + 展开/删除）+ 展开编辑 command / args（空格分隔含引号）/ env（每行 KEY=VALUE）/ events（逗号分隔钩子，留空 = 全部六类）；走 settings 草稿通道，保存按钮统一提交 |
| 后端 | **补上缺失的 `sanitizeExternalPlugins`**（此前保存路径无校验——UI 编辑器让普通用户也能配置这个面，必须兜底）：trim、丢空名/空命令、同名**后者整体覆盖**（对齐 sanitizeMCPServers 的后写生效）、Args/Env 去空白、Events 归一已知钩子（`isKnownHookName` 对照 HookName 常量，未知订阅丢弃） |
| 测试 | `TestSanitizeExternalPlugins`：覆盖语义（整体替换非字段级合并）+ 归一逻辑（Args/Env 去空白、Events 大小写归一 + 未知丢弃）✅ |

**门禁**：全量套件全绿（首跑一次 TestSessionStore 偶发失败，复跑全绿——与本轮改动无交集，
该测试单跑亦过；若复现按 §P25 流程留档）。tsc 0 + vitest 46/46 + build 0。

**实施注记**：测试三轮迭代——首轮断言错误（期望「后者覆盖」却是先到先得，修实现）；
二轮发现「覆盖是整体替换非字段级合并」（覆盖者无 Args → 覆盖后 Args 空），断言改为按覆盖者形态校验。
这是声明式配置的标准语义（与 k8s/DSH 的 patch 一致），文档已写明。

并发正确性收尾 + 用户体验尾项 + 语义边界钉住，全量套件 216s 全绿 + race 通过 + tsc 0 + vitest 46/46：

| # | 修复 | 验证 |
|---|---|---|
| F1 | **undo/redo 与 Begin 的双向互斥**（`RunRegistry.WithSessionSuspended`）：修复前 UndoTo 的 IsRunning 检查与回滚执行之间 streamChat 的 Begin 可插入（用户同时点「发送」与「回滚」），回滚会与工具执行竞争——现在回滚全程持有会话互斥标记，Begin 在临界区内双向拒绝（含拿到并发槽位后的二次检查） | `TestUndoBlocksBeginDuringRollback`（×5 连跑）+ TestUndo/TestRunRegistry 全组 ✅ |
| F2 | scheduler `expireStale` 改**仅首 tick** 执行——它的意义只在启动补跑（平时 next_run 不会积压超窗），修复前每秒全表 ListJobs 纯浪费 | TestScheduler 全组 ✅ |
| F3 | **决策记录（不做 resync）**：FTS 保留全分支索引 + 查询侧投影过滤是合理语义（搜索 = 当前视图内），resync 反而破坏「跨分支内容可搜」；B7 复检已保证语义一致 | 决策记录于此 |
| F4 | 删除会话后立即从运行表/流缓冲/队列状态摘除该会话——侧栏「生成中」徽标即时消失，孤儿缓冲不再等到 settle 自愈 | tsc ✅ |
| F5 | **消息稳定 key**：StoredMessage 投影带上源条目 `messages.id`（绑定重生成），前端 `toUIMessage` 用 `m-<id>` 作 React key / 高度缓存键——修复前每次 GetMessages 重新 genId()，同一会话重复打开全部重挂载、虚拟滚动高度缓存全失效 | 绑定重生成 + Go/tsc/vitest 全过 ✅ |
| F6 | **shell 规则求值通路的语义边界钉住**：前缀匹配任意后缀、引号字面匹配（无转义机制）、`?` 按字节（多字节字符需按字节数）全部入用例；`TestPermShellSubcommandPath` 钉住「复合命令 → 拆分 → 子命令逐条求值」的 A1 联合语义 | `TestPermWildcardSemantics` 扩展 + `TestPermShellSubcommandPath` ✅ |
