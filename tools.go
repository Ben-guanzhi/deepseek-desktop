package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 工具调用（移植自 earendil-works/pi 的 coding-agent 工具集）。
// 模型可请求调用：read / write / edit / bash / ls / grep / find。
// 每类工具在执行前需用户确认（ConfirmFunc）：bash / write / edit 尤其危险，须逐次批准。
// 该模块只负责工具执行与确认门禁，不依赖 streamChat（可在单测中独立验证）。
//
// 兼容旧名：read_file / list_dir / run_command / write_file 仍作为别名接受，
// 便于已持久化会话或旧系统提示继续工作。

// ToolCall 模型发起的工具调用请求（OpenAI tool_calls 负载）。
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	rawArgs   string         // 流式参数 JSON 片段累积（内部）
}

// Finalize 解析累积的 rawArgs 为 Arguments（流式结束后调用）。
func (tc *ToolCall) Finalize() {
	if tc.rawArgs == "" {
		return
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.rawArgs), &args); err == nil && args != nil {
		tc.Arguments = args
	}
	tc.rawArgs = ""
}

// ToolResult 工具执行结果（回传模型，OpenAI tool 角色消息）。
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Content    string `json:"content"`
}

// ConfirmFunc 对需要用户确认的工具调用返回是否批准。
// 返回 false 表示用户拒绝（工具不执行，结果返回拒绝说明）。
type ConfirmFunc func(toolName, description string) bool

// ConfirmFuncCtx 是带取消上下文的确认函数（对应论文 §3.2 coeffect：
// 组件依赖「用户许可」这一环境约束，取消是另一种环境变化，必须能被感知）。
// 旧的 ConfirmFunc 作为无 ctx 的适配保留，供测试与独立工具调用使用。
type ConfirmFuncCtx func(ctx context.Context, toolName, description string) bool

// alwaysConfirm 测试/自动批准用。
func alwaysConfirm(toolName, description string) bool { return true }

// denyConfirm 测试/拒绝用。
func denyConfirm(toolName, description string) bool { return false }

// toolParam 构造一个 JSON Schema 属性。
func toolParam(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// toolFunction 构造一个 OpenAI function 工具定义。
func toolFunction(name, desc string, props map[string]any, required []string) map[string]any {
	params := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		params["required"] = required
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": desc,
			"parameters":  params,
		},
	}
}

