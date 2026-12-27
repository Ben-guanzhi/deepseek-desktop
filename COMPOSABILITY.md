# 组合性框架实现追溯（shi-spatiotemporal-composability）

本文档将 DeepSeek Desktop 对「A Programming Paradigm for Spatiotemporal Composability」
（Shi, Zhang, Cui; arXiv:2608.25512）的核心概念与定理**显式映射到代码实现**，便于维护与验证。

> 核心实现：`appcontext.go`（`AppContext`）；测试：`appcontext_test.go`（24 个）。
> 依赖注入改造：`main.go`（`setup`）、`chat.go`（`ChatService` 经上下文解析设置）。

## 1. 概念 → 实现映射

| 论文概念（章节） | 实现位置 | 说明 |
|---|---|---|
| **Context Paradigm**（§3.3，Γ∞ ≝ 𝜇Γ. Γ×(Γ→Γ)×Σ） | `AppContext` | 组件与环境的**设计意图上的唯一中介**；核心服务（settings/sessionStore/chatService）确实经 `ctx.Get`/`Resolve`。**如实标注（2026-11-17 勘正，2026-12 Phase 6 更新）**：`subagentHost`/`teamHost`/scheduler/confirm·question registry/mutationQueues 等仍是进程级单例，绕过 context；**`mcpSource` 已于 Phase 6 收编进 AppContext**（key `mcpSource`，经 `GetTyped` 业务解析），其余单例固化为契约（见 §6），「唯一中介」的灰区以制度收尾 |
| **ctx.set 即 ctx.effect**（§3.3） | `AppContext.Set` | 返回显式逆操作（undo），可恢复到旧值 |
| **Revertible effects**（§3.1，Γ→Γ×(Γ→Γ)） | `Set` 返回 undo；`Register` 登记 dispose | 每个变更携带逆操作 |
| **Twisted composition**（Def 1，逆序恢复） | `Close()` 的 LIFO disposers | 简单逆操作按 LIFO 逆序执行（Theorem 16） |
| **Accumulator / effect iterators**（§3.1） | `disposers` 栈 | 生命周期 = 累积逆操作，卸载 = 应用 |
| **Reactive coeffects**（§3.2，𝔇Σ=Set(K)） | `Dependency` + `Register(key, value, deps, dispose)` | 组件声明消费的 provider keys |
| **Satisfaction**（§3.2，𝜎⊧𝑑 ≝ ∀𝑘∈𝑑. 𝑘∈dom(𝜎)） | `Resolve([]Dependency)` / `Has(key)` | 启动时校验依赖可解析 |
| **Σinter 拦截**（§3.2，右偏元数据） | `Intercept(key, fn)` | 读取时元数据覆盖组件值；undo 恢复旧拦截器 |
| **Σiso 隔离**（§3.2，两层 ρ/σ） | `Isolate()` | 子层写只影响自身，读回退父层；拦截器自身层优先 |
| **类型族**（§3.3，𝒱𝑘） | `GetTyped[T](c, key)` | 编译期类型参数 + 运行时断言（type family = static type safety） |
| **Independence**（§3.4，Def 42 / Theorem 47） | `IsIndependent(a, b)` | 声明式：P₁∩S₂=P₂∩S₁=⌀（witnessed key）。**逐边检查（2026-11-17 修正）**：任一方已注册且声明消费对方 key 即不独立——即使另一方尚未注册为组件；双方均未注册时回退 map 键隔离 |
| **Component**（Def 48） | `component` 结构体 | `(key, dependsOn, dispose)` 三元组 |
| **依赖拓扑序卸载**（Theorem 70） | `closeOrderLocked()` | Kahn 拓扑排序：consumer 先于 provider；依赖环使环上组件永久失活并报告（§6.5） |
| **横切组合 / 右偏覆盖**（P5-1 钩子） | `HookRegistry`（`hooks.go`） | 同 name 多 handler 按注册序执行；首个 `Block` 即停（early cutoff）；最后一个非空 `Rewrite` 覆盖（Σinter 右偏）；handler 报错**按职责分类降级**：安全闸门 `HookToolCall` fail-closed（`Block=true` 并携带 `Err`/`BlockReason`），通知类钩子 fail-open 记日志继续 |
| **声明式配置 + 进程级效应注入**（P5-2 MCP） | `MCPRegistry`（`mcp.go`） | 声明式 `[]MCPServerConfig` 驱动 stdio/HTTP 子进程生命周期；`MCPToolSource` 于 Phase 6 收编进 AppContext（key `mcpSource`），工具执行经 `toolExecOpts.mcpSource` 透传（`withMCPSource`），不再经 `GetMCPSource()` 全局旁路读取。**勘正（2026-11-17）**：原先的进程全局不是 Σinter——Σinter 是经 context 的读取时拦截（如 StreamChatScoped 的 settings 拦截）；Phase 6 已把该单例迁入 context，原文的类比属修辞 |
| **Σiso 的文件系统维度**（P5-4 worktree） | `WorktreeRegistry`（`worktree.go`） | 隔离层从「上下文」延伸到「文件系统」：`resolveWorkRoot` 把工具工作根 / AGENTS.md 发现 / Pi cwd / 快照 containment 根统一切到独占 worktree；不支持时降级为恒等映射 |
| **被签名的依赖声明**（P5-5 更新清单） | `internal/update`（`manifest.go`） | 更新清单用 Ed25519 签名、公钥内置 = provider 的可信来源被固定；下载地址写在被签名的清单里，消除「先下载再校验」的 TOCTOU 窗口；`UpdateService.ApplyDownloadedUpdate` 的「备份 ↔ 还原」是精确逆操作对 |
| **拒绝时保留最后有效配置**（Envoy xDS NACK，architecture-studies §6.4） | `SettingsService.SaveSettings`（`settings.go`） | 持 `s.mu` 串行化「校验归一化 → 序列化 → `atomicWriteFile` 原子落盘 → 替换内存 → 应用进程级开关 → `OnSave`」整个提交序列；落盘失败（NACK）时内存、全局开关与插件注册表一律沿用旧有效配置，并发保存保证磁盘/内存/最后 `OnSave` 同一提交值。测试 `TestSaveSettingsNACKKeepsLastValidConfig` / `TestSaveSettingsConcurrentLastCommitWins` |
| **空转检测与自动暂停**（auto compaction thrashing，architecture-studies §5.3 Claude Code） | `compactionThrash` 状态机（`compaction.go`）+ `compactContext` 闸门 | threshold 压缩先投影压缩后 token：收益 <5% 记低收益，投影 ≥ 现值直接**不落盘**（`no_gain`）；连续 2 次低收益暂停自动压缩（`thrash_blocked` 短路，不再请求摘要模型）——摘要模型反复产出无收益摘要时不再每轮白跑一次 LLM。手动/溢出压缩显式发起不受限，手动成功与会话清理复位状态。测试 `TestCompactionThrashDetector` / `TestCompactionThrashBlocksAutoAndReleasesOnManual` |

