# DeepSeek Desktop 架构重设计（对照 Pi SDK）
## 一、一句话结论
当前架构的最大结构性差距不在功能面（功能面已全面超越 Pi），而在于 **Pi 是"无头核心 + 可替换客户端"，而本项目是"核心与 Wails 前端焊死"**。重设计的主轴：把 17.7k 行 Go 后端中已存在的所有能力收拢为一个**无传输依赖的 Agent Core**，Wails 前端降级为它的第一个客户端，新增 RPC 适配器获得 Pi 式的语言无关接入能力，同时用单一 Extension Host 收拢目前并行的四套扩展机制。
---
## 二、两个架构的对照
| 维度 | Pi SDK | DeepSeek Desktop 现状 | 差距性质 |
|---|---|---|---|
| **核心形态** | 库（`createAgentSession`），CLI/RPC/JSON 都是客户端 | 5 个 Wails Service 直接持有 store，事件直发前端 | **根本性**：核心不可脱离 Wails 运行 |
| **客户端** | TS / RPC(stdio) / JSON / Print 四种 | 仅 Wails 前端（152 个绑定方法 + 20 个事件） | **根本性**：无第二客户端，无法被脚本/其他语言驱动 |
| **会话存储** | JSONL 事件源树 | SQLite 事件源树（v16：uid/parent_id/context_edit/active_leaf_uid/plan_mode/parent_session_id） | DDS 更强（事务、FTS5、备份），但**没有抽接口**，与 chat.go 焊死 |
| **资源发现** | `ResourceLoader` 显式接缝（extensions/skills/prompts/AGENTS.md/主题） | 散落在 `projecting.go`（AGENTS.md + instruction globs）、`skills.go`、prompt 模板、`projectconfig.go`、trust/permissions 各文件 | 结构性：系统提示组装分散在多处，无法注入/替换 |
| **扩展点** | **一套** `extensions`（pi.registerTool / registerCommand / pi.on 事件拦截） | **四套并行**：HookRegistry（进程内）+ ExternalPlugins（stdio JSONL）+ MCP（stdio/HTTP）+ skills（资源型） | 结构性：同一"拦截工具调用"语义有 3 条不同管线，A5 幽灵读者这类缺陷各修各的 |
| **模型层** | `AuthStorage` + `ModelRegistry` + `getModel` 三件套分离 | 耦合在 Settings（BaseURL/apiKey/model 一锅端），P32 踩过"新代码绕过 `resolveChatEndpointFor` 直用 BaseURL"的坑 | 结构性：Provider 是隐式约定不是接口 |
| **steer / followUp** | `steer` / `followUp` + `queue_update` | P28 已对齐（按会话队列、排空竞态修复、退回编辑器语义） | ✅ 已对齐 |
| **agent_settled** | 权威空闲信号 | J1 已对齐（runStarted 守卫 + defer 恰好一次） | ✅ 已对齐 |
| **会话树 / fork / clone** | JSONL 树 + fork/clone | P0-1 + P26 + P32 已对齐且更强（branch_summary LLM 说明） | ✅ 超越 |
| **压缩** | 摘要 + 保留区 | 两级（确定性修剪 + LLM 摘要）+ 增量 + 永不切 tool result | ✅ 超越 |
| **权限** | 仅工具确认 | 规则表（末条生效）+ 三态确认 + 复合命令扫描 + 信任目录 + ACL 沙箱 | ✅ 超越（Pi 完全没有） |
| **undo/redo（文件级）** | ❌ | 快照树 + BLOB 前像 + 可重复逆操作对（M8） | ✅ 超越 |
| **subagent / team / scheduler / code mode** | ❌ | 全部具备 | ✅ 超越 |
**结论**：对比 Pi 的差距全部集中在**架构接缝**上，不在能力上。这决定了重设计是"抽取接缝"而不是"重写系统"。
---
## 三、诊断：五个结构性问题（从五透镜报告 + Pi 对照得出）
1. **核心不可无头运行**。`chat.go` 的 `streamChat` 同时负责：运行循环、重试、压缩触发、工具循环、事件直发 Wails、usage 落库。没有前端就没有 assistant 落库——P47 subagent 踩到的正是这个：**子代理没有前端，结果恒为空**。这不是 bug，是架构把"持久化"误放进了客户端职责。
2. **"唯一中介"被进程级单例成体系稀释**（透镜 L1 已判定）。`mcpSource`、`subagentHost`/`teamHost`、`scheduler`、confirm/question registry、`mutationQueues`、`settingsService.OnSave` 闭包——六个全局旁路绕过 AppContext，`GetTyped[T]` 业务代码零调用。可组合性论文的映射在测试里成立、在生产里失效。
3. **同一语义多条实现路径**（透镜报告命名的"双路径口径漂移"反模式）。undo 走 BLOB、redo 曾走 JSON；FTS 路径不复检投影、LIKE 路径复检；权限 action 归一化、pattern 不归一化。Pi 的做法是每类资源只有一个 loader、每类事件只有一条分发管线。
4. **扩展机制四套并行**。外部插件与内部钩子的 Block/Rewrite 语义要靠 P51 特意"对齐"才能组合；MCP 工具、内置工具、code mode 工具的准入/门禁/截断逻辑在 `executeToolCtx` 里 if-else 链式区分。Pi 用一个 `Extension` 概念统一承载。
5. **前端是唯一客户端且是巨石**。App.tsx 2503 行、60+ useState，事件编排、队列、幂等 commit 全在一个组件里（F 组修的 6 个竞态全是这个结构的产物）。绑定层类型屏障刚点亮（C5），但结构没变。
---
## 四、重设计蓝图
```
┌─────────────────────────── 客户端层（可替换、语言无关）───────────────────────────┐
│   Wails UI (TS)    │   RPC (stdio JSONL)   │   headless CLI (print/json)   │ ...HTTP │
└────────┬──────────────────┬───────────────────────┬──────────────────────────────┘
         │        同一命令集 / 同一事件集（协议层，对齐 Pi RPC Commands）│
┌────────┴──────────────────┴───────────────────────┴──────────────────────────────┐
│  Agent Core（纯 Go 包，import 无 wails / 无前端）                                    │
│  ├ AgentSession        run 循环 / steer/followUp 队列 / 带 jitter 重试 / settled    │
│  ├ SessionStore(Iface) 追加条目/投影/活动叶子/fork/搜索 —— SQLite 是其中一个实现      │
│  ├ ToolRegistry        内置 + MCP + code mode + question/todo，统一准入与门禁        │
│  ├ ModelProvider(Iface) OpenAI 兼容 SSE 是一个实现；pricing/usage 挂在结果上          │
│  ├ EventBus(会话域)    类型化事件；三个适配器各自翻译，核心不知道 Wails 存在           │
│  ├ PolicyLayer         PermissionSet + trust + ACL sandbox + confirm/question 门禁   │
│  └ ResourceLoader      AGENTS.md + globs + skills + prompts + config.jsonc 统一发现  │
├──────────────────────────────────────────────────────────────────────────────────┤
│  Extension Host（单一扩展点，三类载体，一条分发管线）                                  │
│  in-proc hooks │ stdio 插件 │ MCP servers —— 统一 Capabilities/Dispatch/Shutdown    │
├──────────────────────────────────────────────────────────────────────────────────┤
│  Runtime Services（全部是 Core 的调用者，不再是平行王国）                              │
│  subagent（=真实会话+parent_session_id）│ team（内存调度）│ scheduler │ goal driver │
├──────────────────────────────────────────────────────────────────────────────────┤
│  Kernel: AppContext —— 组合根/生命周期/Kahn 卸载/Σiso·Σinter                        │
│  六个进程级注册表全部迁入（消灭单例旁路），或诚实降格并在 COMPOSABILITY.md 标注        │
└──────────────────────────────────────────────────────────────────────────────────┘
```
### 4.1 Agent Core 抽取（解决诊断 #1）
把 `chat.go` 里的 `streamChat` 拆成 `AgentSession`，关键约束：**assistant 消息落库移回核心**（subagent 空结果的根因修复），前端只做渲染缓存。
```go
type AgentSession struct { /* store, tools, model, policy, bus */ }
func (s *AgentSession) Prompt(ctx context.Context, msg string, b QueueBehavior) error
func (s *AgentSession) Steer(msg string) error      // 流式中接管（对齐 Pi）
func (s *AgentSession) FollowUp(msg string) error   // 排队（对齐 Pi）
func (s *AgentSession) Events() <-chan Event        // agent_settled 是权威空闲
```
事件集直接采用 Pi 已验证的语义分类（`message_update / turn_* / agent_* / tool_execution_* / compaction_* / queue_update`），加上 DDS 独有的 `tool:diff / chat:usage / chat:retry / chat:running`。现有 20 个 Wails 事件名作为适配层的翻译目标保留，前端零改动。
### 4.2 SessionStore 接口化（保留 SQLite 优势，获得可替换性）
```go
type SessionStore interface {
    AppendEntry(sid string, e Entry) (UID, error)          // 事务：messages+FTS+叶子推进
    ContextView(sid string) (ContextView, error)           // 投影：分支回溯 + context_edit
    SetActiveLeaf(sid string, uid UID) error
    Fork(sid string, leaf UID, opts ForkOpts) (string, error) // clone/fork 共用（P32 已合并）
    Snapshot/Undo/Redo、Search（FTS+LIKE 单路径）、Export/Import
}
```
内存实现已隐式存在（测试大量用临时库），接口化后可加真正的 in-memory 实现，同时**强制"FTS 与 LIKE 共用同一投影复检函数"**——把双路径反模式在接口层堵死。
### 4.3 Extension Host：一套管线，三类载体（解决诊断 #4）
```go
type Extension interface {
    ID() string
    Caps() Caps                          // Tools() / Interceptors() / Commands()
    Dispatch(ctx, HookEvent) (Verdict, error)
    Shutdown(ctx) error
}
```
- **MCP server** = 提供工具的 Extension（stdio 与 Streamable HTTP 只是它的传输参数——现有 `MCPServerConfig.URL 非空即 HTTP` 的判定正好变成构造参数）；
- **外部 stdio 插件** = 提供拦截器的 Extension（block/rewrite 语义不变，A5 的超时重建成为 Host 的统一生命周期职责）；
- **进程内 hook** = 同接口的 Go 实现。
分发顺序固定：内置钩子 → 外部拦截器 → **插件 Block 覆盖一切**（保留 P51 的安全闸门语义）。工具执行管线只面对 `Extension.Caps().Tools()`，`executeToolCtx` 的 if-else 链消失。
### 4.4 ResourceLoader（对齐 Pi，解决诊断 #3 的另一半）
Pi 的 `DefaultResourceLoader` + `systemPromptOverride/appendSystemPrompt` 是现成范式。把 `collectAgentsFiles`（nearest-first）、`collectInstructionFiles`（glob + 5s TTL）、`discoverSkills`、prompt 模板、`config.jsonc`、trust/permissions 收进一个接口，**系统提示的组装收敛到唯一函数**——P29/P41 两次"挂在 UseTools 下"的同类错误失去栖息地。
### 4.5 ModelProvider 接口 + AuthStorage 分离（对齐 Pi 三件套）
```go
type ModelProvider interface {
    Stream(ctx, req ChatRequest) (<-chan StreamEvent, error)  // SSE 解析已在 parseSSEFrame
}
```
`resolveChatEndpointFor`（P32 教训：所有 provider 调用必须走它）从"约定"升级为"类型系统强制"——接口之外没有第二条发请求的路径。`pricing.json` 的 `annotateUsageCost` 挂在 Provider 结果装饰器上，usage 竞态解法（同步缓存为准、事件仅展示）原样保留。
### 4.6 传输适配器：RPC 模式（最大增量，对齐 Pi）
命令面直接映射 Pi RPC Commands 的语义分类，DDS 特有能力（undo/worktree/permissions/schedule）作为扩展命令加入：
| Pi 命令族 | DDS 对应 |
|---|---|
| prompt / steer / follow_up / abort / clear_queue | AgentSession 同名方法 |
| get_state / get_messages / get_tree / get_entries(since) | ContextView / 树视图（BranchTree） |
| set_model / set_thinking_level / compact | Settings 作用域覆盖（Σinter 已有）/ CompactSession |
| fork / clone / get_commands | ForkSession / CloneSession / Extension+模板枚举 |
| **DDS 扩展**：undo_to / redo / set_permission_rules / worktree_* / schedule_* / spawn_agent | 绑定方法原样暴露 |
实现上复用已验证的教训：二进制管道按 LF 分帧（U+2028 陷阱）、stderr 只做诊断、持续消费 stdout 防背压、`agent_settled` 才是完成信号。**headless CLI 几乎免费**：`dsd -p "..."`（print）与 `dsd --mode rpc` 共用同一协议。
### 4.7 AppContext：二选一的诚实处理（解决诊断 #2）
- **方案 A（推荐）**：六个单例迁入 AppContext——mutationQueues、confirm/question、mcpSource 本就是 key-value 语义，迁移成本低；subagent/team/scheduler 声明依赖 `sessionStore` + `settings`，`Close()` 顺序自动正确（shutdown 现在是手写顺序，N2 的 Close 竞态可由 Kahn 序消掉一半）。
- **方案 B（兜底）**：承认当前形态是"DI 容器 + 显式全局注册表"两层，COMPOSABILITY.md 已做过一次勘正，再把单例清单固化为文档契约。
两者都比现状好；禁止的是第三种——什么都不做、文档继续宣称"唯一中介"。
### 4.8 前端：从巨石到会话状态机
App.tsx 的 60+ useState 按 F 组已修的模式收敛为显式状态机：
```
per-session: idle → running(user|goal) → streaming → settled(→drain queue)
```
- 事件路由器：20 个事件 → 按 sessionID 分发到对应会话切片（N10/F 组的"按会话过滤"从散落 if 变成路由器职责）；
- 队列、流缓冲、孤儿模态清理（C2）全部进入切片，App.tsx 只剩布局与模态调度；
- 绑定层类型屏障（C5 的 allowJs）保持，`as any` 继续在编译器监视下递减。
---
## 五、取舍矩阵：保持 / 对齐 / 超越 / 不做
| 决策 | 内容 | 理由 |
|---|---|---|
| **保持（Pi 没有、DDS 优势）** | SQLite+FTS5 事务存储、快照 undo/redo、权限+ACL 沙箱、worktree、code mode、scheduler、goal、pricing、spill、diff | Pi 的 JSONL 在搜索/备份/原子性上明显弱于现有实现；换 JSONL 是净损失 |
| **对齐（Pi 有、DDS 补）** | RPC 模式、ResourceLoader、ModelProvider 接口、统一 Extension、get_commands 发现 | 全部是接缝级工作，能力已存在 |
| **超越（双方都没有、DDS 独有方向）** | goal 驱动续跑（revision CAS）、agent teams、fs-observation（D2 计划）、present 交付物（D7 计划） | 来自 DSH 对齐计划，与 Pi 正交 |
| **不做** | 会话存储迁 JSONL、AppContext 架构级推翻重写、LSP、远程 MCP OAuth 之外的后台服务化 | 与既有决策记录一致（dsh_alignment §1.9、analysis §明确不做） |
---
## 六、迁移路径（每阶段以现有 600+ 测试 + 46 vitest 为门禁）
1. **Phase 1 – 接口抽取（无行为变化）**：SessionStore/ToolRegistry/ModelProvider/EventBus 四接口定义，chat.go 改为调用者。风险最低，`go test -race` + 现有竞态测试（H–N 组）直接护航。
2. **Phase 2 – EventBus + Wails 薄适配**：20 个事件改由核心发出、适配器翻译；subagent 落库职责移回核心（顺手修掉 P47 的结构性缺陷）。
3. **Phase 3 – RPC 适配器 + headless CLI**：新增 `cmd/dsd --mode rpc`；用 Pi 的分帧教训写协议层；加一个 Python 冒烟客户端做跨语言验证。
4. **Phase 4 – ResourceLoader 统一**：系统提示组装单点化；P29/P41 类回归测试（`useTools:false` 时指引仍注入）成为接口契约测试。
5. **Phase 5 – Extension Host 合并**：三条拦截管线合一；A5 修复上升为 Host 统一生命周期。
6. **Phase 6 – AppContext 收编单例**（方案 A）+ 前端状态机切片。
7. **Phase 7 – 文档勘正**：COMPOSABILITY.md/README 的绑定面、事件数、宣称边界同步到新形态——五透镜报告指出的"文档跑在代码前面"模式以制度收尾。
**风险控制**：全程不引入批量文件改名类操作（火绒启发式教训）；每阶段保持 `go vet / go test / -race / tsc / vitest / build` 六门全绿；RPC 阶段前先给核心补"无 UI 也能完整跑一轮"的集成测试（这正是 subagent 测试已经写过的形态，直接复用）。
---
## 七、重设计后的验证标准
对照 Pi 的四项判据验收：
1. **无头可运行**：`dsd --mode rpc` 在无窗口环境完成"prompt → 工具调用 → agent_settled → 消息落盘"，Python 客户端驱动（等价于 Pi 文档的 RPC 合同）。
2. **单一扩展点**：新增一个"拦截工具调用并改写参数"的能力，只需实现一个 `Extension`，不再同时碰 HookRegistry 与 ExternalPlugin 两套代码。
3. **单一语义路径**：grep 验证 FTS/LIKE 共用投影复检、fork/clone 共用 `forkSession`、undo/redo 共用前像编码（B3 已修一半，接口化后由类型强制）。
4. **中介完整性**：`GetTyped[T]` 至少有一个真实业务调用方，或单例清单在文档中降格声明——不再存在"测试里成立、生产里绕过"的灰区。
这四条做到，本项目就获得了 Pi 架构真正的核心优点——**核心与客户端解耦、扩展点收敛、语义单路径**——同时保住它在存储、安全、可逆性上已经建立的全部优势。
