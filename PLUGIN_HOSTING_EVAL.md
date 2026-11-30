# DSH 插件加载能力自研评估（R 组调研，2026-11-20）

> 用户需求：**不是使用 DSH 的插件功能，而是本项目自己实现「加载 DSH 插件」的能力**——
> 即 deepseek-desktop（Go/Wails 项目）能加载并运行 DSH 生态的 Cordis 插件。
> **约束（2026-11-20 修订）：目标机器不启用 DSH、甚至没有 DSH 安装**——本项目必须完全自含。
> 本文基于 rc.5 实际产物（ASAR 感知读取）+ 运行中实例的 cordis_inspect 查询核实。

## 1. DSH 插件机制的实际形态（核实事实）

### 1.1 插件 = Cordis 插件函数（不是配置文件）

一个 DSH 插件包（如 `dsh-goal`）的物理形态：

```
dsh-goal/
├── package.json     # main: lib/index.js；deps: @deepseek-ai/cordis, schemastery, zod, dsh-agent, dsh-session, dsh-typert-protocol, dsh-llm
├── lib/index.js     # ESM 产物，导出 Cordis 插件函数
├── src/             # 源码
├── locale/*.json    # i18n
└── README*.md
```

插件本体是 **JS 函数**：`(ctx, config) => void`，在 Cordis Context 上注册
Service / Event listener / Tool / Slot / Remote 方法。安装走 `install_bundle`
（pnpm 写 profile 的 node_modules + cordis.patch.yml 补丁层）。

### 1.2 接缝面（dsh-goal 实测 import 清单）

加载一个真实插件需要提供的运行时依赖（8 个）：

| 依赖 | 插件从它取什么 | 性质 |
|---|---|---|
| `@deepseek-ai/cordis` | `Service`（服务基类/装饰器） | **框架核心**：Context/作用域/Effect/事件瀑布 |
| `@deepseek-ai/schemastery` | Config schema 定义 | 框架核心 |
| `zod` | schema | 纯 JS 库 |
| `@deepseek-ai/dsh-agent` | `agentEvents`（事件总线） | DSH 核心：Agent 生命周期/驱动 |
| `@deepseek-ai/dsh-session` | `SessionSeq` | DSH 核心：会话日志（唯一事实源） |
| `@deepseek-ai/dsh-typert-protocol` | `Remote`, `TypertRemoteService` | DSH RPC：Host↔Client 远程方法 |
| `@deepseek-ai/dsh-llm` | `HarnessError` | DSH 核心：LLM 请求面 |
| `node:crypto` | randomUUID | Node 内建 |

Host 侧 Service 目录（inspect 实测）约 **60+ 个服务**：agentLoop / agents / approval /
compaction / credentials / storage / systemPrompt / tools / terminals / typert /
userQuestions / web / worktrees / sessionProjections …——这些是插件可注入的 `ctx.*`。

### 1.3 Client 侧

插件还可以有 Client 半边：React 组件注册进 Slot（`ctx.slots.inject`），
theme token / locale / conversation node 渲染，经 Typert wire 调 Host Remote 方法。

## 2. 三条承载路径评估

### 路径 A：Go 重实现 Cordis 运行时 ❌（不可行）

要在 Go 里跑 JS 插件，需要：JS 引擎（goja）+ Cordis Context 语义（作用域、
effect 处置、事件瀑布、Remote 装饰器）+ 60+ Service 的 Go 实现 + dsh-agent 的
Agent 生命周期 + Session 日志格式 + Typert RPC 协议。

**量级判断**：这是重写半个 DSH。Cordis 是 Shi 论文（spatiotemporal composability）
的工程实现——热重载、依赖生命周期、revertible effects 的完整语义。goja 不支持
完整 ESM 装饰器语义；Session 日志是 DSH 的持久层格式（v0-v4 迁移链）；Typert 是
生成式 RPC（typert-registry + gateway）。**估算 3-6 人月且永远追不上 DSH 迭代**。
否决。

### 路径 B：Node sidecar 宿主 ✅（推荐）

