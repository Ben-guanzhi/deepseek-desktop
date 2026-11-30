# 修补计划：对齐 DSH Harness（DeepSeek Desktop 的宿主产品）的差距

> 基于 2026-11-12 对本机安装的 DSH Harness v0.2.2-rc.1 的**实际产物分析**
> （`app.asar` 内 `dsh/package.json` 的 315 个 `@deepseek-ai/dsh-*` 模块清单 +
> 各模块打包后 `lib/index.js` 的实现体逐个阅读）。
> 与 [GAP_PLAN.md](GAP_PLAN.md)（对齐 OpenCode）互补：OpenCode 是**外部竞品**，
> DSH 是**本项目运行的宿主**——它的能力决定了「本项目作为其上的 GUI 客户端」的天花板
> 与「本项目作为独立产品」的差异面。
>
> **2026-11-17 更新**：本机已升级至 **v0.2.2-rc.3**（327 包）。基于 rc.3 产物的新一轮
> 对齐评估（goal 子系统、read-before-edit、present、create_worktree、重复工具劝导、
> 统一工具超时等 10 项核实）与 rc.1 计划项的形态校准见
> [DSH_ALIGNMENT_RC3.md](DSH_ALIGNMENT_RC3.md)（阶段 D 排期 ~6.5 天）。

---

## 0. 两个产品的定位差异（先讲清楚再谈差距）

| | DeepSeek Desktop（本项目） | DSH Harness |
|---|---|---|
| 形态 | 单 exe Wails GUI，Go 后端 | Electron 宿主 + **315 个 npm 模块**组成的 Cordis 插件生态 + 内嵌 Node 24.21 运行时 |
| 定位 | 独立 AI Coding Agent（Windows 桌面） | **通用 agent 宿主平台**：GUI 只是它的一个 client；另有 headless、CLI、ACP 协议、SDK |
| 技术栈 | Go + React | TypeScript + Cordis（控制反转容器）+ zod/schemastery |
| 会话存储 | SQLite（WAL+FTS5） | JSONL 逐条追加（带 4 代格式迁移）+ SQLite 查询引擎（两套并存） |
| 定制性 | 编译期固化 | **运行时插件装卸**（plugin-manager/market/inventory 全链路） |

**核心结论**：DSH 是「插件化 agent 平台」，本项目是「单体重度定制客户端」。
差距的本质不是「功能少」，而是**定制模型不同**：DSH 的每个能力都是一个可装卸的 Cordis 服务，
本项目把能力直接写进 Go。修补计划因此分两类：**值得搬的能力**（照做）与**不值得搬的机制**（明确不做）。

---

## 1. DSH 有、本项目没有的能力（核实自模块实现体）

### 1.1 Agent 团队与子代理（15 个模块，最大的一块）

| DSH 模块 | 能力 | 本项目现状 |
|---|---|---|
| `dsh-subagent`（139KB） | 完整子代理服务：委托深度控制、per-subagent provider/model 路由、附件传递 | 无 |
| `dsh-tool-subagent` / `tool-subagent-control` | 模型可见的 spawn/status/control 工具 | 无 |
| `dsh-experimental-agent-team` + UI + tool | **多 agent 协作团队**（不止一父一子） | 无 |
| `dsh-client-ui-subagent` / `settings-subagent` | 子代理的 UI 面板与设置页 | 无 |

**评估**：价值最高的一块。`GAP_PLAN.md` B2（subagent）已在计划中，但按 DSH 的实现深度
（团队协作、深度控制、路由），应把 B2 升级为两阶段：
**B2a** 单层子代理（spawn/status/result，复用 RunRegistry）——**已完成 2026-11-12**；
**B2b** 团队协作（agent-team，多个 subagent 共享一个目标的调度器）——**已完成 2026-11-12**（见 ANALYSIS §P48）。

### 1.2 PTC（Programmatic Tool Calling）——比 Code Mode 更进一步的形态

| DSH 模块 | 能力 |
|---|---|
| `dsh-ptc-runtime` / `ptc-runtime-node` | **模型写程序、宿主执行**：沙箱里只有宿主 async bindings，无 console/fs/net |
| `dsh-tool-executor-ptc` / `executor-native` | 两套执行器：PTC 与原生（逐个工具调用）可切换 |
| `dsh-workflow` + `dsh-tool-workflow` | workflow 引擎接缝（run/result 事件流） |

