package main

// agentcore.go — DeepSeek Desktop 架构重设计（对照 Pi SDK）的契约层。
//
// 本文件定义蓝图「四、重设计蓝图」中 Agent Core 的四个核心接口与事件/会话表面：
// SessionStore / ToolRegistry / ModelProvider / EventBus，以及 PolicyLayer /
// ResourceLoader 两个配套契约。接口只描述「核心需要什么」，不绑定 Wails 或任何
// 具体实现；SQLite 存储、内置工具、SSE 模型、Wails 事件等都是这些接口的实现。
//
// Phase 1（接口抽取，无行为变化）：本文件只定义契约与组合结构，调用方迁移见
// 迁移路径 Phase 2–7。

import "context"

// Event 会话域类型化事件。核心只产生 Event，由传输适配器翻译为具体客户端协议
// （Wails 事件名 / RPC JSONL 行）。Type 即目标传输的事件名，Payload 为已序列化负载。
type Event struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID,omitempty"`
	Payload   any    `json:"payload,omitempty"`
}

// SessionStoreIface 会话存储核心契约（蓝图 §4.2）。
//
// 现有 SQLite 实现（*SessionStore）满足本接口；蓝图要求「追加条目 / 投影 /
// 活动叶子 / fork / 搜索 / 导出导入」的最小接缝，方法名沿用现有导出方法，
// 使抽取不改变行为。ContextView 为 contextView 的导出别名（见 agentcore_wiring.go）。
//
// 注：接口命名为 SessionStoreIface，以避开与现有具体类型 SessionStore 的同名冲突。
type SessionStoreIface interface {
	GetSession(sessionID string) (*Session, error)
	GetMessages(sessionID string) ([]StoredMessage, error)
	GetMessagesRaw(sessionID string) ([]StoredEntry, error)
	AppendMessageFull(sessionID, role, content, reasoning string, attachments []MessageAttachment, diffs []ToolDiff, usage *usageInfo, autoTitle bool) error
	AppendMessageWithUsage(sessionID, role, content, reasoning string, usage *usageInfo, autoTitle bool) error
	AppendMessageWithDiffs(sessionID, role, content, reasoning string, diffs []ToolDiff, autoTitle bool) error
	SetActiveLeaf(sessionID, uid string) error
	ForkSession(sessionID, leafUID, workspaceID string) (string, error)
	CloneSession(sessionID, workspaceID string) (string, error)
	SearchMessages(query string, limit, offset int) ([]SearchResult, error)
	ExportSessionsJSON() ([]byte, error)
	ImportSessionsJSON(jsonData []byte) error
	ParentSessionID(sessionID string) (string, error)
	GetGoal(sessionID string) (*Goal, error)
	ContextView(sessionID string) (*ContextView, error)
}

// ToolRegistry 工具注册与执行核心契约（蓝图 §4.3 的前置）。
//
// 统一承载内置工具、MCP 工具、code mode、question/todo 的准入与门禁；现有
// 实现由 ToolDefinition() 与 executeToolCtx 适配（见 agentcore_wiring.go）。
type ToolRegistry interface {
	// Definitions 返回发送给模型的 tools 定义（OpenAI function 格式）。
	Definitions(ctx context.Context) []map[string]any
	// Execute 执行一次工具调用，返回结果文本。confirm 为规则感知的确认门禁。
	Execute(ctx context.Context, call ToolCall, confirm ConfirmFuncCtx, workDir string, progress func(string)) (string, error)
}

// ModelProvider 模型流式调用核心契约（蓝图 §4.5）。
//
// 蓝图形态为 Stream(...) <-chan StreamEvent；本接口以现有 SSE 回调式落地：
// onDelta 承载流式增量（delta / reasoning），onUsage 承载每轮 usage，返回值承载
// 最终工具调用与终止标志。接口之外不存在第二条发请求路径。
type ModelProvider interface {
	Complete(ctx context.Context, baseURL, apiKey, model, reasoningEffort string, conversation []reqMessage, tools []map[string]any, onDelta func(delta, reasoning string), onUsage func(*usageInfo)) ([]*ToolCall, bool, error)
}