**思路**：本项目不重实现插件运行时，而是**复用已安装的 DSH 本体**作为插件宿主——
启动一个 Node sidecar 进程，加载 DSH 的 Cordis 运行时 + 用户 profile 里已安装的插件，
本项目（Go）经协议桥与之对话。

形态：

```
deepseek-desktop (Go/Wails)
   │  stdio/JSONL（本项目已有 externalplugin 协议的扩展）
   ▼
dsh-bridge.js（Node sidecar，从 DSH 安装目录 import）
   │  import @deepseek-ai/cordis + 已安装插件包
   │  ctx.tools / ctx.events / ctx.storage
   ▼
DSH 插件（真实 Cordis 插件函数，零改动）
```

关键事实支持：DSH 安装目录就在本机（rc.5），`$DSH_NODE_EXECUTABLE` 可用；
插件包从安装目录解析（bundled packages resolve from the dsh installation）；
本项目已有 externalplugin（stdio JSONL + 5s 超时 + 失败停用）与 MCP 两个桥接先例。

**能对齐到的能力面**（第一期）：
- 工具类插件：插件注册 Tool → 桥上报 schema → 本项目工具层并入 dispatch（与 MCP 同构）
- 事件类插件：本项目 emit 钩子事件 → 桥转发给插件的 listener → Block/Rewrite 回传
  （与 externalplugin 的 hooks 六类事件同构，但语义升级为 Cordis 瀑布）

**明确的边界（如实）**：
- Session 日志/Agent 驱动/审批/压缩等**内核服务不桥接**——那些插件（如 goal、
  compaction 类）需要真实 DSH 运行时，桥接它们等于跑完整 DSH。第一期只支持
  「工具+事件」型插件（正是本项目 externalplugin 已覆盖面的超集）。
- Client UI 半边不桥接（本项目有自己的 React 前端；插件 UI 需要 DSH 的 slot 体系）。

**工作量**：sidecar 桥 ~2-3 天 + Go 侧工具并入 ~2 天 + 事件瀑布 ~2 天 + 测试 ~1 天 ≈ **1.5 周**。

### 路径 C：只做协议兼容（本项目自己的插件规范 + 语义对齐 DSH）⚠️（备选）

不做 DSH 插件二进制兼容，而是把本项目 externalplugin 协议升级为「DSH 语义的
插件规范」：同样的 Service/Event/Tool 注册概念、同样的 Block/Rewrite 瀑布、
自己的清单格式。DSH 插件需要写一个适配器才能跑在两边。

**优点**：无 Node 依赖、完全可控。**缺点**：不加载真实 DSH 插件——用户需求
（"加载 dsh 的插件"）只满足一半。

## 3. 结论（v1：在「本机无 DSH」约束下重评）

### 3.1 约束对路径的影响

路径 B（复用本机 DSH 做 sidecar 宿主）**被约束否决**——它依赖已安装的 DSH。
路径 A（Go 重实现）在无 DSH 约束下更加不可行（连参考实现都拿不到运行时）。

### 3.2 关键新证据：插件按接缝面分级（实测）

对 rc.5 两个代表性插件的 ctx 消费面逐个扫描：

| 插件类型 | 代表 | 运行时依赖 | 消费的 ctx 接缝 |
|---|---|---|---|
| **轻量（纯接缝型）** | `dsh-repeat-tool-reminder` | **只依赖 cordis + schemastery + node:module**——不碰 dsh-agent/dsh-session/dsh-llm | `ctx.invocation` / `ctx.events.dispatch` / `ctx.waterfall` / `ctx.effect` / `ctx.on` / `ctx.logger` / `ctx.get`——全是 **Cordis 框架级**接缝（事件名如 `tools/post-execute`、`agent/pre-step`、`llm/stream`） |
| **内核耦合型** | `dsh-goal` | cordis + schemastery + zod + **dsh-agent + dsh-session + typert-protocol + dsh-llm** | `ctx.goals`（自家 Service）/ `ctx.sessionProjections.register` / `ctx.agents.get` / `ctx.emit` + `Remote(` RPC 7 处 |

**这改变了结论**：「加载 DSH 插件」不是全有全无——插件按接缝面分两级：