## 2. 定理 → 测试映射

| 定理 | 测试 | 验证内容 |
|---|---|---|
| **Theorem 7**（soundness invariant） | `TestContextStartupRollback` | 启动失败回滚：已注册逆操作全部执行 |
| **Theorem 16**（逆序恢复） | `TestContextLIFOClose` | 简单逆操作按 LIFO 逆序执行 |
| **Theorem 43**（成对独立效应任意置换恢复） | `TestContextIndependencePermutation` | 6 种置换下每个组件恰好撤销一次，终态一致 |
| **Theorem 45**（不同 key 操作自动独立） | `TestContextDistinctKeysIndependent` | key A 上 Set/Intercept 不影响 key B |
| **Theorem 47**（独立 ⇔ P₁∩S₂=P₂∩S₁=⌀） | `TestContextIndependence`、`TestContextDeclarationIndependence` | 声明式独立：A 消费 B 则不独立；无交叉则独立 |
| **Theorem 68**（恢复精确性） | `TestContextRecoveryExactness` | 每个逆操作恰好撤销自身贡献 |
| **Theorem 70**（provider 严格晚于 consumer） | `TestContextRegisterCloseOrder`、`TestContextRegisterDiamondOrder` | 链式/菱形依赖的关闭顺序 |
| **Theorem 73**（Progress/无死锁） | `TestContextProgress` | Close 必终止、幂等、到达静默状态 |
| **Theorem 80**（合流性/唯一正规形） | `TestContextConfluence` | 不同注册顺序到达同一关闭顺序 |
| **§6.5 依赖环** | `TestContextDependencyCyclePermanentlyInactive`、`TestContextDependencyCycleOutsideUnloaded` | 环上组件永久失活（不执行 dispose）并返回 `CycleError`；环外组件仍按拓扑逆序卸载 |
| **Def 31 观测等价** | `TestContextObservationalEquivalence` | 相同内容 ⇒ 读操作结果一致 |
| **Σinter 右偏** | `TestContextIntercept`、`TestContextInterceptRestoreOld` | 拦截覆盖组件值；undo 恢复旧拦截器 |
| **Σiso 两层** | `TestContextIsolation`、`TestContextIsolationInterceptor` | 子层写隔离；拦截器右偏链 |