// ToolDefinition 返回发送给模型的 tools 定义（OpenAI function 格式，Pi 风格工具集）。
func ToolDefinition() []map[string]any {
	editItem := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"oldText": toolParam("string", "原文中要被替换的精确文本；必须在文件中唯一且与其他 edits 不重叠。"),
			"newText": toolParam("string", "替换后的新文本。"),
		},
		"required": []string{"oldText", "newText"},
	}
	return []map[string]any{
		toolFunction("read",
			"读取文件内容。支持文本文件；输出按 2000 行或 50KB 截断（先到者为准），大文件用 offset/limit 分段读取。",
			map[string]any{
				"path":   toolParam("string", "文件路径（相对工作区或绝对路径）"),
				"offset": toolParam("number", "起始行号（1-indexed，可选）"),
				"limit":  toolParam("number", "最多读取的行数（可选）"),
			}, []string{"path"}),
		toolFunction("write",
			"写入文件。文件不存在则创建，存在则覆盖；自动创建父目录。仅用于新建文件或整体重写。",
			map[string]any{
				"path":    toolParam("string", "文件路径（相对工作区或绝对路径）"),
				"content": toolParam("string", "要写入的完整内容"),
			}, []string{"path", "content"}),
		toolFunction("edit",
			"用精确文本替换编辑单个文件。每个 edits[].oldText 必须在原文唯一且互不重叠；一次可多处替换。同一处的多处改动请合并为一个 edit。",
			map[string]any{
				"path":  toolParam("string", "要编辑的文件路径（相对工作区或绝对路径）"),
				"edits": map[string]any{"type": "array", "description": "一个或多个精确替换；每个都基于原始文件匹配，不要重叠或嵌套。", "items": editItem},
			}, []string{"path", "edits"}),
		toolFunction("bash",
			"执行一条本地 shell 命令并返回输出（需用户逐次确认，高风险）。默认在工作区目录下执行。",
			map[string]any{
				"command": toolParam("string", "要执行的 shell 命令"),
				"timeout": toolParam("number", "超时秒数（可选，默认 120）"),
			}, []string{"command"}),
		toolFunction("powershell",
			"执行一条 Windows PowerShell 命令并返回输出（需用户逐次确认，高风险）。默认在工作区目录下执行。仅 Windows 可用。",
			map[string]any{
				"command": toolParam("string", "要执行的 PowerShell 命令"),
				"timeout": toolParam("number", "超时秒数（可选，默认 120）"),
			}, []string{"command"}),
		toolFunction("ls",
			"列出目录内容。按名称排序，目录以 / 结尾；默认最多 500 条，输出按 50KB 截断。",
			map[string]any{
				"path":  toolParam("string", "要列出的目录（默认工作区）"),
				"limit": toolParam("number", "最大条目数（默认 500）"),
			}, nil),
		toolFunction("grep",
			"在文件内容中搜索匹配（默认尊重常见忽略目录）。返回 file:line: text。",
			map[string]any{
				"pattern":    toolParam("string", "搜索模式（正则或字面量）"),
				"path":       toolParam("string", "要搜索的目录或文件（默认工作区）"),
				"glob":       toolParam("string", "按 glob 过滤文件，如 *.go、src/**/*.ts（可选）"),
				"ignoreCase": toolParam("boolean", "是否忽略大小写（默认 false）"),
				"literal":    toolParam("boolean", "是否把 pattern 当作字面量而非正则（默认 false）"),
				"context":    toolParam("number", "每个匹配前后显示的行数（默认 0）"),
				"limit":      toolParam("number", "最大匹配数（默认 100）"),
			}, []string{"pattern"}),
		toolFunction("find",
			"按 glob 查找文件（默认尊重常见忽略目录）。如 *.go、**/*.json、src/**/*.spec.ts。",
			map[string]any{
				"pattern": toolParam("string", "匹配文件的 glob 模式"),
				"path":    toolParam("string", "要搜索的目录（默认工作区）"),
				"limit":   toolParam("number", "最大结果数（默认 1000）"),
			}, []string{"pattern"}),
		toolFunction("todo",
			"维护任务清单（每会话一份，整体覆盖：每次调用给出**完整列表**）。用于多步骤任务时先列计划、逐项推进、完成即标记。UI 会显示清单。不要逐条增删，一次给全量。",
			map[string]any{
				"items": toolParam("array", "完整的待办列表，每项 {text, status}；status ∈ pending / in_progress / completed / cancelled。空数组表示清空。"),
			}, []string{"items"}),

		toolFunction("question",
			"向用户提问并等待回答（回答会作为本工具的结果返回给你，本轮继续）。用于：方案有分歧需要用户拍板、缺少必要信息、用户要求确认后再继续。不要用于可以用工具自己查到的事实。",
			map[string]any{
				"question": toolParam("string", "要问用户的问题（一句话，具体明确）"),
				"choices":  toolParam("array", "可选：候选项列表（2-4 个），如 [\"A：乐观锁\", \"B：分布式锁\"]。给了则用户大概率从中选择。"),
				"timeout":  toolParam("number", "等待回答的秒数（默认 120；-1 表示一直等待直到本轮被取消）"),
			}, []string{"question"}),

		toolFunction("create_worktree",
			"为本会话创建一个独立的 Git worktree（工作树）并把后续文件操作切换到该目录——与主工作区互相隔离。用于：需要并行改动的任务（隔离实验性修改）、或用户明确要求在隔离环境工作。非 Git 仓库或空仓库时不会创建（返回原因）。改动完成后可在工作树面板合并回主分支。",
			map[string]any{
				"base": toolParam("string", "可选：起点（本地分支/标签/提交，默认 HEAD）。当前实现仅支持默认 HEAD"),
			}, nil),
		toolFunction("present",
			"声明本轮的最终交付文件（记录路径与描述，不复制内容）——用户会从交付卡片直接打开。在完成实质性工作后、回复结束前调用；只声明已存在的文件。每次调用给出**完整列表**（后一次覆盖前一次）。",
			map[string]any{
				"files": toolParam("array", "交付文件列表，每项 {path, description?}；path 为工作区内路径"),
			}, []string{"files"}),
		toolFunction("create_goal",
			"创建一个持久目标，让本会话在多个回合之间自动续跑同一目标（每轮结束时若未达上限会自动继续）。用于：需要跨许多回合的长任务（如大型迁移、修复全部失败门）。常规单轮工作不要创建。每会话同时只能有一个当前目标。",
			map[string]any{
				"objective":     toolParam("string", "具体完成目标（一句话，可验证）"),
				"maxGoalRounds": toolParam("number", "可选：轮次上限（默认 256）。达到上限目标转 blocked，你可 edit 提高上限后 resume"),
			}, []string{"objective"}),
		toolFunction("get_goal",
			"读取当前会话的目标（含 revision）。更新目标前必须先 get_goal 拿到最新 revision——update_goal 用它做 compare-and-set，过期会被拒绝。",
			map[string]any{}, nil),
		toolFunction("update_goal",
			"更新当前目标（compare-and-set：带 get_goal 返回的 revision）。action：edit=改内容/上限；pause=暂停续跑；resume=恢复续跑（上限有余量时）；complete=目标达成；blocked=无法推进（须给 blocked_reason，如 provider-limit / execution-error / input-needed）；clear=删除目标。",
			map[string]any{
				"goal_id":        toolParam("string", "get_goal 返回的目标 id"),
				"revision":       toolParam("number", "get_goal 返回的 revision（乐观锁）"),
				"action":         toolParam("string", "edit | pause | resume | complete | blocked | clear"),
				"objective":      toolParam("string", "仅 action=edit：新的目标内容"),
				"maxGoalRounds":  toolParam("number", "仅 action=edit：新的轮次上限"),
				"blocked_code":   toolParam("string", "仅 action=blocked：稳定策略码（小写 kebab，如 provider-limit）"),
				"blocked_reason": toolParam("string", "仅 action=blocked：给用户的解释"),
			}, []string{"goal_id", "revision", "action"}),
	}
}