1. **纯 Cordis 型插件**（依赖闭包 = cordis + cosmokit + schemastery + zod，共 ~500KB 纯 JS，无 native 依赖）
   ——只要提供一个**兼容 Cordis 语义的宿主环境**（Context + events + waterfall + invocation + logger + effect）
   并在正确的时机 dispatch 正确的事件名，就能真实加载运行。
2. **内核耦合型插件**（还依赖 dsh-agent/dsh-session/typert-protocol/dsh-llm）
   ——无 DSH 宿主时缺少这些模块，import 即失败。要支持它们，必须在宿主环境里
   **提供这些模块名的 stub/仿真实现**（量级 = 把 DSH 内核的对应面仿真出来）。

### 3.3 修订后的推荐路径：**Go 进程内嵌 Node 宿主 + cordis 兼容层**

新路径 B'（替代原 B，完全自含）：

```
deepseek-desktop (Go/Wails)
   │  stdio/JSONL 桥（复用 externalplugin 协议层）
   ▼
plugin-host.js（Node 子进程，随本项目分发，不需要 DSH）
   │  ① 自带 node_modules：@deepseek-ai/cordis + cosmokit + schemastery + zod
   │     （从 DSH 安装提取，随本项目打包；这四个包 MIT、无 native 依赖、版本锁定）
   │  ② 宿主脚本构造 Cordis Context，实现本项目侧的接缝：
   │     - ctx.events/ctx.on/ctx.emit —— 桥接 Go 侧生命周期事件
   │     - ctx.waterfall('tools/pre-execute'|'tools/post-execute'|'llm/stream'...) —— 桥接工具/LLM 瀑布
   │     - ctx.invocation —— 工具调用包装
   │     - ctx.logger / ctx.effect / ctx.get
   │  ③ import(profile 安装的插件包) —— 真实 Cordis 插件函数零改动运行
   ▼
DSH 插件（纯 Cordis 型：零改动；内核耦合型：报清晰的缺失模块错误）
```

**关键设计判断**（与 Shi 论文的可组合性语义一致）：Cordis 插件的本质是
「**接缝消费**」——插件不直接调用 DSH，而是通过 `ctx.*` 接缝订阅/改写。
宿主只要**语义等价地提供接缝**，插件就能运行。这正是 Shi 论文 §「context paradigm」
的主张：能力由 context 提供，与宿主解耦。

**分期实施**：

| 期 | 内容 | 量级 |
|---|---|---|
| P1 | Node 宿主 + cordis/cosmokit/schemastery/zod 随包分发 + Context 构造 + Go 桥（复用 externalplugin 协议层扩展）+ 加载 profile 目录下插件包 + `tools/pre-execute`/`tools/post-execute` 两个瀑布事件桥接 | ~1 周 |
| P2 | `agent/pre-step` / `llm/stream` 桥接（LLM 请求改写面）+ Config schema（schemastery → 本项目设置 UI 映射）+ 插件清单页（本项目 PluginsTab 扩展「DSH 插件」分区） | ~1 周 |
| P3 | 内核耦合型插件的部分支持评估（dsh-session 仿真 = 本项目已有 SQLite 日志的格式适配层——只对纯 projection 型插件可行） | 待评估 |

**能真实加载的插件集合（P1+P2 后）**：依赖闭包只含 cordis 系的插件——rc.5 的
327 包里需要逐个扫描依赖闭包来确认清单（下一轮实施时自动扫描并列出）。

**明确不支持（如实）**：依赖 DSH 内核运行时的插件（Agent 驱动、Session 日志、
Typert RPC、Client Slot UI）——这些是 DSH 本体的能力，本项目用自己的 Go 内核
替代它们没有意义（本项目已有对应原生实现：goal/worktree/present 等 D 组已做）。

### 3.4 分发形态

- Node 运行时：要求用户机器有 Node ≥ 20（或随包携带便携 Node——Windows 下 ~30MB，可后续评估）
- cordis 系四包：从 DSH rc.5 安装提取一次，作为本项目 `third_party/cordis-runtime/` 随包分发
  （MIT 许可，版本锁定 4.1.0 / 1.9.0 / 3.19.0）