## 3. 业务集成

- **`main.go`**：五个服务经 `ctx.Register` 注册（`settings`/`sessionStore`/`chatService`/`hubService`/`updateService`）；
  `chatService` 声明消费 `settings` 与 `sessionStore`；重复注册同 key 会显式告警
  （2026-11-17，审计 C1：Σ 约束「cannot provide twice」的诚实落地）；
  `setup()` 任一失败则 `ctx.Close()` 回滚（启动事务）；依赖环时 `Close` 返回 `CycleError`，
  经 `logCloseError` 记日志（§6.5）。
- **`chat.go`**：`ChatService` 持有 `*AppContext`，经 `settingsService(ctx)` 从上下文解析
  设置——不再直接持有 `*SettingsService`，依赖显式化（coeffect specification）。
- **`Σinter`/`Σiso` 业务接线（`chat.go` `StreamChatScoped`）**：请求级设置覆盖（如临时切换
  `deepseek-reasoner`），经 `ctx.Isolate()`（Σiso 隔离层）+ `Intercept("settings", ...)`
  （Σinter 右偏拦截器）应用；覆盖仅作用于隔离层（σ），不泄漏到共享设置（ρ）。
  `ChatOverride` 仅覆盖非空字段（右偏），`StreamChat`（共享设置）行为不变。
- **P5-1 内部钩子（`hooks.go`）**：把横切关注点（拦截 / 改写 / 审计）从主流程中抽离，
  以注册表 + 有序 handler 列表的形式组合。语义对应 Σinter 的右偏覆盖——**最后一个非空
  `Rewrite` 生效**；`Block` 是**短路（early cutoff）**，首个即停；handler 报错时**降级不阻断**
  （partial application，主流程继续），与压缩的降级策略一致。`applyPromptHooks` 返回新切片，
  不修改共享底层数组，保证组合的非侵入性（no side effect on ρ）。

- **P5-2 MCP local 子集（`mcp.go`）**：声明式配置（`Settings.MCPServers`）驱动 stdio 服务器
  生命周期；`MCPToolSource` 是**进程级单例**，经 `SetMCPSource` 注入、`GetMCPSource` 读取，
  `execMCP` 据此把 `<server>_<tool>` 右偏解析回 (server, tool) 并回投调用。这与 Σinter 的
  provider 注入同构：配置变化经 `dirty` 标记 + `Sync` 触发重连，**不改主流程**、不修改共享
  配置（非侵入）。工具调用仍走 P3 权限门禁，保证可审计的副作用边界。

## 3.1 文件系统逆操作（P2-2，快照 / undo / redo 视角）

§3.1 的 **revertible effects** 在本项目里有一个具体而关键的实例：**文件系统的不可逆改动**。
内置 `write`/`edit` 工具把「读-改-写」窗口整体经每文件 mutation queue 串行化，而 P2-2 在
**写入前的同一临界区**记录文件前像（`snapshots.go`）：

- **逆操作的载体**：`<session>/.snapshots/<n>/<relpath>` 保存前像字节（含 BOM/CRLF，逐字节），
  每个 turn / 每个路径只记首次——对应 `Set` 返回的 undo 只捕获「从旧值到新值」的那一次变更。