// ExecuteTool 执行单个工具调用。confirm 为空时默认拒绝（安全兜底）。
// workDir 为工具工作根目录（当前工作区绑定路径）：相对路径基于它解析，空路径默认它，
// bash 在其目录下执行；为空时保持原有绝对路径/`.` 行为。
func ExecuteTool(call ToolCall, confirm ConfirmFunc, workDir string) (string, error) {
	if confirm == nil {
		confirm = denyConfirm
	}
	return executeToolCtx(context.Background(), call, func(_ context.Context, tool, detail string) bool {
		return confirm(tool, detail)
	}, workDir, nil)
}

// ExecuteToolCtx 与 ExecuteTool 等价，但确认函数可感知取消（由 streamChat 的工具循环使用）。
func ExecuteToolCtx(ctx context.Context, call ToolCall, confirm ConfirmFuncCtx, workDir string) (string, error) {
	return ExecuteToolWithProgress(ctx, call, confirm, workDir, nil)
}

// ExecuteToolWithProgress 额外支持「增量输出」回调（对应 Pi 的 partialResult）
// 与「改动 Diff」回调（P1-4）。两者都可选（可变参数），既有调用无需改动。
// 目前只有 bash 会产生增量；write/edit/write_file 会产生 diff。
func ExecuteToolWithProgress(ctx context.Context, call ToolCall, confirm ConfirmFuncCtx, workDir string, progress func(string), opts ...toolExecOpt) (string, error) {
	if confirm == nil {
		confirm = func(_ context.Context, _, _ string) bool { return false }
	}
	return executeToolCtx(ctx, call, confirm, workDir, progress, opts...)
}

// toolExecOpts 工具执行的可选回调集合。
type toolExecOpts struct {
	onDiff     func(ToolDiff)
	onSnapshot func(path string, existed bool, content []byte, mode os.FileMode)
	// sessionID：question 工具的事件路由需要（question:ask 带 sessionID，
	// 前端只对当前可见会话弹问题——与 tool:confirm 同一过滤模式）。
	sessionID string
	// store：todo 工具的持久化通道（按会话整体覆盖待办清单）。
	store *SessionStore
	// useAclSandbox：A4 ACL 沙箱开关（Windows 专属，失败时不无约束执行）。
	useAclSandbox bool
	// usePersistentShell：A7 持久 shell 开关（cwd + 环境变量跨调用保持）。
	usePersistentShell bool
	// confirm：Code Mode 的内部工具调用要走同一套确认门禁。
	confirm ConfirmFuncCtx
	// armGoal/disarmGoal：goal 自动续跑许可的回调（D1）。可为 nil（测试场景）。
	armGoal    func()
	disarmGoal func()
	// createWorktree：D5 create_worktree 工具的执行回调（ChatService 注册）。
	createWorktree func() (WorktreeCreateResult, error)
	// onDeliverables：D7 present 工具的持久化回调（ChatService 注册）。
	onDeliverables func([]Deliverable)
	// mcpSource：MCP 工具源（Phase 6 收编单例：经工具链透传，取代 GetMCPSource 全局旁路）。
	mcpSource MCPToolSource
	// queues：每文件 mutation queue 表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	queues *mutationQueueTable
	// goalLifecycles：goal 工具生命周期注册表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	goalLifecycles *goalLifecycleTable
	// repeat：重复调用劝导表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	repeat *repeatReminder
	// planReviews：计划审阅注册表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	planReviews *planReviewTable
	// questions：提问注册表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	questions *questionTable
	// scheduler：定时任务调度器（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	scheduler *Scheduler
	// subagents：子代理运行时注册表（Phase 6 收编单例：经工具链透传，取代全局旁路）。
	subagents *subagentRegistryTable
	// clock 可注入时钟（子工具透传用，默认 nil 走真实时钟）。
	clock Clock
}

// toolExecOpt 可选回调的设置项（可变参数，避免改动所有 exec* 的签名）。
type toolExecOpt func(*toolExecOpts)

// withSessionID 注入会话 ID（question 工具的事件路由用）。
func withSessionID(sid string) toolExecOpt {
	return func(o *toolExecOpts) { o.sessionID = sid }
}

// withStore 注入会话存储（todo 工具的持久化用）。
func withStore(s *SessionStore) toolExecOpt {
	return func(o *toolExecOpts) { o.store = s }
}