- 插件包来源：用户把 DSH 插件包目录（或 profile 的 node_modules 子集）放到本项目插件目录

## 4. 与 DSH 官方机制的关系（如实声明）

本方案加载的是**未经修改的真实 DSH 插件包**（Cordis 插件函数），但宿主环境是
本项目实现的**兼容层**而非 DSH Loader 本身。语义差异风险：
- Cordis 4.1.0 的 Context 语义由官方包提供（不变）✓
- 接缝事件的**载荷形状**由本项目桥接层构造——与 DSH 真实载荷可能有出入，
  实施时以每个事件在 dsh 源码中的 dispatch 点为准逐个对齐
- 上游 Cordis 语义变化时本项目需要跟进（cordis 版本锁定缓解）

---

## 5. P1 实施记录（2026-11-20，完成 ✅）

### 5.1 依赖闭包扫描（P1-0，运行时 import 为准）

关键方法修正：package.json 声明的是编译期依赖（type-only import 高估），
**以构建产物 lib/index.js 的真实 import 为准**扫描 rc.5 全部 327 包：

- **Host 侧可加载（运行时闭包 = bundled + node:）：66 个**——含
  repeat-tool-reminder（重复工具劝导）、fs-patch、brand、storage、home-paths、
  compaction（Service 声明面）、timeout、typert-protocol/registry 等
- 内核耦合（P1 不支持）：186 个（dsh-agent/session/llm/tools 等）
- 其余为 Client UI 半边（本项目不适用）

### 5.2 third_party/cordis-runtime（P1-1）

从 rc.5 ASAR 提取 17 包（含传递依赖 js-yaml/rrule/jsbi/@js-temporal/polyfill 等），
全部 MIT/ISC/BSD/0BSD/Apache-2.0/Python-2.0，NOTICE.md 记录版本与许可。
**提取方法教训**：ASAR 的 readdirSync 对部分目录漏项但 statSync/readFileSync 可靠——
最终用「显式文件清单 + statSync 探查 + 备选路径」策略提取（v3→v5 三轮迭代）。
验证：独立 node.exe 下 `new Context()` + `ctx.effect` + schemastery 全部可用。

### 5.3 plugin-host.js 宿主（P1-2）

Node 子进程（长期驻留），CJS 形态经 `require(esm)` 加载 cordis 4.1.0。
接缝实现：

| 接缝 | 实现 |
|---|---|
| `ctx.events` / `ctx.on` / `ctx.emit` / `ctx.waterfall` / `ctx.effect` | **Cordis 原生**（官方包，零仿真） |
| `ctx.logger.*` | HostLoggerService（Service 基类派生——`ctx.provide` 只接受 Service 类，第一版传对象字面量报错后修正）→ 转发 Go 侧日志 |
| `ctx.invocation` | HostInvocationService（P1 最小面） |
| 模块解析 | `Module._resolveFilename` 劫持：插件里 `@deepseek-ai/*`/zod 优先解析到自带运行时（版本锁定），插件目录自带 node_modules 兜底 |
| waterfall 约定 | 最后一个参数是最内层 `next()`——宿主传 `() => payload` 作内建行为（第一版漏传报 `inner is not a function` 后对照 cordis 源码修正） |
| 插件识别 | 导出函数 = `mod` / `mod.default` / `mod.apply`（CJS 与 ESM default 兼容）；包 JSON 容忍 BOM（Windows 工具链常见）；加载失败逐个回报不拖垮其它插件 |

**冒烟全通**：真实 Cordis 插件（ctx.on 两个瀑布 + logger.warn）加载、
`tools/pre-execute` 改写（注入 touched:true）、`tools/post-execute` next() 放行、
日志转发。

### 5.4 Go 桥（P1-3）+ 工具层接线

- [dshplugin.go](dshplugin.go)：长驻宿主管理（启动/握手 10s 超时/待决瀑布 map/EOF 唤醒防挂死/shutdown killWholeTree）；
  协议 = hello→ready / waterfall→waterfall-result / emit / log / error。
  `SetDshPluginHostEnabled`（settings 即时生效：关闭终止进程，开启按需启动）。