- **LIFO 与回滚边界**：`/undo` 撤销**最近一次 turn** 的改动：先还原文件，再追加
  `context_edit` 省略消息（文件与对话一起回滚）；`/redo` 撤销最近一次回滚（还原文件 + 复活消息）。
  这与 `Close()` 的 LIFO disposers 同构，但作用域是「会话内 turn 序列」而非「进程生命周期」。
- **降级与安全边界**：跳过 `node_modules`/`.git` 等目录与 >2 MiB 文件（无逆操作可用 ⇒ 不可回滚）；
  回滚路径必须为绝对路径且经工作区 containment 复验（与工具路径检查同源）；**shell 副作用不可撤销**
  （弹出警告）——即「不保证可逆的效应被显式标注为不可逆」。
- **非侵入性**：快照只读前像，不改写入参；`snapshots_test.go` 13 例覆盖逐字节还原、边界路径、
  拒绝相对路径、生成中拒绝回滚等。

工具调用（含 P5-2 的 MCP 调用）的副作用若落在文件系统上，也经由这条逆操作链，而非另起炉灶。

### 3.1.1 撤销栈时间线（P5-3：逆操作的可视化）

逆操作链在 UI 上的投影是 **undo 栈（栈 = LIFO 结构）**。P5-3 把 P2-2 已持久化的三张表
（`snapshots` / `snapshot_files` / `redos`）合并成一条**时间线**，本质是把「栈的内容」
摊平成「历史轴」：

- **栈即序列**：每个快照是栈上的一个检查点；`UndoTimelineNode.seq` 就是它在栈中的位置，
  `created_at` 保证 LIFO 顺序（同刻快照在前，重做点在后）。
- **节点即逆操作的可回退目标**：快照节点的 `keep` 直接等于该 assistant 轮次在
  `visibleMessages` 中的下标，可原样喂回 `planUndo`——**时间线不是另起一套回滚语义，
  而是既有逆操作链的只读视图 + 入口**。
- **重做点 = 逆操作的「反向燃料」**：`redos` 记录本身不是可回滚目标，它是撤销后
  「反向恢复」的输入；时间线把它标为只读节点（附复活消息数），避免用户误把它当回滚点。
- **可逆性标注**：`rollbackable` 只在 `keep >= 0 && 有文件` 时为真；被消费的快照与重做点
  一律 `keep = -1`。`undoTimeline` **只读不写**，符合 §3.1「非侵入」要求。
- **规模边界**：节点上限 500、单节点文件上限 64、中文摘要按 **rune** 截断 240（不产生半个字）。

### 3.1.2 文件系统隔离（P5-4：worktree = Σiso 的第二维度）

§3.1 讲的是「共享文件系统上的逆操作」。P5-4 补上的是**隔离**维度：
当多个会话并行生成时，它们若共享同一个工作区目录，agent A 会看到 agent B 的半成品
（工具的每文件队列只保证**不丢改动**，不保证**语义正确**）。

worktree 把 Σiso 的隔离层从「上下文」延伸到**文件系统**：

- **隔离层 = 独占 worktree**：每个会话分配 `dsd/<sessionID>` 分支与对应 worktree 目录
  （放在应用数据目录下，不在用户仓库里）。`resolveWorkRoot` 是唯一的切换点——
  工具工作根、`AGENTS.md` 发现、Pi 子进程 cwd、以及 §3.1 的快照 containment 根
  **全部随之切换**，因此 agent 看到的路径就是它真正能改的那棵树。
- **降级即恒等**：无 git / 非仓库 / 空仓库 → `resolveWorkRoot` 返回原路径，
  语义退化为「无隔离」。**隔离是可选增强，不是前提**——这与 §3.1 的
  「不保证可逆的效应被显式标注」是同一条原则：能力缺失必须显式说明，不能假装有。
- **一对逆操作**：Create ↔ Remove 是精确对应的逆操作（与 `ctx.Register` 的 disposer 同构）。
  但 Remove 在隔离区有未提交改动时**拒绝**——与「不可逆效应不自动撤销」一致，
  把决定权交还用户。