// withMCPSource 注入 MCP 工具源（Phase 6：替代 GetMCPSource 全局旁路）。
func withMCPSource(s MCPToolSource) toolExecOpt {
	return func(o *toolExecOpts) { o.mcpSource = s }
}

// withMutationQueues 注入每文件 mutation queue 表（Phase 6：替代全局旁路）。
func withMutationQueues(q *mutationQueueTable) toolExecOpt {
	return func(o *toolExecOpts) { o.queues = q }
}

// withGoalLifecycles 注入 goal 工具生命周期注册表（Phase 6：替代全局旁路）。
func withGoalLifecycles(t *goalLifecycleTable) toolExecOpt {
	return func(o *toolExecOpts) { o.goalLifecycles = t }
}

// withRepeat 注入重复调用劝导表（Phase 6：替代全局旁路）。
func withRepeat(r *repeatReminder) toolExecOpt {
	return func(o *toolExecOpts) { o.repeat = r }
}

// withPlanReviews 注入计划审阅注册表（Phase 6：替代全局旁路）。
func withPlanReviews(t *planReviewTable) toolExecOpt {
	return func(o *toolExecOpts) { o.planReviews = t }
}

// withQuestions 注入提问注册表（Phase 6：替代全局旁路）。
func withQuestions(t *questionTable) toolExecOpt {
	return func(o *toolExecOpts) { o.questions = t }
}

// withScheduler 注入定时任务调度器（Phase 6：替代全局旁路）。
func withScheduler(s *Scheduler) toolExecOpt {
	return func(o *toolExecOpts) { o.scheduler = s }
}

// withSubagents 注入子代理运行时注册表（Phase 6：替代全局旁路）。
func withSubagents(t *subagentRegistryTable) toolExecOpt {
	return func(o *toolExecOpts) { o.subagents = t }
}

// withAclSandbox 注入 ACL 沙箱开关（A4）。
func withAclSandbox(enabled bool) toolExecOpt {
	return func(o *toolExecOpts) { o.useAclSandbox = enabled }
}

// withPersistentShell 注入持久 shell 开关（A7）。
func withPersistentShell(enabled bool) toolExecOpt {
	return func(o *toolExecOpts) { o.usePersistentShell = enabled }
}

// withConfirm 注入确认函数（A8/B1：Code Mode 的内部调用复用同一门禁）。
func withConfirm(fn ConfirmFuncCtx) toolExecOpt {
	return func(o *toolExecOpts) { o.confirm = fn }
}

// withGoalLifecycle 注入 goal 自动续跑的 arm/disarm 回调（D1）。
// goal 工具的 create/resume 需要 arm、pause/complete/block/clear 需要 disarm——
// ChatService 持有 armed 标志，工具层经回调操作（依赖单向）。
func withGoalLifecycle(arm, disarm func()) toolExecOpt {
	return func(o *toolExecOpts) { o.armGoal, o.disarmGoal = arm, disarm }
}

// withCreateWorktree 注入 create_worktree 的执行回调（D5）。
func withCreateWorktree(fn func() (WorktreeCreateResult, error)) toolExecOpt {
	return func(o *toolExecOpts) { o.createWorktree = fn }
}

// withDeliverables 注入 present 的持久化回调（D7）。
func withDeliverables(fn func([]Deliverable)) toolExecOpt {
	return func(o *toolExecOpts) { o.onDeliverables = fn }
}

// withDiffSink 注入 diff 回调：写改类工具在改动文件后上报结构化 diff。
func withDiffSink(fn func(ToolDiff)) toolExecOpt {
	return func(o *toolExecOpts) { o.onDiff = fn }
}

// withSnapshotSink 注入快照回调（P2-2）：写改类工具在**改动前**上报文件前像，
// 供 /undo 还原。必须在 mutation queue 临界区内调用，保证前像与写入原子对应。
func withSnapshotSink(fn func(path string, existed bool, content []byte, mode os.FileMode)) toolExecOpt {
	return func(o *toolExecOpts) { o.onSnapshot = fn }
}

// resolveExecOpts 应用可选设置。
func resolveExecOpts(opts []toolExecOpt) toolExecOpts {
	var o toolExecOpts
	for _, apply := range opts {
		if apply != nil {
			apply(&o)
		}
	}
	return o
}

// fileToolTimeout 本地文件类工具的兜底超时（审计 D4，2026-11-17）：
// read/write/edit/ls/grep/find 通常是亚秒级操作，但工作区在网络盘（SMB/NFS）
// 上时任何一次 stat/read 都可能 hang 数分钟。给它们包一层统一超时，
// 超时返回明确文本（模型可告知用户检查网络盘）。bash/powershell/MCP/
// codemode/question 各有自己的超时机制，不经此路径。
const fileToolTimeout = 60 * time.Second

