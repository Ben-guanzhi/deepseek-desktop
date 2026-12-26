package main

// P5-1 内部钩子体系（Internal Hooks）。
//
// 按 Pi 的事件命名设计 Go 侧钩子：session_start / turn_end / tool_call /
// tool_result / compaction / prompt。先做**内部**注册——没有外部插件加载、
// 没有 manifest、不做动态发现；目标是让主流程的关键决策点（准入、工具调用、
// 工具结果、压缩、轮次）可被横切逻辑复用，而不污染 ChatService 的核心循环。
//
// 与 Context Paradigm 的对应（论文 §3.2）：
//   - 钩子是**横切关注点**，不改变组件职责边界；
//   - 钩子注册是**声明式**的（name + handler），由注册表统一调度；
//   - 钩子失败**按职责分类降级**（借鉴 K8s admission webhook 的 failurePolicy
//     与 OpenPolicyAgent 的「安全闸门 fail-closed，通知审计 fail-open」）：
//       · 安全拦截点（HookToolCall）：handler 失败/超时 → fail-closed 阻止工具执行，
//         并在 HookOutcome.Err / BlockReason 中记录阻断原因，绝不在门卫失灵时裸奔；
//       · 非安全/通知类钩子（session_start/turn_end/tool_result/compaction/prompt）：
//         fail-open 记日志继续主流程（与 compaction 失败降级策略一致）。

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

// HookName 钩子名（对齐 Pi 的事件命名）。
type HookName string

const (
	// HookSessionStart 一轮对话开始（会话已选定、即将发起首次模型请求）。
	HookSessionStart HookName = "session_start"
	// HookTurnEnd 一轮对话结束（工具循环已结束、回复已落盘或失败）。
	HookTurnEnd HookName = "turn_end"
	// HookToolCall 工具调用前：可 Block 阻止、或改写参数（Rewrite）。
	HookToolCall HookName = "tool_call"
	// HookToolResult 工具结果后：可改写返回给模型的文本（Rewrite）。
	HookToolResult HookName = "tool_result"
	// HookCompaction 上下文压缩：可改写待摘要的对话与/或摘要文本。
	HookCompaction HookName = "compaction"
	// HookPrompt 消息准入前：可改写单条消息内容（Rewrite）。
	HookPrompt HookName = "prompt"
)

// HookEvent 钩子输入。只携带钩子需要的最小上下文；
// 未使用的字段为零值（例如 tool_call 钩子的 ToolResult 为空）。
type HookEvent struct {
	SessionID string

	// 工具相关（HookToolCall / HookToolResult）
	ToolName   string
	ToolArgs   map[string]any
	ToolResult string

	// 提示相关（HookPrompt / HookCompaction）
	PromptRole    string
	PromptContent string

	// 压缩相关（HookCompaction）
	CompactionPrompt  string
	CompactionSummary string
}

// HookOutcome 钩子返回值。
type HookOutcome struct {
	// Block 为 true 时阻止动作：tool_call 跳过执行；其余钩子忽略该字段。
	Block bool
	// Rewrite 非空时替换对应文本（工具参数为 JSON 文本；工具结果/提示为消息文本）。
	Rewrite string
	// Err 非 nil 时钩子执行失败。非安全钩子仅记录日志继续；安全钩子（HookToolCall）
	// 触发 fail-closed（Block=true 且 Err 保留具体原因）。
	Err error
	// BlockReason 非空时作为阻止工具执行的原因返回给模型（空则沿用默认阻止文案）。
	BlockReason string
	// Disabled 标记该结果源于「已停用的安全插件」（区别于 handler 主动 Block）。
	Disabled bool
}

// isSecurityGateHook 判断钩子是否为安全拦截闸门（门卫）。
// 只有 tool_call 在副作用发生之前决定是否放行；其余钩子只影响上下文/结果文本或仅做审计通知。
func isSecurityGateHook(name HookName) bool {
	return name == HookToolCall
}

// HookHandler 钩子处理函数。
type HookHandler func(ctx context.Context, ev *HookEvent) (HookOutcome, error)

// HookDispatcher 由 ChatService 提供，供工具循环等被钩子横切的代码调用钩子。
// 传入 nil 表示无钩子注册。
type HookDispatcher func(ctx context.Context, name HookName, ev *HookEvent) HookOutcome

// Hook 一条注册的钩子。
// 字段为 Disabled（而非 Enabled）：零值 false 即「启用」，这样结构体字面量
// {Name, Handler} 天然启用，无需显式设置 Enabled。要临时关闭请用
// SetEnabled(id, false) 或构造时传 Disabled: true。
type Hook struct {
	ID       string      `json:"id"`
	Name     HookName    `json:"name"`
	Disabled bool        `json:"disabled"`
	Handler  HookHandler `json:"-"` // 函数不可序列化：不暴露给前端
}