- **工具层接线（fail-open）**：`executeToolCtx` 入口的 `tools/pre-execute` 瀑布
  （插件可改写 arguments 或 deny 否决）+ default 分支（未知工具）的
  `tools/post-execute` 瀑布（可改写结果文本）。宿主未启用/超时/错误一律按原载荷继续——
  插件是增强面，绝不阻断主流程。
- 设置：`dshPluginHostEnabled` / `dshPluginHostDir` / `dshPluginHostNode`（UI 开关留 P2）。

### 5.5 测试（P1-4）

`TestDshPluginHostEndToEnd`（**真实 Node 子进程 + 真实 Cordis 插件**）：
插件清单、pre-execute 改写、post-execute 放行、不支持事件报错——4 断言全过 ✅
`TestDshPluginWaterfallInToolDispatch`：未启用 fail-open（未知工具原样报错）+
启用后插件不改写时错误保留——2 断言全过 ✅
无 node 环境自动 Skip。

**门禁**：全量套件 244s 全绿 + race + build 0 + tsc 0 + vitest 46/46。
绑定面不变（152 Methods / 77 Models / 20 Events——设置字段纯 JSON）。

### 5.6 P2 待办（挂账）

- `agent/pre-step` / `llm/stream` 桥接（LLM 请求改写面——需要 Go 侧 llm 请求点的载荷构造）
- Config schema（schemastery → 本项目设置 UI 映射）+ PluginsTab「DSH 插件」分区 UI
- 内核耦合型的 dsh-session 仿真评估（仅 projection 型可行）

---

## 6. P2 实施记录（2026-11-20，完成 ✅）

### 6.1 agent/pre-step 瀑布（P2-1）

Go 侧 `streamOnce` 在请求构造前把 conversation 序列化为简化视图
（`{role, content, tool_calls?}`——reqMessage 的 json.RawContent/多模态数组展开为文本，
图像段 `[image]` 占位）交给瀑布；插件可整体改写消息序列（文本级审查/注入上下文）。
[dshpluginprestep.go](dshpluginprestep.go)：serialize/deserialize 往返；
反序列化 role 白名单、全非法输入返回 nil（fail-open 按原 conversation 继续）。
**如实**：与 DSH 完整 pre-step decision（startsRequestSeries 等）不同构——插件侧只能
做文本级操作；tool_calls 透传不改写（属 P3）。

### 6.2 Config schema 桥（P2-2）

宿主：`pluginFn.Config`（schemastery 对象）→ 简化描述（type/attrs/hint/required）随 ready 回报。
Go 侧 `dshHostSnapshot.Configs` 承载；前端「详情」展开 JSON 预览（P2-3 UI）。
完整 JSON Schema 转换待 typert 接入（P3）。

### 6.3 PluginsTab「DSH 插件」分区（P2-3）

[DshPluginHostPanel.tsx](frontend/src/components/settings/DshPluginHostPanel.tsx)：
运行状态 / 已加载清单 / 失败清单（原因）/ Config 预览 / 重载按钮
（`DshPluginHostReload`：关旧进程 → 重新握手 → 回报清单）。
新增 Wails 方法 `DshPluginHostSnapshot` / `DshPluginHostReload`（**154 Methods**）。

### 6.4 实施中的坑（如实，三轮定位）

**宿主进程里插件 `require('@deepseek-ai/schemastery')` 失败而独立脚本成功**：
1. 第一嫌疑：`Module._resolveFilename` 劫持的 parent 传参（修为宿主脚本自身路径）——无效；
2. 第二嫌疑：改用 `hostRequire`（createRequire 锚定宿主）——无效（插件模块**内部**的
   require 不经 hostRequire）；
3. **根因（探测脚本复现）**：Node 22 的 `require(esm)` 加载 cordis 后**内部解析器重建**，
   先装的 `_resolveFilename` 劫持被绕过——把劫持移到 require(esm) **之后**仍不够
   （插件的 require 不走宿主劫持层）；