// withFileToolTimeout 给本地文件工具包兜底超时（D4）。
func withFileToolTimeout(ctx context.Context, name string, fn func(ctx context.Context) (string, error)) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, fileToolTimeout)
	defer cancel()
	type r struct {
		out string
		err error
	}
	done := make(chan r, 1)
	go func() {
		out, err := fn(tctx)
		done <- r{out, err}
	}()
	select {
	case res := <-done:
		return res.out, res.err
	case <-tctx.Done():
		return "", fmt.Errorf("工具 %s 超时（%v）——若工作区在网络盘上，请检查网络连接或把工作区移到本地磁盘", name, fileToolTimeout)
	}
}

// toolHandler 内置工具的统一执行签名（Phase 5：executeToolCtx 的 if-else 链改为注册表分派）。
type toolHandler func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, wrapped ConfirmFunc, progress func(string), opts []toolExecOpt) (string, error)

// registerBuiltin 把一个执行器注册到多个工具名下（多别名共用）。
func registerBuiltin(m map[string]toolHandler, names []string, h toolHandler) {
	for _, n := range names {
		m[n] = h
	}
}

// builtinTools 内置工具注册表（懒加载）：工具名 → 执行器。
// 由 executeToolCtx 经查表分派，取代原先的 switch-case 链。
// 用 sync.Once 懒构建，避免与 execCodemode→executeToolCtx 形成包级初始化环。
var (
	builtinToolsOnce sync.Once
	builtinToolsMap  map[string]toolHandler
)

func getBuiltinTools() map[string]toolHandler {
	builtinToolsOnce.Do(func() { builtinToolsMap = buildBuiltinTools() })
	return builtinToolsMap
}

func buildBuiltinTools() map[string]toolHandler {
	m := map[string]toolHandler{}
	registerBuiltin(m, []string{"read", "read_file"}, func(ctx context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), opts []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execRead(call, wrapped, workDir, opts...)
		})
	})
	registerBuiltin(m, []string{"write"}, func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execWrite(call, wrapped, workDir, execOptionsFrom(o)...)
		})
	})
	registerBuiltin(m, []string{"write_file"}, func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execWriteFileCompat(call, wrapped, workDir, execOptionsFrom(o)...)
		})
	})
	registerBuiltin(m, []string{"edit"}, func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execEdit(call, wrapped, workDir, execOptionsFrom(o)...)
		})
	})
	registerBuiltin(m, []string{"bash", "run_command"}, func(_ context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, progress func(string), opts []toolExecOpt) (string, error) {
		return execBashWithProgress(call, wrapped, workDir, progress, opts...)
	})
	registerBuiltin(m, []string{"powershell", "pwsh"}, func(_ context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, progress func(string), opts []toolExecOpt) (string, error) {
		return execPowershellWithProgress(call, wrapped, workDir, progress, opts...)
	})
	registerBuiltin(m, []string{"ls", "list_dir"}, func(ctx context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execLs(call, wrapped, workDir)
		})
	})
	registerBuiltin(m, []string{"grep"}, func(ctx context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execGrep(call, wrapped, workDir)
		})
	})
	registerBuiltin(m, []string{"find"}, func(ctx context.Context, call ToolCall, _ toolExecOpts, workDir string, wrapped ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return withFileToolTimeout(ctx, call.Name, func(_ context.Context) (string, error) {
			return execFind(call, wrapped, workDir)
		})
	})
	registerBuiltin(m, []string{"question", "ask_user"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execQuestion(ctx, call, o.sessionID, o.questions)
	})
	registerBuiltin(m, []string{"spawn_agent"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execSpawnAgent(ctx, call, o)
	})
	registerBuiltin(m, []string{"agent_status"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execAgentStatus(ctx, call, o)
	})
	registerBuiltin(m, []string{"agent_result"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execAgentResult(ctx, call, o)
	})
	registerBuiltin(m, []string{"team_create"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execTeamCreate(ctx, call, o)
	})
	registerBuiltin(m, []string{"team_status"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execTeamStatus(ctx, call, o)
	})
	registerBuiltin(m, []string{"team_results"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execTeamResults(ctx, call, o)
	})
	registerBuiltin(m, []string{"team_cancel"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execTeamCancel(ctx, call, o)
	})
	registerBuiltin(m, []string{"schedule_create"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execScheduleCreate(ctx, call, o)
	})
	registerBuiltin(m, []string{"schedule_list"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execScheduleList(ctx, call, o)
	})
	registerBuiltin(m, []string{"schedule_cancel"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execScheduleCancel(ctx, call, o)
	})
	registerBuiltin(m, []string{"schedule_resume"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execScheduleResume(ctx, call, o)
	})
	registerBuiltin(m, []string{"schedule_delete"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execScheduleDelete(ctx, call, o)
	})
	registerBuiltin(m, []string{"codemode"}, func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execCodemode(ctx, call, o, workDir)
	})
	registerBuiltin(m, []string{"exit_plan_mode"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execExitPlanMode(ctx, o.sessionID, o.store, o.planReviews, call)
	})
	registerBuiltin(m, []string{"todo", "todo_write"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execTodo(ctx, call, o.sessionID, o.store)
	})
	registerBuiltin(m, []string{"create_goal", "get_goal", "update_goal"}, func(ctx context.Context, call ToolCall, o toolExecOpts, _ string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execGoalTool(ctx, call, o)
	})
	registerBuiltin(m, []string{"create_worktree"}, func(ctx context.Context, call ToolCall, o toolExecOpts, workDir string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execCreateWorktree(ctx, call, o, workDir)
	})
	registerBuiltin(m, []string{"present"}, func(_ context.Context, call ToolCall, o toolExecOpts, workDir string, _ ConfirmFunc, _ func(string), _ []toolExecOpt) (string, error) {
		return execPresent(call, o, workDir)
	})
	return m
}