- **共享资源标注**：worktree 隔离的是**工作区文件**，**分支仍是共享资源**。
  实现用独占分支规避 Git 的「同分支不能双检出」硬约束，但这不意味着可以自动合并——
  合并冲突不自动解决。

### 3.1.3 可信更新（P5-4 之后：签名清单 = 不可伪造的依赖）

自动更新的本质是**从网络引入一段可执行代码**——这比「引入一个库」危险得多。
本项目的处理对应论文 §3.1 的可逆性要求与「效应来源可追溯」：

- **清单是「被签名的依赖声明」**：更新清单（版本 / 下载地址 / 哈希）用 Ed25519 签名，
  **公钥内置于二进制**。客户端只信任「验签通过的清单」——等价于论文里
  `AppContext` 的 **provider 声明**：依赖的可信来源被固定，而不是运行时任选。
- **下载地址在被签名的清单里**：因此「先下载再校验」的 TOCTOU 窗口被消除——
  攻击者控制 CDN 也无法投递被篡改的产物（改 URL 即改清单 → 验签必失败）。
- **下载 ≠ 安装**：两个独立动作，安装需用户确认。替换采用
  「改名备份 → 放入新文件 → 失败还原」的**逆操作对**——与 §3.1 的
  revertible effects 同构：失败路径必须能精确回到原状态。
- **能力缺失显式标注**：代码签名证书与发布渠道是**真外部依赖**，
  因此默认**不内置**更新地址与公钥，功能整体关闭（而不是「假装能更新」）。
  这与「不可逆效应要显式标注为不可逆」是同一条原则。

## 4. 独立性验证（§3.4 Theorem 47 视角）

项目中的 key 天然独立（map 键隔离）：`settings`、`sessionStore`、`chatService` 各自独立槽位，
`Set` 只写对应槽位；`IsIndependent(a,b)`（a≠b）恒真。无需显式见证（witnessed coeffect），
因为所有 key 都是可交换的常量表。

## 5. 依赖环处理（§6.5）

论文 §6.5：若 A 消费 B 提供的 key、B 又消费 A 提供的 key，则双方的满足谓词（𝜎⊧𝑑）
永不可能为真——这一条件可仅凭依赖声明预测，运行期应据此报告。与并发系统的死锁不同，
环不是运行时竞争的结果，而是**声明本身的属性**。

`appcontext.go` 的处理（REF-05 修复）：

- `closeOrderLocked` 用 Kahn 拓扑排序求卸载序；未能进入拓扑序的节点（环成员，以及仍被
  环成员依赖因而无法安全撤回的 provider）被判为**永久失活**。
- `Close()` **不再**回退 LIFO 补偿性卸载环上组件：补偿必须针对更粗的等价性重新建立
  交换性（§6.1），而依赖环意味着没有这样的等价性论证。环上组件的 `dispose` 不执行。
- 环上组件的 key 记入 `AppContext.permanentlyInactive`，`Close()` 返回 `*CycleError`，
  `PermanentlyInactive()` 可在 `Close()` 之后查询。
- 环外组件仍按拓扑逆序正常卸载（`order`），保证 Theorem 70 的有序性不因环而整体失效。
- 正确修法是**拆分环**：把双向依赖分解为互不依赖的 core + 只依赖 core 的 integration
  组件（§6.5 的 `server`/`access-controller` 示例）；`CycleError` 只是让这一诊断可见。

## 6. 进程级单例清单（Phase 6 契约）

蓝图诊断 #2 指出：`mcpSource`、`subagentHost`/`teamHost`、`scheduler`、confirm/question
registry、`mutationQueues`、`settingsService.OnSave` 闭包是绕过 `AppContext` 的进程级单例，
使「唯一中介」在测试里成立、在生产里被稀释。Phase 6 采用**方案 A 分批收编 + 方案 B 契约固化**：