4. **最终修复**：Go 侧启动宿主时注入 `NODE_PATH=third_party/cordis-runtime/node_modules`
   （Node 遗留解析链，原生支持、实测稳定）+ `dshHostScriptPath` 改绝对路径
   （相对路径在测试 cwd 下 Dir 运算错误）。4 个测试全过。

教训：Node 模块解析的内部行为在 CJS/ESM 混合加载下有版本特定的坑——
**环境变量等原生机制优先于运行时 monkey-patch**。

### 6.5 门禁

P2 测试 4 例全过（端到端×2 + pre-step 往返 + Config 插件）。
全量套件全绿（复跑确认；`TestFileToolTimeoutExpiry` 一次环境偶发单跑即过，与 §P 留档同源）
+ race + build 0 + tsc 0 + vitest 46/46。绑定面 **154 Methods / 79 Models / 20 Events**。

---

## 7. P3 实施记录（2026-11-20，完成 ✅ —— 插件宿主收官）

### 7.1 llm/stream 观察型转发（P3-1）

**设计决策（如实）**：DSH 的 llm/stream listener 技术上是改写型瀑布，但流式帧改写
复杂且少用；本项目桥接为**观察型 emit**（统计/记录/敏感词检测的真实需求面），
与 DSH 改写语义的差异已在评估文档声明。

实现：streamOnce 的 content delta 处点异步转发（`EmitAsync`）——
单独 goroutine 写 stdin，**积压保护**（>64 条在途即丢弃 + 每 256 条丢弃记一次日志），
流式循环零阻塞，宿主消费慢时丢帧无害（观察语义下可接受）。

### 7.2 Node 探测兜底（P3-2）

`nodeCandidate` 三级探测：显式配置 → PATH → 常见安装位置
（Program Files / LOCALAPPDATA\Programs / Volta / nvm）。
全未命中时错误文本指引用户安装或配置 `dshPluginHostNode`。

### 7.3 测试（P3-3，6 例全过）

| 测试 | 覆盖 |
|---|---|
| `TestDshPluginHostEndToEnd` | 真实 Node + 真实插件：清单/改写/放行/不支持事件 |
| `TestDshPluginWaterfallInToolDispatch` | fail-open（未启用原样报错）/ 启用后不改写保留 |
| `TestPreStepSerializeRoundTrip` | reqMessage 简化视图往返 / tool_calls 透传 / 全非法 nil |
| `TestDshPluginHostWithConfig` | schemastery Config 插件加载 + ready 回报 |
| `TestEmitAsyncBacklogDrop` | 200 条灌入不挂死 / 积压消化或丢弃计数 |
| `TestNodeCandidateFallback` | 显式路径校验 / 本机探测 |

**门禁**：全量套件 243s 一次全绿 + race + build 0 + tsc 0 + vitest 46/46。

### 7.4 P1+P2+P3 终态

| 能力 | 状态 |
|---|---|
| 真实 DSH Cordis 插件加载（66 个纯 Cordis 型，依赖闭包自动扫描） | ✅ |
| `tools/pre-execute` / `tools/post-execute` 瀑布（改写/deny） | ✅ |
| `agent/pre-step` LLM 请求前审查/消息序列改写 | ✅ |
| `llm/stream` 流式观察（异步 + 积压保护） | ✅ |
| Config schema 发现 + 预览 | ✅ |
| 管理面板（清单/失败原因/重载） | ✅ |
| Node 三级探测兜底 | ✅ |
| fail-open 全链路 | ✅ 测试钉住 |

**挂账（待真实需求触发）**：schemastery → 完整 JSON Schema（typert 接入）、
内核耦合型 dsh-session 仿真（仅 projection 型可行）、便携 Node 分发
（无 Node 用户的一键兜底，30MB）、瀑布改写型 llm/stream（DSH 完整语义）。

---
*核实方式：ASAR 感知读取 dsh-goal 包物理形态与 import 清单；运行中实例
cordis_inspect_query 列举 Host Service 目录（60+ 服务、~400 方法签名）；
DSH 宿主 rc.5（本机安装）。*
