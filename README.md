# DeepSeek Desktop

基于 **Wails v3 + Go + React/TypeScript** 的 **AI Coding Agent**（Windows 桌面，单 exe）。

> **定位**：交付物是**对代码库的实际改动**，必须支持 **可 diff 评审**、**可 undo**、**可并行多 agent**。
> 现状（2026-11-13）：① 能改代码 ✅（10 内置工具（含 `powershell`）+ MCP 动态工具（local stdio + 远程 Streamable HTTP + OAuth），语义移植自 [Pi](https://github.com/earendil-works/pi)）；
> ② 可 diff 评审 ✅；③ 可 undo ✅（快照 + 撤销栈 + /redo）；④ 可并行 ✅（每会话 run 注册表 + worktree 隔离）。
> 四支柱之外另有：会话分支（/tree + /fork + /clone）、上下文压缩、自动重试、排队消息、**question / todo 工具**、
> **Code Mode（JS 沙箱批量调工具）**、**后台子代理 + agent 团队**、**定时任务**、**外部插件（stdio JSONL）**、
> Skills、声明式权限、项目信任、AGENTS.md、**项目级 config.jsonc**、Prompt 模板、每请求 token/费用、自动更新签名机制。
> **GAP_PLAN 阶段 A/B/C 全部收官**（A1–A8、B1–B4、C1–C2；C3 browser 维持「明确不做」）。
> **后续演进**：对齐 OpenCode 的剩余差距见 [GAP_PLAN.md](GAP_PLAN.md)；
> 对齐宿主产品 **DSH Harness** 的差距与修补计划见 [DSH_GAP_PLAN.md](DSH_GAP_PLAN.md)
> （基于 v0.2.2-rc.1 实际产物 315 个模块的核实分析：沙箱 ACL、todo/plan/goal、PTC、subagent 等；
> **2026-11-17 基于 rc.3（327 包）的新一轮对齐评估见 [DSH_ALIGNMENT_RC3.md](DSH_ALIGNMENT_RC3.md)**）。
> 转型历程见 [ROADMAP.md](ROADMAP.md)，与 Pi / OpenCode 的差异分析见
> [PI_COMPARISON.md](PI_COMPARISON.md)、[OPENCODE_COMPARISON.md](OPENCODE_COMPARISON.md)。

## 功能

- ✅ 多轮对话，流式输出（SSE 实时渲染）
- ✅ 支持 `deepseek-chat` 与 `deepseek-reasoner`（R1），显示思维链
- ✅ **本次 R1 深度思考**：发送时可临时切换 `deepseek-reasoner`（发送框勾选），仅本次请求生效，不影响全局设置（经 `AppContext` 隔离层 + 右偏拦截器实现）
- ✅ **Markdown 渲染 + 代码高亮**（GFM 表格、代码块语法高亮）
- ✅ **会话持久化**：左侧会话列表，支持新建 / 切换 / 删除，首条消息自动命名，重启不丢
- ✅ **消息级操作**：复制 / 删除任意单条消息；助手消息支持「重新生成」（回退历史重新调用模型）
- ✅ **会话管理增强**：侧边栏搜索、会话重命名（双击标题或点 ✎）、置顶（📌，置顶项排序优先）
- ✅ API Key 本地设置（保存于 `%AppData%/deepseek-desktop/config.json`，权限 0600，不上传）
- ✅ 自定义 API 地址（兼容 OpenAI 接口网关）
- ✅ **DSH 网关接入（dsh-providers-hub）**：检测到本地 OpenAI 网关（默认 `http://127.0.0.1:8326/v1`）时自动路由经网关，模型目录/API Key 由网关处理；网关不可达时回退直连。勾选"本次 R1"在网关模式下映射为 `reasoning_effort=high`。可在设置中关闭（`使用 DSH 网关`）。
- ✅ **DSH 插件自由安装**：设置 → 插件，列出市场注册表（`.dsh-market`）与已安装插件，支持安装/卸载/启停 `dsh-providers-hub` 等插件（经 `pnpm` 维护 DSH profile 的依赖与 `dsh.profile.bundles`）。
- ✅ **多工作区（参考 DSH workspace 模型）**：按磁盘目录组织多个工作区，每区多个会话；会话支持**归档/置顶**，工作区可新建/重命名/删除（级联删除其会话）。
- ✅ **DSH 账号池展示（参考 DSH jet-hub）**：设置 → 通用，展示 DSH 多 provider 账号池（trae/minimax/qoder/…）与额度/过期状态（只读，账号由 DSH 插件管理）。
- ✅ **DSH 信用/用量展示（参考 DSH auto-checkin + codearts-usage）**：设置 → 通用，展示 DSH 自动签到/信用领取状态（各渠道"已领/无接口/需手动"）+ 最近 7 天用量（请求/token/缓存/推理，按天聚合 + 模型明细）（只读）。
- ✅ **每请求 Token 计量（P0-4，schema v9）**：请求携带 `stream_options.include_usage`，从最后一个 chunk 提取 usage（含 `cached_tokens`/`reasoning_tokens` 明细）；发 `chat:usage` 事件并随 assistant 消息持久化（`usage_json`），导出/导入保真。composer 显示 `↑1.2k ↓340` 与会话累计 `ΣN`，助手消息脚注显示 `120 in · 34 out`；provider 不返回 usage 或返回**全零占位**（实测 DSH 网关 `miaoshou/LongCat-2.5`）时静默跳过（不落库、不显示）。**落盘以同步绑定 `GetLastUsage` 为准**（异步事件晚到不丢数据）；实机端到端对话已验证该链路（`ANALYSIS.md` §P14）。
- ✅ **费用估算（P0-5，本地定价表）**：在 token 计量之上按**每百万 token 单价**折算金额——消息脚注 `1663 in · 69 out ≈$0.000969`，composer 会话累计带金额。单价来自应用数据目录下**可自行编辑**的 `pricing.json`（首次运行写出示例表，改完 `ReloadPricing()` 或重启生效），规则支持精确 ID / 前缀通配 `deepseek-*` / 兜底 `*`，匹配优先级「精确 > 最长前缀 > 兜底」。**三条诚实边界**：① 匹配不到规则或单价为 0 时**不显示金额**（绝不显示 `0`，因为 `0` 会被读成免费）；② 金额一律标注为**估算**（线性折算，不含真实计费阶梯/最低消费）；③ 缓存命中价未配置时按**全价**计（保守，不低估）。实机验证见 `ANALYSIS.md` §P21 与 `.verify_cost.png`。
- ✅ **Prompt 模板斜杠命令（P3-3 补遗）**：composer 输入 `/` 弹出模板 + `/undo` `/redo` 提示，`/<模板名> [参数]` 展开后回填输入框（可再编辑再发），项目模板覆盖全局。
- ✅ **跨改动缺陷审计（P13）**：修复 3 个真实缺陷 —— ① `usageInfo`/`ChatUsageEvent` 类型混淆靠 `as` 强转骗过 tsc 导致 UI 崩溃；② usage 异步事件与落盘竞态；③ 权限三态改造残留的「`always` 二次弹框」。详见 [ANALYSIS.md](ANALYSIS.md) §P13。
- ✅ **声明式权限规则 + 三态审批（P3-1）**：有序规则表 `{action, resource, effect}`（最后一条匹配生效，无匹配默认 ask——规则文件缺失时行为与旧版完全一致）。动作 `read`/`edit`/`shell`/`glob`/`grep`/`skill`；资源通配符 `*`/`?`，shell 以 `*` 结尾同时匹配裸命令，Windows 路径归一（`\`→`/`+小写）。**shell 扫描器**把 `&&`/`;`/`|` 复合命令拆成子命令逐条求值，动态求值（`$()`/反引号/`eval`/`Invoke-Expression`）与未闭合引号 **fail closed**。确认框升级为**仅本次 / 总是允许 / 拒绝**——「总是允许」持久化为 allow 规则（语义检查保证**永不覆盖显式 deny**）；「拒绝」连带清空同轮其它待确认。设置 → 权限可增删/排序/编辑规则。
- ✅ **项目信任（P3-2）**：绑定目录首次作为工具根时弹信任条（信任/暂不），决策按规范化目录持久化到 `trust.json`（Windows 大小写不敏感），可稍后修改。
- ✅ **AGENTS.md 分层指引 + instruction globs（P3-3 / P41）**：从工作区向上收集 `AGENTS.md`（最近者优先、单文件 ≤2MiB、空文件跳过），并追加 `instructionGlobs` 命中的文件（`docs/*.md`、`spec/**/*.md`——**自实现 `**` 递归**，Go 的 `filepath.Glob` 不支持）。共用 5 个文件预算；含 `..` 的 glob 直接跳过（防逃逸）。配置：`config.json` 的 `instructionGlobs`。
- ✅ **Prompt 模板（P3-3）**：`<工作区>/.deepseek-desktop/prompts/*.md` 与全局目录（项目覆盖全局），frontmatter `description`；Pi 语法 `$1`/`$@`/`$ARGUMENTS`/`${1:-default}`；引号分组（词内撇号保留、仅参数开头的引号生效）。
- ✅ **`powershell` 工具（P1-2）**：Windows 专用，优先 `pwsh`（PS 7+，支持 `&&` 与更好的 UTF-8）回退 `powershell`（5.1）。与 `bash` 共用执行器：工作区为 cwd、整树终止、超时返回**非 nil** 错误、输出上限、`tool:update` 实时增量。非 Windows 返回明确错误。
- ✅ **Skills 技能体系（P29，agentskills.io / Pi）**：一个 skill = 一个目录 + `SKILL.md`（frontmatter：name/description/allowed-tools/disable-model-invocation 等）。全局 `<应用数据目录>/skills/` 与项目 `<工作区>/.agents/skills/`（项目优先），**项目级需信任**。**只把 name+description+path 注入 system prompt**（正文不注入，避免撑爆上下文），模型用 `/skill:<name> [参数]` 拉正文并追加为用户参数。实机：模型精确列出 `refactor`(global) 与 `review`(project) 两个真实技能（修复前它**编造**了 7 个不存在的）。
- ✅ **排队消息 steering / followUp（P28，对齐 Pi）**：流式中**仍可输入**（composer 不再禁用），Enter 把消息**排队**（`📥 已排队：本轮结束后自动发送`），本轮结束后自动作为新一轮发出；**中止时退回编辑器**（不自动发送，让用户改）。流式中按钮拆成 `排队` + `停止` 两个。**队列与提示都按会话分开**（在 A 排队、切到 B 后仍回到 A，B 也不会显示 A 的排队提示），且**排空前先落盘**（否则会抹掉未提交的助手回复）。**队列可管理**：composer 显示每条排队消息的明细，可单独撤回（队头撤回时文本回编辑器）。实机用 slow-gateway（延迟 90s 的 mock）验证：排 KEEPME/REMOVEME 两条 → 撤回 REMOVEME → 队列只剩 KEEPME → 本轮结束后 **DB 中 KEEPME 恰好 1 次、REMOVEME 0 次**。
- ✅ **自动重试（P27，对齐 Pi 的 retry.*）**：provider 返回 **429/5xx** 或建连失败时自动指数退避重试（默认 1s 起、最多 3 次、上限 30s），状态栏显示 `🔁 请求失败，Ns 后重试（第 i/M 次）`。**两条硬性安全边界**：① **工具一旦执行过就绝不重试**——bash/powershell 有副作用，整体重跑会让命令二次执行；② **流式中段失败不重试**——用户已看到半成品，重试会产生重复。4xx（除 429）与上下文溢出（走压缩重试）也不重试。设置页可配 `retryEnabled / retryMaxAttempts / retryBaseDelayMs`。实机用「前两次 503 后转发真网关」的 mock 验证：**503 → 503 → 200**，回复正常落盘。
- ✅ **会话分支（P26，对齐 Pi 的 /tree + /fork）**：消息是**树**（`uid`/`parent_id`/`entry_type`），可从任意节点续写产生兄弟分支；`/tree` 查看树、`/fork` 从指定节点分叉；**活动叶子**随消息追加推进，切换即收缩上下文投影。`/clone` 复制当前分支为新会话（P32），分支说明由 LLM 生成并随分支落库（`branch_summary` 条目，仅在所属分支可见，且计入 token 计量 P33）。
- ✅ **上下文压缩（P0-2 + P45）**：`contextTokens > contextWindow - reserve` 时触发。**两级**：先确定性修剪长工具结果（P45，零 LLM 成本），仍超再 LLM 摘要；切点**绝不落在 tool result** 上（保持 tool 调用配对），保留最近 N 条；摘要条目随会话持久化（schema v6）。
- ✅ **工具改动 Diff 视图（P1-4）**：写改类工具在改动后上报结构化 diff（`ToolDiff`），逐行红/绿渲染 + 行号 + 分组，随 assistant 消息持久化（schema v7），重启后仍可评审。
- ✅ **文件快照 + /undo /redo（P2-2）**：写改类工具在**改动前**于 mutation queue 临界区内捕获文件前像；`/undo` 回滚到「保留前 keep 条消息」，**文件与对话一起回滚**；`/redo` 反向。快照与 redo 均随会话持久化（schema v8）。
- ✅ **撤销栈时间线（P5-3）**：UI 可视化每次 undo/redo 边界。
- ✅ **Git worktree 隔离（P5-4）**：并行会话可各自在独立 worktree 中改文件，互不覆盖；环境探测（不支持时说明降级原因）、启用/移除隔离、改动文件列表。
- ✅ **内部钩子体系（P5-1）**：`session_start` / `turn_end` / `tool_call` / `tool_result` / `compaction` / `prompt` 六个横切点（Pi 命名），Go 侧注册，先内部使用。
- ✅ **MCP local stdio（P5-2）**：声明式服务器配置 + `<server>_<tool>` 动态工具 + 走既有 P3 权限门禁；无远程 OAuth。
- ✅ **自动更新 + 签名（P5-5）**：Ed25519 签名清单 + 公钥内置二进制 + 产物 SHA-256 + Authenticode 校验。**证书与发布渠道属外部依赖，默认关闭**。
- ✅ **question 工具（P37，对齐 DSH `ask_user_question` / OpenCode `question`）**：模型可**主动向用户提问**并在本轮内拿到答案继续——弹窗渲染选择题按钮组或开放回答，带倒计时与跳过。**fail informative**：超时/跳过时模型收到「用户没有回答，请基于已有信息继续」而非失败（实机验证：模型 reasoning 复述降级说明并自行发起新工具调用）。不计权限规则表；计入确认队列串行。
- ✅ **todo 工具（P38，对齐 DSH `tool-todo` / Claude Code / Pi）**：模型维护**任务清单**（每会话一份、整体覆盖），UI 面板实时显示进度（☐ 待办 / ◐ 进行中 / ☑ 已完成 / ✕ 已取消）。清单存独立 `todos` 表（schema v11）——不进消息树、不计 token、重启可见。清单由模型独占维护（用户只读）。
- ✅ **Code Mode（P46，GAP_PLAN B1）**：模型写一段 **JavaScript**，在**一次调用**里完成多个工具操作（`tools.call` / `tools.callAll` 并行）——批量任务从 N 轮降到 1 轮。脚本跑在 **goja 沙箱**（纯 Go，无 CGO）：只有 `tools` 与 `console`，**没有文件/网络访问**；所有副作用仍走工具层的权限确认、快照与输出上限。默认关闭（设置 → 通用）。
- ✅ **后台子代理（P47，GAP_PLAN B2a）**：模型用 `spawn_agent` 派生**后台子会话**并行完成独立任务，父会话可继续对话；`agent_status` 查进度、`agent_result` 取结果。子代理是完整会话（复用压缩/undo/权限/worktree 隔离），**单层约束**（子代理不再派生）。父子关系随会话持久化（schema v13，导出/导入保真），侧栏带「↳」徽标，完成时父会话收到通知。默认关闭（设置 → 通用）。
- ✅ **Agent 团队（P48，GAP_PLAN B2b）**：模型用 `team_create` 把**多个独立任务**交给一组并行子代理，它们**共享同一个目标**、各自独立工作（默认 worktree 隔离）。一次最多 8 个成员、同时最多 2 个运行；`team_status` 查进度、`team_results` 取按任务顺序的确定性汇总、`team_cancel` 取消。团队成员继承单层约束，不能建子团队。完成时父会话收到 `team:settled` 通知，侧栏 `TeamPanel` 显示进度。默认关闭（设置 → 通用）。- ✅ **项目级 config.jsonc（P49，GAP_PLAN B3）**：仓库可带 `<工作区>/.deepseek-desktop/config.jsonc` 声明项目级配置（模型、instructionGlobs、工具输出上限、重试、压缩、subagent/team/codemode 开关），合并顺序 default ← 全局 ← 项目 ← 请求级覆盖。**白名单硬边界**：apiKey/baseURL/网关/MCP/沙箱等敏感字段不可被项目覆盖（恶意仓库不能把请求打到自己的服务器）；**需项目信任才生效**。带注释（JSONC）、`$schema` 随应用分发（编辑器补全）。无文件/未信任/解析失败都静默降级为全局设置。- ✅ **定时任务（P50，GAP_PLAN B4）**：模型用 `schedule_create` 登记到点触发的任务（一次性 / 每天 HH:MM / 每 N 分钟），到点后任务内容作为一条消息发进所属会话并执行——结果留在会话历史里，工具调用照常走权限确认。**作业重启后仍生效**（存 DB）；应用关闭期间错过的触发只补最近 24h 内的一次性任务；`max_runs` 到顶自动停用。`schedule_list` 查列表、`schedule_cancel/resume/delete` 管理。默认关闭（任务会在用户不在场时消耗 API 额度）。- ✅ **外部插件（P51，GAP_PLAN C2）**：把内部钩子的六类事件（session_start / turn_end / tool_call / tool_result / compaction / prompt）经 stdio 单行 JSON 暴露给**任意语言**写的本机可执行文件——插件可观察、阻止（block）或改写（rewrite）。极简协议（不必实现 JSON-RPC）；**项目级不可配置**（config.jsonc 白名单里没有它，clone 仓库 ≠ 执行任意代码）；单次 5s 超时、连续 5 次失败自动停用、失败降级放行不阻断对话。配置在设置中手动添加（与 MCP 同级信任）。- ✅ **远程 MCP（P52，GAP_PLAN C1）**：`MCPServerConfig` 支持 `url` 字段（Streamable HTTP 传输，与 stdio 互斥）——GitHub/Linear 等托管 MCP server 可接入。会话管理（Mcp-Session-Id、404 自动重初始化）、JSON 与 SSE 双响应形态、OAuth 授权码 + PKCE（浏览器授权 + 本地回环回调，token 落盘 0600 并自动刷新）、Resources/Prompts 可选暴露为只读工具。MCP 调用照常走权限确认门禁。**已与官方参考实现（server-everything，官方 TS SDK）完成互操作联调**（会话管理 / 工具 / 资源 / 提示 / 会话过期重初始化全链路），并修复了官方 SDK「无效会话返回 400 而非 404」的真实协议差异。- ✅ **工具结果修剪（P45，GAP_PLAN A8）**：压缩的**第 0 级**——超预算时先确定性削掉历史里长工具结果的中间跨度（保留首尾各 25%，中间替换为 `[... tool result middle pruned ...]`），仍超才走 LLM 摘要。零 LLM 成本，且**只作用于发给模型的副本**（存储/导出/undo 仍是原文）。
- ✅ **持久 shell（P44，GAP_PLAN A7）**：bash/powershell 跨调用保持 **cwd 与环境变量**（`cd`、激活 venv、`set VAR=…`）。实现是「观察而非解析」——每条命令后探针 dump 最终状态，下次应用回去，因此 venv/conda 造成的 PATH 改动也能捕获。按会话隔离、仅内存。默认关闭。
- ✅ **计划模式（P43，GAP_PLAN A6）**：`/plan` 进入、`/plan off` 退出。开启后每个请求注入「只调研规划、不得改动」的指引；模型用 `exit_plan_mode` 提交完整计划（markdown + `#` 标题）→ 弹审阅窗 → **批准**=退出并开始执行 / **继续规划**=带反馈修订。状态随会话持久化（schema v12，导出/导入保真）。
- ✅ **Windows ACL 沙箱（P42，GAP_PLAN A4，仅 Windows）**：用受限令牌把 bash/powershell 的**写**限制在工作区与私有临时目录内（读不受限）。能力 SID 由工作区路径确定性派生；**fail closed**（令牌失败则不执行，绝不退化）；自带诊断/修复绑定与内置技能 `diagnose-windows-sandbox-acl`。默认关闭。
- ✅ **PDF 附件 + 大图降采样（P40，GAP_PLAN A2）**：PDF 在**附加时**用纯 Go 库（`ledongthuc/pdf`，BSD-3，无 CGO）提取文本，转为普通文本附件（≤20MB、文本 ≤500KB 截断、加密/扫描件明确报错）；图片 >4MB 或长边 >2048px 时前端 canvas 降采样（JPEG q0.85，有 alpha 回退 PNG）。
- ✅ **超大工具输出落盘（P1-3 / P23）**：超限输出写盘 + 消息内附引用，避免撑爆上下文与渲染。
- ✅ **托盘 + 全局快捷键**：托盘隐藏、`Ctrl+Alt+D` 唤出、Ctrl+N/K/,/Esc。

## 架构（2026-12 重构：无头核心 + 可替换客户端）

对照 [Pi SDK](PI_COMPARISON.md) 的架构重设计，已落地为「无头 Agent Core + 可替换客户端」：

- **Agent Core（纯 Go，无 Wails 依赖）**：`AgentSession` 承载 run 循环，经四个核心接口与配套契约组装——`SessionStoreIface`（存储）、`ToolRegistry`（工具）、`ModelProvider`（模型）、`EventBus`（事件），外加 `PolicyLayer`（权限）与 `ResourceLoader`（资源发现 + 系统提示组装）。assistant 落库职责在核心（修复子代理无前端时结果为空的 P47）。
- **客户端（可替换、语言无关）**：Wails UI（TS）是第一个客户端；`--mode rpc` 提供 stdio JSONL RPC（对齐 Pi RPC Commands），`-p "..."` 提供一次性 headless 打印。三者共用同一命令集/事件集。
- **Extension Host（单一扩展点）**：进程内钩子、外部 stdio 插件、MCP 三类载体统一为 `Extension` 接口与一条分发管线（内置钩子 → 外部拦截器 → 插件 Block 覆盖一切）。
- **ResourceLoader（系统提示组装单点）**：AGENTS.md / instruction globs / skills / prompt 模板收进单一接口，`SystemPrompt` 是组装唯一函数（P29/P41 类错误失去栖息地）。
- **AppContext（组合根）**：组件经依赖声明 + Kahn 序卸载；`mcpSource` 等单例收编进上下文（详见 [COMPOSABILITY.md](COMPOSABILITY.md) §6）。

## 运行与构建

**运行**：`go test ./...` / `go test -race ./...` / `go vet ./...` / `tsc --noEmit` / `vite build --mode production` / `go build -o deepseek-desktop.exe .`

**无头运行**（Phase 3，不启动窗口）：`deepseek-desktop.exe --mode rpc`（stdio JSONL RPC，对齐 Pi RPC）；`deepseek-desktop.exe -p "问题"`（一次性提示，打印 assistant 结果）。数据目录仍走 `home.go`（可用 `DEEPSEEK_DESKTOP_HOME` 覆盖）。跨语言冒烟客户端见 `scripts/rpc_smoke.py`。

**构建产物**：单 exe（当前 26,614,272 B，内嵌前端 bundle）；前端 644.35 kB JS + 1.06 kB CSS。

**绑定面**：5 Services / 142 Methods / 1 Enum / 74 Models / 19 Events（`wails3 generate bindings`）。

## 测试

**600 个测试函数（根包，`go test -list` 权威统计；含 Benchmark；另 `internal/update` + `cmd/updater-sign` 各自的测试包）**，按 57 个测试文件组织；另有 46 个前端 vitest 用例。

3 个 SKIP 均为环境依赖（fake MCP server / symlink / 父目录 realpath）。

| 测试文件 | 覆盖内容 |
|---|---|
| `toolquestion_test.go` | question 工具（P37）：无回答降级、已取消降级、空问题、choices 数组/字符串、注册表回填、降级不伪装回答 |
| `tooltodo_test.go` | todo 工具（P38）：v10→v11 迁移、往返与整体覆盖、清单不进消息投影、三种参数形态、状态归一化、无 store 降级、显式清空 |
| `branch_test.go` | 分支回归（14 个）：叶子推进、切分支收缩投影、中间续写产生兄弟分支、树结构、fork/clone 复制、标题后缀、schema v9→v10 迁移、branch_summary 可见性与计量 |
| `sessionstore_test.go` | 会话存储：CRUD、FTS 搜索、导出/导入往返（含活动叶子保真 P36） |
| `compaction_test.go` | 压缩触发、切点不拆 tool 对、摘要条目持久化 |
| `retry_test.go` | 重试（9 个）：429/5xx 重试、工具已执行不重试、流式中段不重试、退避参数 |
| `skills_test.go` | Skills（9 个）：项目覆盖全局、未信任不加载、BOM 解析、元数据不含正文 |
| `toolspill_test.go` | 落盘回归（7 个）：未超限不落盘、内容与原文一致、超大截断、数量上限 |
| `diff_test.go` | Diff 视图与 tool_result 改写 |
| `hooks_test.go` | 六个钩子点：阻止 / 参数改写 / 结果改写 |
| `mutation_queue_test.go` | 每文件串行 + 跨文件并行 |
| `rpc_test.go` | RPC 适配器（Phase 3）：JSONL 分帧、prompt 分派、事件流、核心落库、命令发现 |
| `resourceloader_test.go` | ResourceLoader 契约（Phase 4）：useTools:false 时 AGENTS/globs 仍注入、组装顺序 |
| `snapshots_test.go` / `timeline_test.go` | 快照、/undo /redo、撤销栈时间线 |
| `worktree_test.go` | worktree 隔离 |
| `mcp_test.go` / `gateway_test.go` / `plugins_test.go` / `hubservice` 相关 | MCP local、DSH 网关、插件市场、账号池 |
| `permissions_test.go` / `confirm_test.go` | 权限规则求值、shell 扫描、三态确认 |
| `pricing_test.go` / `usage_test.go` | 定价匹配优先级、token 计量 |
| `frontend/src/**/*.test.tsx` | 前端 31 例（组件渲染、队列、diff、分支面板等） |

## 门禁与验收

| 门 | 命令 | 结果 |
|---|---|---|
| Go 单测 | `go test ./...` | ✅ ok（532 PASS + 3 SKIP） |
| Go 竞态 | `go test -race ./...` | ✅ ok |
| 静态检查 | `go vet ./...` | ✅ 0 |
| 前端类型 | `tsc --noEmit` | ✅ 0 |
| 前端单测 | `vitest run` | ✅ 46 例 |
| 前端构建 | `vite build --mode production` | ✅ 644.35 kB JS + 1.06 kB CSS |
| 绑定生成 | `wails3 generate bindings` | ✅ 142 Methods / 74 Models / 19 Events |
| 应用构建 | `go build -o deepseek-desktop.exe .` | ✅ 26,614,272 B，内嵌 bundle = dist |

**可重复实机脚本**（`scripts/`）：

| 脚本 | 断言 | 结果 |
|---|---|---|
| **组合压测** | `powershell -File scripts/combo-test.ps1` | ✅ 15 条断言全绿（并行+排队+压缩同时发生无丢失/无泄漏） |
| **分支验证** | `powershell -File scripts/branch-test.ps1` | ✅ 11 条断言全绿（/clone 消息数一致+新 uid；LLM 分支说明落库且抓主题） |
| **偶发失败抓取** | `powershell -File scripts/flake-hunt.ps1` | ✅ 25 轮长跑全绿（累计 114 次连跑 1 次失败，未复现） |
| **UI 自动化库** | `scripts/lib/ui-harness.ps1` | 共享库（窗口/元素/输入/断言） |
| **慢网关 mock** | `scripts/slow-gateway.py` | 延迟返回固定响应，用于排队/提问等时序验证 |
| **请求捕获网关** | `scripts/capture-gateway.py` | 记录发往模型的请求体（system prompt / tools），用于验证注入内容 |

**最终验收（2026-11-12，干净状态串行执行）**：六项命令 + 组合压测 + 分支验证 **全部通过**（bundle 同步确认 exe 内嵌 = dist）。详见 `ANALYSIS.md` §P34。

## 已知边界（如实记录）

- **远程 MCP**（OAuth / 资源 / 提示）未做；本地 stdio 子集已完成（P5-2）。
- **LSP** 未做——OpenCode V2 自己也没有（官方 migrate-v1 明确不运行 language server），对标无意义。
- **多端**（TUI/Mobile/Web/SDK 等完整客户端）不做：会拆掉单进程 Wails 的优势，与「Windows 本地客户端」定位冲突。**但已提供轻量无头客户端**：`--mode rpc`（stdio JSONL RPC）与 `-p`（一次性打印），供脚本/其他语言驱动核心（Phase 3）。
- **自动更新**的签名机制已完成，但**证书与发布渠道属外部依赖**（默认关闭）。
- **偶发测试失败**（约 1/114）**未定位**：`scripts/flake-hunt.ps1` 已就位，出现即自动留档。详见 `ANALYSIS.md` §P25。
- **配置热重载**不做：每轮重读已等价（P3-3 验证过的取舍）。
- **25+ 内置 formatter** 不做：做「可配置 post-edit 命令」一个抽象即可（挂 P5-1 钩子已可达成）。

## 文档

| 文档 | 内容 |
|---|---|
| [ANALYSIS.md](ANALYSIS.md) | §0–§5 分析 + §P0–§P38 完整修复/验证史（含缺陷模式与教训） |
| [ROADMAP.md](ROADMAP.md) | 转型计划（P0–P38 实施记录） |
| [GAP_PLAN.md](GAP_PLAN.md) | 对齐 **OpenCode** 的剩余差距与修补计划（A/B/C 三阶段） |
| [DSH_GAP_PLAN.md](DSH_GAP_PLAN.md) | 对齐宿主 **DSH Harness** 的差距与修补计划（基于 315 模块核实） |
| [PI_COMPARISON.md](PI_COMPARISON.md) | 与 Pi 的差异分析（已标完全对齐） |
| [OPENCODE_COMPARISON.md](OPENCODE_COMPARISON.md) | 与 OpenCode 的差异分析（含状态修订） |
| [COMPOSABILITY.md](COMPOSABILITY.md) | Context Paradigm（Γ∞）与可逆效应理论 |
| [DATABASE.md](DATABASE.md) | 数据模型与 schema 演进 |
| [PERFORMANCE.md](PERFORMANCE.md) | 性能基准、pprof 与运行时内存画像 |