// executeToolCtx 是实际分派；各 exec* 通过闭包把 ctx 透传给确认门禁，
// 保持它们原有的 ConfirmFunc 签名不变（测试与独立调用不受影响）。
func executeToolCtx(ctx context.Context, call ToolCall, confirm ConfirmFuncCtx, workDir string, progress func(string), opts ...toolExecOpt) (string, error) {
	wrapped := func(tool, detail string) bool { return confirm(ctx, tool, detail) }
	o := resolveExecOpts(opts)
	// P1（DSH 插件宿主桥）：tools/pre-execute 瀑布——插件可改写/否决工具调用。
	// fail-open：宿主未启用/超时/错误都按原载荷继续（插件是增强面，绝不阻断主流程）。
	if exec, err := getDshPluginHost(ctx); err == nil {
		if res, err := exec.RunWaterfall(ctx, "tools/pre-execute", map[string]any{
			"tool": call.Name, "arguments": call.Arguments,
		}); err == nil && res.Modified {
			if denied, ok := res.Payload["deny"].(string); ok && denied != "" {
				return "已由 DSH 插件否决（tools/pre-execute）：" + denied, nil
			}
			if args, ok := res.Payload["arguments"].(map[string]any); ok {
				call.Arguments = args
			}
		}
	}
	// 计划模式硬闸门：放在 DSH 插件改写之后、MCP/内置执行之前，
	// 确保对最终落地的参数生效（内置工具、MCP 工具、Code Mode 内部调用同覆盖）。
	if err := planModeGate(o, call); err != nil {
		return "", err
	}
	// P5-2：MCP 工具（`<server>_<tool>`）优先路由到 MCP 源；内置工具名不会命中 Resolve。
	// Phase 6：源经工具链注入（o.mcpSource），不再读 GetMCPSource 全局旁路。
	if src := o.mcpSource; src != nil {
		if server, tool, ok := src.Resolve(call.Name); ok {
			return execMCP(ctx, call, wrapped, src, server, tool)
		}
	}
	if h, ok := getBuiltinTools()[call.Name]; ok {
		return h(ctx, call, o, workDir, wrapped, progress, opts)
	}
	out, err := "", fmt.Errorf("未知工具: %s", call.Name)
	// P1：tools/post-execute 瀑布——插件可改写工具结果（含未知工具错误，
	// 与 DSH 的 post-execute 语义一致：只变换结果，不改变成功/失败）。
	// fail-open 同上。
	if exec, herr := getDshPluginHost(ctx); herr == nil {
		if res, werr := exec.RunWaterfall(ctx, "tools/post-execute", map[string]any{
			"tool": call.Name, "arguments": call.Arguments, "result": out, "error": errorText(err),
		}); werr == nil && res.Modified {
			if text, ok := res.Payload["result"].(string); ok {
				return text, err
			}
		}
	}
	return out, err

}

// errorText nil 安全的错误文本化。
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// execOptionsFrom 把统一的可选集合转成 exec* 的局部选项（同一形式）。
// 审计 D2：sessionID 必须转发——read-before-edit 守卫按会话查观察状态，
// 丢弃它会让 write/edit 的守卫静默失效（始终视为无会话语境）。
func execOptionsFrom(o toolExecOpts) []toolExecOpt {
	var out []toolExecOpt
	if o.onDiff != nil {
		out = append(out, withDiffSink(o.onDiff))
	}
	if o.onSnapshot != nil {
		out = append(out, withSnapshotSink(o.onSnapshot))
	}
	if o.sessionID != "" {
		out = append(out, withSessionID(o.sessionID))
	}
	if o.store != nil {
		out = append(out, withStore(o.store))
	}
	if o.subagents != nil {
		out = append(out, withSubagents(o.subagents))
	}
	if o.clock != nil {
		out = append(out, withToolClock(o.clock))
	}
	return out
}

// withToolClock 透传时钟给内部工具调用。
func withToolClock(clk Clock) toolExecOpt {
	return func(o *toolExecOpts) { o.clock = clk }
}