**评估**：`GAP_PLAN.md` B1（Code Mode）写的 goja 方案等价于 PTC 的 Node 后端。
DSH 的架构更好的一点是**双执行器可切换**——同一会话可在「逐个工具调用」与「程序化调用」间切换。
建议 B1 吸收：把执行器抽象为接口，原生路径是默认，PTC 路径按会话开关。

### 1.3 沙箱体系（7 个模块，Windows 专精）

| DSH 模块 | 能力 |
|---|---|
| `dsh-sandbox-policy` | 声明式沙箱策略 |
| `dsh-sandbox-windows-acl` | **Windows ACL 沙箱**：workspace-write/temp-write 两种 SID 授权 + **ACL 诊断 skill**（`registerAclDiagnosisSkill`） |
| `dsh-bash-sandbox` / `pwsh-sandbox` | 两个 shell 工具的沙箱化变体 |
| `dsh-fs-sandbox` | 文件系统层沙箱 |

**评估**：本项目的 containment 是**应用层路径校验**（`checkToolPath`）；DSH 是**OS 层 ACL**。
真实差距。Windows ACL 是本项目唯一 Windows 定位下**应该抄**的——它把「工具逃逸」从应用层 bug
降级为 OS 层不可能。**新增为计划项 A4**（见下）。DSH 甚至把「ACL 诊断」做成了一个 skill
（`ACL_DIAGNOSIS_SKILL`）——本项目 P37 的诊断技能可直接对标（本会话里用的
`diagnose-windows-sandbox-acl` skill 就是它的运行时形态）。

### 1.4 交互面（模型 ↔ 用户）

| DSH 模块 | 能力 | 本项目现状 |
|---|---|---|
| `dsh-tool-ask-user` + `dsh-user-questions` | **ask_user_question 工具**：模型提问、用户作答、支持 timed wait（-1 = 无限等） | 无（GAP_PLAN A1 的 question 工具对标此） |
| `dsh-client-ui-user-questions` | 问题的专用 UI（非 confirm 复用） | — |
| `dsh-tool-todo` | **todo 列表**：模型维护任务清单，`todo/write` 快照随会话持久化，UI 从事件渲染 | 无 |
| `dsh-plan-mode` | **计划模式**：启用时每个请求注入 guidance，`exit_plan_mode` 提交计划供用户审阅，`/plan off` 退出；沙箱与审批独立生效 | 无 |
| `dsh-goal` + `goal-round-driver` | **目标驱动多轮**：目标作为持久 rev 状态，每轮注入 `<goal_round> Objective/Round` 提示 | 无（本会话 harness 自身就在用它） |

**评估**：A1（question）确认对标 `ask_user_question`——但 DSH 多了 **timed wait**（模型可声明
等待时长，超时自动降级），值得吸收进 A1 设计。**todo 与 plan-mode 新增为 A5/A6**：
todo 是 coding agent 的事实标准（Claude Code/Pi/OpenCode/DSH 全有），本项目没有；
plan-mode 与 goal 是「长任务不跑偏」的机制，与 P4 并行天然互补。

### 1.5 终端与持久 shell

| DSH 模块 | 能力 |
|---|---|
| `dsh-terminal` + `terminal-bash` | **PTY 终端服务**（node-pty）：持久终端注册表、清理语义（`TerminalBackendCleanupError`） |
| `dsh-tool-bash-persistent` / `tool-pwsh-persistent` | **持久 shell 工具**：会话内保持 cwd/环境变量的 shell，而非每次 spawn |
| `dsh-client-ui-terminal` | 侧栏内嵌终端 UI |
| `dsh-shell-env` | 受信任的 `DSH_*` 环境变量注册表（每次执行注入） |

**评估**：本项目的 bash/powershell 是**每次 spawn**（cwd 固定、环境即父进程）。
持久 shell 的价值：`cd`、激活 venv、export 变量在后续调用仍生效——**长会话编码的真实痛点**。
**新增为计划项 A7**：按会话持久化一个 shell 进程（Windows 用 ConPTY 或简化为「记录 cwd+env、
每次重放」的低风险版本）。

### 1.6 压缩增强（对比本项目 P0-2）

| DSH 模块 | 能力 | 本项目现状 |
|---|---|---|
| `dsh-compaction-tool-result-pruner` | **工具结果修剪**：确定性移除**中间跨度**、替换为 `[... tool result middle pruned ...]` 标记——**不调 LLM**，零成本回收 | 无——本项目超限只整体截断（P1-3 spill） |
| `dsh-compaction-image-offload` | **图片卸载**：按「最旧优先」永久省略输入图片（assistant 节点排除），计索引含已卸载的 | 无 |
| `dsh-compaction-basic`（49.6KB） | 压缩引擎本体 + `tool-pairing` 配平（切点不拆 tool 对）+ `CONTEXT_WINDOW_EXCEEDED` 恢复 | P0-2 已对齐（切点规则一致） |