| 单例 | 位置 | 状态（Phase 6） |
|---|---|---|
| `mcpSource` | `mcp.go`（`GetMCPSource`/`SetMCPSource`） | **已收编**：注册进 `AppContext`（key `mcpSource`），工具执行经 `toolExecOpts.mcpSource` 透传（`withMCPSource`），`ChatService.mcpSource()` 经 `GetTyped[MCPToolSource]` 解析——`GetTyped` 已有真实业务调用方 |
| `subagentRegistry`（及 `subagentHost` / settleHooks） | `subagent.go` | **实例表内宿主绑定**：宿主挂在 `subagentRegistryTable.host`（`NewChatService` 自动绑定所属实例），`teams` 配对表与终态 `hooks` 同存于表结构；工具执行经 `toolExecOpts.subagents` 透传，`subagentHostFor(o)` 优先取表内宿主，跨实例不串扰（包级 `subagentHost` 仅作未传表直调 `exec*` 的兼容回退） |
| `teamRegistry` / `teamHost` | `team.go` | **随 `subagentRegistryTable.teams` 配对收编**：`ChatService.teams()` 经 `c.subagents().teamTable()` 解析；`teamHostFor(o)` 优先取表内宿主 |
| `scheduler` | `scheduler.go` | **已收编**：`RegisterScheduler` 把调度器注册进 AppContext（key `scheduler`），schedule 工具经 `toolExecOpts.scheduler` 透传（`withScheduler`），`ChatService.scheduler()` 经 `GetTyped` 解析 |
| `toolConfirmRegistry` | `tools.go` | **已收编**：命名类型 `toolConfirmTable` 注册进 AppContext（key `toolConfirms`），`confirmFuncCtx` 经 `requestToolConfirmCtx` 注入，`ChatService.toolConfirms()` 经 `GetTyped` 解析 |
| `questionRegistry` | `toolquestion.go` | **已收编**：命名类型 `questionTable` 注册进 AppContext（key `questions`），`execQuestion` 经 `toolExecOpts.questions` 透传（`withQuestions`），`ChatService.questions()` 经 `GetTyped` 解析 |
| `mutationQueues` | `mutation_queue.go` | **已收编**：命名类型 `mutationQueueTable` 注册进 AppContext（key `mutationQueues`），写/改工具经 `toolExecOpts.queues` 透传（`withMutationQueues`），`ChatService.mutationQueues()` 经 `GetTyped` 解析 |
| `goalLifecycleRegistry` | `goalround.go` | **已收编**：命名类型 `goalLifecycleTable` 注册进 AppContext（key `goalLifecycles`），工具执行经 `toolExecOpts.goalLifecycles` 透传（`withGoalLifecycles`），`ChatService.goalLifecycles()` 经 `GetTyped` 解析 |
| `repeatTracker` | `repeatguard.go` | **已收编**：`repeatReminder` 注册进 AppContext（key `repeatTracker`），工具执行经 `toolExecOpts.repeat` 透传（`withRepeat`），`ChatService.repeatTracker()` 经 `GetTyped` 解析 |
| `planReviewRegistry` | `planmode.go` | **已收编**：命名类型 `planReviewTable` 注册进 AppContext（key `planReviews`），`execExitPlanMode` 经 `toolExecOpts.planReviews` 透传（`withPlanReviews`），`ChatService.planReviews()` 经 `GetTyped` 解析 |
| `settingsService.OnSave` 闭包 | `settings.go` | 待收编（方案 B 契约，本节固化） |
| 时间源 `clock` | `clock.go`（`Clock` / `SimulatedClock`） | **可注入依赖**：`AppContext["clock"]` 或 `ChatService.clockFn` 提供时钟，重试退避（`withRetryClock`）与 `Scheduler`（`WithClock`）经接口读时/定时，测试用 `SimulatedClock.Advance` 确定性推进 |

**契约约定**：上述未收编单例是显式声明的进程级注册表，不是隐式全局。它们的生命周期
由 `ChatService.shutdown()` / 测试 `t.Cleanup` 统一管理；后续收编时，应把它们作为
`AppContext.Register` 的组件迁入，声明对 `sessionStore`/`settings` 的依赖，由 Kahn 序
自动保证卸载顺序（见 §5），从而消灭「测试里成立、生产里绕过」的灰区。收编完成前，
任何新增单例必须登记到本表，禁止新增无登记的隐式全局。