// resolveToolPath 将工具参数路径解析为绝对路径，并强制 containment：
//   - 空路径   → workDir（工具根目录，ls 无参数时默认它）
//   - 相对路径 → 相对 workDir 拼接；`..` 逃逸被拒绝
//   - 绝对路径 → 仅当落在 workDir 内时允许（旧实现「原样允许区外」，与 UI 宣称的
//     「工具以工作区为根」矛盾；见 ANALYSIS.md §1.3 系统边界 / §2 D1）
//
// workDir 为空时保持旧行为（无工作区绑定，由逐次确认门禁兜底）。
func resolveToolPath(workDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return workDir
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else if workDir == "" {
		return p
	} else {
		abs = filepath.Join(workDir, p)
	}
	if workDir != "" && !pathWithin(workDir, abs) {
		// 返回空串让各 exec* 报「路径越界」；绝不能静默解析到工作区外。
		return ""
	}
	return abs
}

// pathWithin 判断 target 是否位于 root 内（含 root 自身）。
// 用 filepath.Rel 而非字符串前缀，避免 C:\ws2 误判为 C:\ws 内。
func pathWithin(root, target string) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." && !filepath.IsAbs(rel))
}

// toolPathContained 对已解析路径做符号链接复验：工作区内的软链可能指向区外，
// os.ReadFile/os.WriteFile 会跟随它。解析真实路径后再验一次 containment。
func toolPathContained(workDir, resolved string) bool {
	if workDir == "" {
		return true // 无工作区时由确认门禁兜底
	}
	if resolved == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		// 文件尚不存在（write 场景）：校验其父目录的真实路径。
		parent := filepath.Dir(resolved)
		if realParent, err2 := filepath.EvalSymlinks(parent); err2 == nil {
			return pathWithin(workDir, realParent)
		}
		return pathWithin(workDir, resolved)
	}
	return pathWithin(workDir, real)
}

// checkToolPath 统一校验路径（resolve + containment），返回可读错误。
// p 为工具参数中的原始 path 值；空值表示「默认工作区」。
func checkToolPath(workDir, p string) (string, error) {
	if workDir == "" {
		// 未绑定工作区：保持旧行为（绝对路径原样、相对原样），由确认门禁兜底。
		pp := strings.TrimSpace(p)
		if pp == "" {
			return "", nil
		}
		return pp, nil
	}
	resolved := resolveToolPath(workDir, p)
	if resolved == "" || !toolPathContained(workDir, resolved) {
		return "", fmt.Errorf("路径越界：工具只能访问工作区 %s 内的文件（收到 %q）", workDir, p)
	}
	return resolved, nil
}

// ParseToolCalls 解析 OpenAI 流式 delta 中的 tool_calls 片段（可能跨多次 delta 分片）。
// 返回已按 index 累积的 ToolCall 列表。片段为 {"index":i,"id":...,"function":{"name":...,"arguments":...}}。
func ParseToolCalls(deltaToolCalls []json.RawMessage, acc map[int]*ToolCall) {
	for _, raw := range deltaToolCalls {
		var d struct {
			Index    int    `json:"index"`
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			continue
		}
		tc, ok := acc[d.Index]
		if !ok {
			tc = &ToolCall{ID: d.ID, Name: d.Function.Name, Arguments: map[string]any{}}
			acc[d.Index] = tc
		}
		if d.ID != "" {
			tc.ID = d.ID
		}
		if d.Function.Name != "" {
			tc.Name = d.Function.Name
		}
		if d.Function.Arguments != "" {
			// 累加参数 JSON 片段（OpenAI 流式按 chunk 分片）
			tc.rawArgs += d.Function.Arguments
		}
	}
}

// argString 从参数 map 取字符串（TrimSpace，适合 path/command 等）。
func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// argRawString 从参数 map 取原始字符串（不 TrimSpace，适合 content/oldText/newText
// 等需要保留空白与换行的内容）。
func argRawString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

// argInt 从参数 map 取整数（兼容 JSON number/string）。
func argInt(args map[string]any, key string) int {
	if args == nil {
		return 0
	}
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil {
			return n
		}
	}
	return 0
}