**评估**：tool-result-pruner 是**性价比最高的一块**——本项目 6 万行工具输出靠 spill 落盘，
但「历史里那些已经看过的中等长度输出」仍占窗口。确定性修剪（不调 LLM）应作为
压缩的**第 0 级**：先修剪、不够再 LLM 摘要。**新增为 A8**。image-offload 次之（本项目
图片附件用得少，暂缓）。

### 1.7 生态与分发

| DSH 模块/产物 | 能力 | 本项目现状 |
|---|---|---|
| `dsh-plugin-market` / `market-index` / `plugin-manager` + `client-ui-plugin-market` | 插件市场全链路：索引、装卸、推荐、UI | 无（DSH 插件装的是 DSH 生态的包） |
| `runtime/office-skills`（7 个） | **Office 技能**：docx/pptx/xlsx/recalculate/export-pdf/render + `office-to-pdf` | 无 |
| `runtime/cli` + `bin/node` | **自带 Node 24.21 + CLI**：宿主自带运行时，插件无需用户装 Node | 无（本项目单 exe 无依赖是优势） |
| `dsh-session-query-sqlite`（45KB） | **会话查询引擎**：read window、搜索游标、prepared cache、inspect 并发 | 本项目 FTS5 搜索已够用 |
| `dsh-schedule` + `tool-schedule` | **定时任务**：cron 式调度，模型可创建 | 无 |
| `dsh-jobs` + `tool-jobs` | **后台作业**：长任务后台化 | RunRegistry 只管 run，无任务概念 |
| `dsh-authorization` / `credentials` | 账号/凭据管理 | DSH 网关侧只读展示 |

**评估**：插件市场与 office-skills 依赖 DSH 生态本身，本项目作为独立产品**不搬机制**；
但 office 能力（docx/xlsx/pptx 读写）对中文办公场景价值高——**列为 C 阶段候选**
（纯 Go 方案存在：excelize/unidoc，但 license 与工作量需评估）。
`schedule`/`jobs` 与 flake-hunt/定时任务场景相关，列为 B4（低优先）。

---

## 2. 修补计划（合并 OpenCode 差距后的统一排期）

### 阶段 A：高价值低成本（合计 ~4 天）

| # | 项 | 对标 | 预估 |
|---|---|---|---|
| **A1** | `question` 工具（吸收 DSH 的 timed-wait 参数） | DSH `ask_user_question`、OpenCode `question` | 0.5 天 |
| **A2** | PDF 附件文本提取 + 大图缩放 | OpenCode read ≤20MiB | 1 天 |
| **A3** | `instructions` glob | OpenCode instructions | 0.5 天 |
| **A4** | **Windows ACL 沙箱**（workspace-write/temp-write SID 授权 + ACL 诊断 skill） | DSH `sandbox-windows-acl` | 1.5 天 |
| **A5** | **todo 工具**（`todo/write` 快照随会话持久化 + 侧栏渲染） | DSH `tool-todo`、Claude Code、Pi | 0.5 天 |
| **A6** | **计划模式**（`/plan` 开关 + 请求注入 guidance + `exit_plan_mode` 提交审阅） | DSH `plan-mode` | 1 天 |
| **A7** | **持久 shell**（低风险版：cwd/环境变量跨调用保持） | DSH `tool-bash-persistent` | 1 天 |
| **A8** | **工具结果修剪**（确定性中间跨度裁剪，压缩的第 0 级） | DSH `compaction-tool-result-pruner` | 1 天 |

### 阶段 B：高价值中成本（合计 ~12 天）

| # | 项 | 对标 | 预估 |
|---|---|---|---|
| **B1 ✅** | **Code Mode / PTC**：执行器抽象 + goja 后端（吸收 DSH 双执行器设计，**已完成 2026-11-12**，见 ANALYSIS §P46） | DSH `ptc-runtime`、OpenCode Code Mode | 3–4 天 |
| **B2a ✅** | **subagent 单层**：spawn/status/result + schema v13（**已完成 2026-11-12**，见 ANALYSIS §P47） | DSH `subagent`/`tool-subagent`、OpenCode subagent | 4 天 |
| **B2b ✅** | **agent 团队**（多子代理共享目标调度，**已完成 2026-11-12**，见 ANALYSIS §P48） | DSH `experimental-agent-team` | 3 天 |
| **B3 ✅** | 项目级 `config.jsonc`（白名单浅合并，**已完成 2026-11-12**，见 ANALYSIS §P49） | OpenCode 四级配置 | 1 天 |
| **B4 ✅** | `schedule`/`jobs`（定时与后台任务，**已完成 2026-11-12**，见 ANALYSIS §P50） | DSH `dsh-schedule`/`jobs` | 3 天 |