// EventBus 会话域事件总线契约（蓝图 §4.1）。核心只经此发出 Event，
// 不直接依赖 Wails；Wails 事件适配器是其中一个实现（见 agentcore_wiring.go）。
type EventBus interface {
	Emit(ev Event)
}

// PolicyLayer 权限与确认门禁契约（蓝图 §4.3 PolicyLayer）。
// 现有 *PermissionSet 直接满足（Evaluate / AddAllow）。
type PolicyLayer interface {
	Evaluate(action, resource string) string
	AddAllow(action, resource string) error
}

// SystemPromptRequest 一次系统提示组装的输入（蓝图 §4.4）。
// 只承载资源发现与注入所需的参数；会话级目标提示（goal）不在此，由 AgentSession 追加。
type SystemPromptRequest struct {
	WorkRoot     string
	Globs        []string
	UseTools     bool
	PlanGuidance string
}

// ResourceLoader 资源发现 + 系统提示组装契约（蓝图 §4.4，Phase 4 统一）。
//
// 发现面：AGENTS.md、instruction globs、skills、prompt 模板收进同一接口；
// 组装面：SystemPrompt 是系统提示组装的**唯一函数**，按固定顺序返回需前置的
// system 消息（skills → AGENTS/globs → plan → tool guidance），使 P29/P41 这类
// 「指引挂在 UseTools 下」的错误失去栖息地。现有自由函数由 defaultResourceLoader 适配。
type ResourceLoader interface {
	AgentsFiles(workRoot string) []string
	InstructionFiles(workRoot string, globs []string) []string
	Skills(workRoot string) []Skill
	PromptTemplates(workRoot string) []promptTemplate
	SystemPrompt(req SystemPromptRequest) []ChatMessage
}

// QueueBehavior 一次 Prompt 的排队语义（对齐 Pi 的 steer / followUp）。
type QueueBehavior int

const (
	// QueueFollowUp 排队：当前运行结束后再处理（对齐 Pi followUp）。
	QueueFollowUp QueueBehavior = iota
	// QueueSteer 流式中接管：中断当前输出并立即处理（对齐 Pi steer）。
	QueueSteer
)

// sessionRunner AgentSession 的运行表面（蓝图 §4.1）。Prompt 已在 agentsession.go
// 以完整签名实现（携带 sessionID/messages/reasoningEffort/workspacePath）；
// Steer/FollowUp/Events 为后续阶段的队列/事件表面，当前以契约形式保留。
type sessionRunner interface {
	Prompt(ctx *AppContext, sessionID string, messages []ChatMessage, reasoningEffort, workspacePath string) error
	Steer(msg string) error
	FollowUp(msg string) error
	Events() <-chan Event
}

// AgentSession 一次会话的运行核心（蓝图 §4.1）。Phase 2 起承载 run 循环：
// core 提供接口化组件（存储/工具/模型/权限/事件/资源），svc 提供 Runtime Services
// （runs/hooks/mcp/plugins/goal/worktree/确认门禁等）。assistant 落库职责在核心，
// 前端只做渲染缓存——这修复了 P47（子代理无前端时结果恒为空）的结构性缺陷。
type AgentSession struct {
	core *AgentCore
	svc  *ChatService
}

// NewAgentSession 由 AgentCore 与 Runtime Services 构造一个会话运行核心。
func NewAgentSession(core *AgentCore, svc *ChatService) *AgentSession {
	return &AgentSession{core: core, svc: svc}
}

// AgentCore Agent Core 的组合根（蓝图「四、重设计蓝图」）。
// 全部组件均为接口，Core 不依赖 Wails / 前端；Runtime Services 与 Kernel 是它的调用者。
type AgentCore struct {
	Store     SessionStoreIface
	Tools     ToolRegistry
	Model     ModelProvider
	Policy    PolicyLayer
	Bus       EventBus
	Resources ResourceLoader
}