// HookRegistry 内部钩子注册表（并发安全）。
// 同一 name 可注册多个 handler，按注册顺序执行；首个 Block 生效即停。
type HookRegistry struct {
	mu    sync.RWMutex
	hooks map[HookName][]Hook
}

// NewHookRegistry 创建空注册表。
func NewHookRegistry() *HookRegistry {
	return &HookRegistry{hooks: make(map[HookName][]Hook)}
}

// Register 注册一条钩子；ID 为空时按 name+序号自动生成。
func (r *HookRegistry) Register(h Hook) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h.ID == "" {
		h.ID = fmt.Sprintf("%s#%d", h.Name, len(r.hooks[h.Name]))
	}
	r.hooks[h.Name] = append(r.hooks[h.Name], h)
	return h.ID
}

// Unregister 按 ID 移除一条钩子。
func (r *HookRegistry) Unregister(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, list := range r.hooks {
		for i, h := range list {
			if h.ID == id {
				r.hooks[name] = append(list[:i], list[i+1:]...)
				return true
			}
		}
	}
	return false
}

// SetEnabled 启用/禁用某条钩子（enabled=false 即置 Disabled=true）。
func (r *HookRegistry) SetEnabled(id string, enabled bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, list := range r.hooks {
		for i, h := range list {
			if h.ID == id {
				list[i].Disabled = !enabled
				return true
			}
		}
	}
	return false
}

// List 返回所有已注册钩子（按 name、ID 排序，便于 UI/调试展示）。
func (r *HookRegistry) List() []Hook {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Hook
	for _, list := range r.hooks {
		out = append(out, list...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Dispatch 执行 name 对应的全部已启用钩子。
//
// 返回聚合结果：任一钩子 Block=true 则聚合 Block=true（首个即停）；
// Rewrite 取**最后一个**非空的 handler 结果（后注册者覆盖先注册者，
// 与 Σinter 右偏覆盖一致）。handler 返回的 error 被收集到 errs：
// 非安全钩子出错不中断后续 handler 与主流程（fail-open）；
// 安全闸门（HookToolCall）出错立即 fail-closed（out.Block=true, out.Err=错误）。
func (r *HookRegistry) Dispatch(ctx context.Context, name HookName, ev *HookEvent) (HookOutcome, []error) {
	r.mu.RLock()
	list := append([]Hook(nil), r.hooks[name]...)
	r.mu.RUnlock()

	var (
		out  HookOutcome
		errs []error
	)
	security := isSecurityGateHook(name)
	for _, h := range list {
		if h.Disabled || h.Handler == nil {
			continue
		}
		// 若前一个 handler 已 Block，不再执行后续（顺序语义）。
		if out.Block {
			break
		}
		res, err := h.Handler(ctx, ev)
		if err == nil {
			err = res.Err
		}
		if err != nil {
			wrapped := fmt.Errorf("hook %s/%s: %w", h.ID, name, err)
			errs = append(errs, wrapped)
			if security {
				out.Block = true
				out.Err = wrapped
				out.BlockReason = wrapped.Error()
				break
			}
		}
		if res.Block {
			out.Block = true
			if res.BlockReason != "" {
				out.BlockReason = res.BlockReason
			}
		}
		if res.Rewrite != "" {
			out.Rewrite = res.Rewrite
		}
	}
	return out, errs
}

// Enabled 判断某 name 是否有至少一个已启用 handler。
func (r *HookRegistry) Enabled(name HookName) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, h := range r.hooks[name] {
		if !h.Disabled && h.Handler != nil {
			return true
		}
	}
	return false
}

// applyPromptHooks 对消息序列应用 HookPrompt（准入前改写单条消息内容）。
// 返回**新切片**，绝不修改入参底层数组——避免污染共享的 contextSource
// （同一轮可能多次调用 buildConversation：初始与溢出恢复）。
func applyPromptHooks(ctx context.Context, dispatch HookDispatcher, sessionID string, msgs []ChatMessage) []ChatMessage {
	if dispatch == nil || len(msgs) == 0 {
		return msgs
	}
	out := make([]ChatMessage, len(msgs))
	copy(out, msgs)
	for i := range out {
		res := dispatch(ctx, HookPrompt, &HookEvent{
			SessionID:     sessionID,
			PromptRole:    out[i].Role,
			PromptContent: out[i].Content,
		})
		if res.Rewrite != "" {
			out[i].Content = res.Rewrite
		}
	}
	return out
}