### 阶段 C：生态与外部依赖

| # | 项 | 理由 |
|---|---|---|
| C1 ✅ | 远程 MCP（OAuth/资源/提示）——**已完成 2026-11-13**，且与官方参考实现（server-everything / 官方 TS SDK）完成互操作联调（见 ANALYSIS §P52 补充） | 同 GAP_PLAN C1 |
| C2 ✅ | stdio 外部插件（把 P5-1 钩子暴露为 JSONL 协议，**已完成 2026-11-12**，见 ANALYSIS §P51） | 同 GAP_PLAN C2 |
| C3 | Office 文档能力（docx/xlsx/pptx） | DSH office-skills 对标；需评估纯 Go 库 license |
| C4 | 自动更新渠道 | 外部依赖（证书） |

### 明确不做

| 项 | 理由 |
|---|---|
| Cordis 容器/插件装卸机制 | 结构性：本项目单体重度定制是优势，315 模块的运行时组合成本不匹配 |
| JSONL 会话格式（4 代迁移） | SQLite+WAL+FTS5 已够，迁移链是 DSH 生态的兼容负担 |
| 多端 / Electron / Hono / Effect | 同 GAP_PLAN |
| LSP | OpenCode V2 也没有 |
| liveshare / speech-to-text / voice-input / cot-translation | DSH 实验特性，场景未验证 |
| ralph / forge / auto-review | DSH 实验特性 |

---

## 3. 与既有原则的一致性（每项的落点检查）

| 新增项 | degrade-not-block | append-only | 计量=实际发送 | 权限语义 | 状态归属 |
|---|---|---|---|---|---|
| A1 question | 超时返回「未回答」给模型 | 问题与答案随会话 | 问题计入 | 不弹权限框 | 走确认队列（现成） |
| A4 ACL | 诊断 skill 降级为报告 | 授权记录持久化 | — | **OS 层替代应用层** | grant 走文件 |
| A5 todo | 拒绝非 agent 调用 | `todo/write` 快照随会话 | 清单文本小 | 不弹 | 随会话（无全局 state） |
| A6 plan | `/plan off` 随时可退 | guidance 不写历史 | 计入 | 独立于审批 | per-agent 状态走 DB |
| A7 持久 shell | spawn 失败降级为一次性 | — | — | **cwd 持久≠越权**（containment 仍按 workspace） | shell 进程按会话 |
| A8 修剪 | 失败跳过修剪 | 标记写入历史 | **修剪后重算** | — | — |
| B1 PTC | 脚本超时/错误→模型收到 | 脚本随消息 | 内部调用各自计量 | **每次内部调用穿钩子+权限** | 沙箱状态随调用 |
| B2a subagent ✅ | spawn 失败→错误返回 | 子会话是新树 | 各自计量 | worktree 隔离 | 父子关系走 DB schema v13（运行时状态按会话隔离在内存） |

---

## 4. 验收方式（沿用既有设施）

- A1/A5/A6/A7：新增 `scripts/interaction-test.ps1`（复用 `lib/ui-harness.ps1`），
  断言 question 的按钮组渲染、todo 清单渲染、plan guidance 注入、持久 shell 的 cwd 保持。
- A4：`scripts/acl-test.ps1`——workspace 外写入被 OS 拒绝（不是应用层报错）+ ACL 诊断 skill 可用。
- A8：Go 单测（修剪确定性、配平、标记格式）+ `combo-test.ps1` 增加「修剪后压缩仍正确」断言。
- B1：`scripts/ptc-test.ps1`——脚本内并行调 3 个工具，断言单轮完成。
- B2a：**Go 测试替代实机脚本**——`subagent_test.go` 12 例覆盖 spawn → running → done/失败/取消 → 结果回收，另有单层约束（mock 网关截获 tools）与 `subagent:settled` 事件。实机 UI 自动化脚本未做（见 ANALYSIS §P47 的如实记录）。
- 全部完成后重跑 §P34 七项验收。