// argBool 从参数 map 取布尔（兼容 JSON bool/string）。
func argBool(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// truncateLimit 返回单次工具输出的有效字节上限。
//
// 与 truncateOutput / spillToolOutput 共用同一口径，避免「截断点」与
// 「落盘触发点」不一致导致同一份输出在两处被切成不同长度。
func truncateLimit() int {
	_, maxBytes := currentToolOutputLimits()
	// 保守：命令行输出再压到上限的 1/3，避免一次命令吃掉整个窗口。
	limit := maxBytes / 3
	if limit < 4096 {
		limit = 4096
	}
	return limit
}

// truncateOutput 限制工具输出长度，避免超长响应撑爆上下文（保留头部）。
// 上限来自 tool_output 配置（P1-3），默认 51200 字节。
//
// 超限内容会被**落盘**而非丢弃：优先用 spillToolOutput，它会保留头部并
// 附上一行完整文件的路径；本函数仅作为「拿不到落盘能力」时的退化路径
// （测试与不关心完整内容的调用点）。
func truncateOutput(s string) string {
	limit := truncateLimit()
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "\n…[输出截断]"
}

// isWindows 判断当前平台（测试可覆盖）。
func isWindows() bool {
	return os.PathSeparator == '\\'
}

// safeAbs 返回路径的绝对形式（供前端/工具展示）。
func safeAbs(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// toolConfirmRequest 工具确认请求负载（tool:confirm 事件）。
// P3-1：新增 SessionID 与 Perm（规则求值结果），前端据此渲染三态审批框。
type toolConfirmRequest struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	Detail    string `json:"detail"`
	SessionID string `json:"sessionID,omitempty"`
	Action    string `json:"action"`   // 归一化动作（read/edit/shell/...）
	Resource  string `json:"resource"` // 归一化资源（路径/命令/pattern）
}

// toolConfirmTable 待确认的工具调用（请求 ID → 结果 channel）。
// Phase 6 收编单例：可注册进 AppContext，经 confirmFuncCtx 注入，取代全局旁路。
// 前端收到 tool:confirm 事件后调用 RespondToolConfirmChoice 回填结果。
// P3-1：channel 从 bool 升级为 string（"once"|"always"|"reject"）。
type toolConfirmTable struct {
	mu      sync.Mutex
	pending map[string]chan string
}

// toolConfirmRegistry 全局默认实例（作为 AppContext 注册的默认值；测试用）。
var toolConfirmRegistry = &toolConfirmTable{}

// register 登记一个待确认请求。
func (t *toolConfirmTable) register(id string, ch chan string) {
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[string]chan string{}
	}
	t.pending[id] = ch
	t.mu.Unlock()
}

// delete 撤销一个待确认请求。
func (t *toolConfirmTable) delete(id string) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

// respond 回填审批结果（无对应请求时忽略）。
func (t *toolConfirmTable) respond(id, choice string) {
	t.mu.Lock()
	ch := t.pending[id]
	if ch != nil {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if ch != nil {
		select {
		case ch <- choice:
		default:
		}
	}
}

// clearAll 清空全部待确认（连带拒绝语义）。
func (t *toolConfirmTable) clearAll() {
	t.mu.Lock()
	for id := range t.pending {
		ch := t.pending[id]
		delete(t.pending, id)
		if ch != nil {
			select {
			case ch <- "reject":
			default:
			}
		}
	}
	t.mu.Unlock()
}

// requestToolConfirmCtx 询问前端是否批准工具执行（可取消版本）。
// 取消来源：ctx.Done()（StopChat / 应用关闭）、60s 超时、未注册 UI。
// 返回值："once"（仅本次允许）/"always"（总是允许）/"reject"（拒绝），
// 超时/取消/无 UI 一律返回 "reject"（fail closed）。
func requestToolConfirmCtx(ctx context.Context, confirms *toolConfirmTable, tool, detail, sessionID, action, resource string) string {
	if confirms == nil {
		confirms = toolConfirmRegistry
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "reject" // 已取消：无需再弹确认框
	}
	id, err := genID()
	if err != nil {
		return "reject"
	}
	ch := make(chan string, 1)
	confirms.register(id, ch)
	// 无论从哪条路径返回，都撤销登记（防止 UI 迟到的答复写入已废弃 channel）。
	defer confirms.delete(id)

	app := application.Get()
	if app == nil {
		return "reject" // 无 UI（如测试）：默认拒绝
	}
	app.Event.Emit("tool:confirm", toolConfirmRequest{
		ID: id, Tool: tool, Detail: detail, SessionID: sessionID, Action: action, Resource: resource,
	})

	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case choice := <-ch:
		if choice == "" {
			return "reject"
		}
		return choice
	case <-timer.C:
		return "reject"
	case <-ctx.Done():
		return "reject"
	}
}

// requestToolConfirm 兼容旧调用（测试/无取消场景）。
// 三态协议下 "once" 与 "always" 都视为批准；"always" 的持久化由
// confirmFuncCtx 负责（本兼容入口不写规则表）。
// 旧实现把 `== "once"` 之外的情况（含 "always"）再弹一次框，是明确的逻辑缺陷。
func requestToolConfirm(tool, detail string) bool {
	choice := requestToolConfirmCtx(context.Background(), toolConfirmRegistry, tool, detail, "", "", "")
	return choice == "once" || choice == "always"
}

// RespondToolConfirmChoice 前端三态审批的回填（P3-1）。
// choice: "once" | "always" | "reject"；空串按 reject 处理。
func (c *ChatService) RespondToolConfirmChoice(id, choice string) {
	switch choice {
	case "once", "always", "reject":
	default:
		choice = "reject"
	}
	c.toolConfirms().respond(id, choice)
}

// respondToolConfirmChoice 内部回填（全局回退，测试用）。
func respondToolConfirmChoice(id, choice string) {
	toolConfirmRegistry.respond(id, choice)
}
