package main

// 应用层事件契约（ROADMAP P0-3）。
//
// 动机：现有事件只有 chat:delta / chat:reasoning / chat:done / chat:error，
// 前端无法区分「本轮 assistant 回复结束」与「不会再有自动工作了」，也看不到工具进度。
//
// 对齐 Pi 的 JSON 事件流语义（packages/coding-agent/docs/json.md）：
//   - agent_end：一次低层 agent 运行结束，但**不是终态**（重试、溢出恢复、
//     压缩重试、排队消息都还可能继续）
//   - agent_settled：Pi 不会再有自动工作 —— 这才是前端可以解除「生成中」的信号
//   - tool_execution_start / _update / _end：工具生命周期，_end 带 durationMs
//   - compaction_start / compaction_end：压缩进度
//
// 与 Pi 的差异：本项目保留既有 chat:done（前端已在用），agent:settled 作为
// **补充的权威空闲信号**，不破坏向后兼容。

import (
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// AgentSettledEvent 一次会话级运行的最终状态。
// Aborted=true 表示因用户停止（StopChat）或应用关闭而中止。
type AgentSettledEvent struct {
	SessionID string `json:"sessionID"`
	Aborted   bool   `json:"aborted"`
}

// RunningEvent 运行态广播（K2 / DSH_ALIGNMENT_RC3）：
// 后端发起的轮次（goal 自动续跑）不经前端 sendPayload，前端 runningSet 不知道
// 该会话在跑——composer 显示"可输入"（发送会被 RunRegistry 拒绝）、停止按钮消失。
// Begin 成功 → emit(true)；End/defer → emit(false)。前端订阅后并入 runningSet。
type RunningEvent struct {
	SessionID string `json:"sessionID"`
	Running   bool   `json:"running"`
	// Source 区分触发方：user（前端 sendPayload）| goal（自动续跑）| shutdown
	Source string `json:"source,omitempty"`
}

// SubagentSettledEvent 后台子代理结束（B2a）。
//
// 与 agent:settled（会话级「不会再有自动工作」）不同：这个事件是发给**父会话**
// 的通知，载荷里带子会话 ID 与终态，前端据此提示「后台任务完成 / 失败」。
// 子会话自己的 agent:settled 仍由 streamChat 正常发出，两者互不替代。
// TeamSettledEvent 团队结束（B2b）。发给父会话，载荷只带计数与终态，
// 明细由 team_results 取（bounded output：不在事件里塞全部成员结果）。
type TeamSettledEvent struct {
	ParentSessionID string `json:"parentSessionID"`
	TeamID          string `json:"teamID"`
	State           string `json:"state"` // done | partial | cancelled
	MemberCount     int    `json:"memberCount"`
	FailedCount     int    `json:"failedCount"`
}
type SubagentSettledEvent struct {
	ParentSessionID string `json:"parentSessionID"`
	ChildSessionID  string `json:"childSessionID"`
	State           string `json:"state"` // done | failed | cancelled
	Error           string `json:"error,omitempty"`
	Result          string `json:"result,omitempty"`
}

// ToolStartEvent 一个工具调用开始执行。
type ToolStartEvent struct {
	SessionID string `json:"sessionID"`
	CallID    string `json:"callID"`
	Tool      string `json:"tool"`
	Detail    string `json:"detail"` // 参数摘要（路径/命令），供 UI 展示
	Seq       int    `json:"seq"`    // 同一轮内的序号，便于 UI 排序
}

// ToolUpdateEvent 工具执行中的增量输出（对应 Pi 的 partialResult）。
// 仅对会长时间运行的 shell 类工具产生；前端可追加显示。
type ToolUpdateEvent struct {
	SessionID string `json:"sessionID"`
	CallID    string `json:"callID"`
	Partial   string `json:"partial"`
	ElapsedMS int64  `json:"elapsedMS"`
}

// ToolEndEvent 一个工具调用结束（**必然发出**，即使被拒绝或报错）。
type ToolEndEvent struct {
	SessionID  string `json:"sessionID"`
	CallID     string `json:"callID"`
	Tool       string `json:"tool"`
	IsError    bool   `json:"isError"`
	Rejected   bool   `json:"rejected"` // 用户拒绝执行（不是工具错误）
	DurationMS int64  `json:"durationMS"`
	Bytes      int    `json:"bytes"` // 结果字节数，供 UI 决定折叠
}

// CompactionStartEvent 压缩开始。
type CompactionStartEvent struct {
	SessionID       string `json:"sessionID"`
	Reason          string `json:"reason"` // threshold | manual | overflow
	TokensBefore    int    `json:"tokensBefore"`
	MessagesToSum   int    `json:"messagesToSummarize"`
}

// CompactionEndEvent 压缩结束（成功或失败都会发）。
type CompactionEndEvent struct {
	SessionID    string `json:"sessionID"`
	Reason       string `json:"reason"`
	Compacted    bool   `json:"compacted"`
	TokensBefore int    `json:"tokensBefore"`
	TokensAfter  int    `json:"tokensAfter"`
	MessagesKept int    `json:"messagesKept"`
	Error        string `json:"error,omitempty"`
}

// RetryEvent 一次自动重试（P6，对齐 Pi 的 retry.*）。
// 在退避等待**之前**发出，让 UI 能解释「为什么这段时间没有输出」。
type RetryEvent struct {
	SessionID   string `json:"sessionID"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"maxAttempts"`
	DelayMs     int64  `json:"delayMs"`
	Reason      string `json:"reason"`
}

// ChatUsageEvent 一次请求的 token 计量（P0-4）。// 随每次成功请求发出；前端在消息脚注与状态栏显示。
type ChatUsageEvent struct {
	SessionID string    `json:"sessionID"`
	RequestID string    `json:"requestID,omitempty"` // 一次 assistant 回复的标识（多轮工具循环共享）
	Usage     usageInfo `json:"usage"`
}

// emitUsage 发送每请求 usage（provider 未返回 usage 时静默跳过）。
func emitUsage(app *application.App, sessionID string, u *usageInfo) {
	if app == nil || u == nil {
		return
	}
	app.Event.Emit("chat:usage", ChatUsageEvent{SessionID: sessionID, Usage: *u})
}

// ToolDiffEvent 一次写改类工具造成的文件改动（P1-4）。
// 前端据此渲染可折叠的红/绿行 diff；同一消息下可累积多条。
type ToolDiffEvent struct {
	SessionID string `json:"sessionID"`
	CallID    string `json:"callID"`
	Diff      ToolDiff `json:"diff"`
}

// emitToolDiff 发送文件改动事件（二进制/过大/无改动时由 diff.go 先行过滤）。
func emitToolDiff(app *application.App, sessionID, callID string, d ToolDiff) {
	if app == nil {
		return
	}
	d.SessionID = sessionID
	d.CallID = callID
	app.Event.Emit("tool:diff", ToolDiffEvent{SessionID: sessionID, CallID: callID, Diff: d})
}

// ToolObserver 工具生命周期观察者（由 streamChat 注入，避免 tools 直接依赖 UI）。
// ev.Kind 为 "start" | "update" | "end"。
type ToolObserver func(ev ToolEvent)

// ToolEvent 统一的工具生命周期事件（内部表示）。
// Diff 非空时，观察者应把它翻译为 tool:diff 事件。
type ToolEvent struct {
	Kind     string
	Call     ToolCall
	Detail   string
	Partial  string
	Result   string
	Err      error
	Rejected bool
	Elapsed  time.Duration
	Seq      int
	Diff     *ToolDiff
}

// emitToolStart / emitToolUpdate / emitToolEnd 把内部事件翻译为 Wails 事件负载。
// app 为 nil 时静默跳过（单测/无 UI 场景）。
func emitToolStart(app *application.App, sessionID string, ev ToolEvent) {
	if app == nil {
		return
	}
	app.Event.Emit("tool:start", ToolStartEvent{
		SessionID: sessionID,
		CallID:    ev.Call.ID,
		Tool:      ev.Call.Name,
		Detail:    ev.Detail,
		Seq:       ev.Seq,
	})
}

func emitToolUpdate(app *application.App, sessionID, callID string, partial string, elapsed time.Duration) {
	if app == nil || partial == "" {
		return
	}
	app.Event.Emit("tool:update", ToolUpdateEvent{
		SessionID: sessionID,
		CallID:    callID,
		Partial:   partial,
		ElapsedMS: elapsed.Milliseconds(),
	})
}

func emitToolEnd(app *application.App, sessionID string, ev ToolEvent) {
	if app == nil {
		return
	}
	app.Event.Emit("tool:end", ToolEndEvent{
		SessionID:  sessionID,
		CallID:     ev.Call.ID,
		Tool:       ev.Call.Name,
		IsError:    ev.Err != nil,
		Rejected:   ev.Rejected,
		DurationMS: ev.Elapsed.Milliseconds(),
		Bytes:      len(ev.Result),
	})
}

// emitAgentSettled 发送权威的「不会再有自动工作」信号。
//
// Pi 的语义要求：agent_end 之后仍可能有重试/溢出恢复/压缩重试/排队，
// 因此解除「生成中」必须等 settled。本项目在 streamChat 的 defer 里统一发出，
// 保证**任何退出路径**（正常结束、错误、用户停止、压缩后重试）都恰好发一次。
func emitAgentSettled(app *application.App, sessionID string, aborted bool) {
	if app == nil {
		return
	}
	app.Event.Emit("agent:settled", AgentSettledEvent{SessionID: sessionID, Aborted: aborted})
}

// emitRunning 广播运行态（K2）：Begin 成功后 true、End/退出路径 false。
// 前端并入 runningSet——使后端发起的轮次（goal 自动续跑）在 composer 上
// 正确显示"生成中"与停止按钮。app 为 nil（测试/早期）时静默跳过。
func emitRunning(app *application.App, sessionID string, running bool, source string) {
	if app == nil {
		return
	}
	app.Event.Emit("chat:running", RunningEvent{SessionID: sessionID, Running: running, Source: source})
}

// emitSubagentSettled 通知父会话：后台子代理已结束（B2a）。
func emitSubagentSettled(app *application.App, ev SubagentSettledEvent) {
	if app == nil {
		return
	}
	app.Event.Emit("subagent:settled", ev)
}
// emitTeamSettled 通知父会话：团队已结束（B2b）。
func emitTeamSettled(app *application.App, ev TeamSettledEvent) {
	if app == nil {
		return
	}
	app.Event.Emit("team:settled", ev)
}

// emitCompactionStart / emitCompactionEnd 压缩进度。
func emitCompactionStart(app *application.App, sessionID, reason string, tokensBefore, toSummarize int) {
	if app == nil {
		return
	}
	app.Event.Emit("compaction:start", CompactionStartEvent{
		SessionID:     sessionID,
		Reason:        reason,
		TokensBefore:  tokensBefore,
		MessagesToSum: toSummarize,
	})
}

func emitCompactionEnd(app *application.App, sessionID string, out *CompactionOutcome, err error) {
	if app == nil {
		return
	}
	ev := CompactionEndEvent{SessionID: sessionID}
	if out != nil {
		ev.Reason = out.Reason
		ev.Compacted = out.Compacted
		ev.TokensBefore = out.TokensBefore
		ev.TokensAfter = out.TokensAfter
		ev.MessagesKept = out.MessagesKept
	}
	if err != nil {
		ev.Error = err.Error()
	}
	app.Event.Emit("compaction:end", ev)
}

// summarizeDetail 生成工具调用的参数摘要（供 tool:start 的 detail 字段）。
// 与确认弹窗的 detail 语义一致：路径/命令，尽量短。
func summarizeDetail(call ToolCall) string {
	for _, key := range []string{"path", "pattern", "command"} {
		if v, ok := call.Arguments[key].(string); ok && v != "" {
			if len(v) > 200 {
				return v[:200] + "…"
			}
			return v
		}
	}
	return ""
}

// isToolRejection 判断工具结果是否为「用户拒绝」（与 exec* 的返回文案约定一致）。
func isToolRejection(result string) bool {
	const marker = "用户拒绝"
	return len(result) >= len(marker) && result[:len(marker)] == marker
}