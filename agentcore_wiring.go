package main

// agentcore_wiring.go — Agent Core 接口的现有实现适配与组合接线（Phase 1）。
//
// 本文件把蓝图契约层与现有代码连接：SQLite 存储、内置工具、SSE 模型、Wails 事件、
// 权限集、资源发现各自适配为接口实现，并抽出模型流式纯核心 streamModelCore，
// 供 ModelProvider 与 ChatService.streamOnce 共用（行为不变）。

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 编译期断言：现有实现满足契约。
var (
	_ SessionStoreIface = (*SessionStore)(nil)
	_ PolicyLayer       = (*PermissionSet)(nil)
	_ ToolRegistry      = builtinToolRegistry{}
	_ ModelProvider     = sseModelProvider{}
	_ EventBus          = wailsEventBus{}
	_ ResourceLoader    = defaultResourceLoader{}
)

// ContextView 是 *SessionStore.contextView 的导出别名，使 SessionStore 接口可用导出方法满足。
func (s *SessionStore) ContextView(sessionID string) (*ContextView, error) {
	return s.contextView(sessionID)
}

// builtinToolRegistry 内置工具注册表适配器：Definitions 直接返回 ToolDefinition，
// Execute 走 executeToolCtx。MCP / code mode / question / todo 的统一准入在 Phase 5
// 并入本注册表（蓝图 §4.3）。
type builtinToolRegistry struct{}

func (builtinToolRegistry) Definitions(context.Context) []map[string]any {
	return ToolDefinition()
}

func (builtinToolRegistry) Execute(ctx context.Context, call ToolCall, confirm ConfirmFuncCtx, workDir string, progress func(string)) (string, error) {
	return executeToolCtx(ctx, call, confirm, workDir, progress)
}

// sseModelProvider SSE 模型提供者适配器：委托 streamModelCore。
type sseModelProvider struct{}

func (sseModelProvider) Complete(ctx context.Context, baseURL, apiKey, model, reasoningEffort string, conversation []reqMessage, tools []map[string]any, onDelta func(delta, reasoning string), onUsage func(*usageInfo)) ([]*ToolCall, bool, error) {
	return streamModelCore(ctx, baseURL, apiKey, model, reasoningEffort, conversation, tools, onDelta, onUsage)
}

// wailsEventBus Wails 事件适配器：把核心 Event 翻译为 Wails 事件。无 UI 时静默跳过。
type wailsEventBus struct{}

func (wailsEventBus) Emit(ev Event) {
	app := application.Get()
	if app == nil {
		return
	}
	app.Event.Emit(ev.Type, ev.Payload)
}

// defaultResourceLoader 资源发现 + 系统提示组装适配器：包装现有自由函数。
type defaultResourceLoader struct{}

func (defaultResourceLoader) AgentsFiles(workRoot string) []string {
	return collectAgentsFiles(workRoot, 5)
}

func (defaultResourceLoader) InstructionFiles(workRoot string, globs []string) []string {
	return collectInstructionFiles(workRoot, globs, 5)
}

func (defaultResourceLoader) Skills(workRoot string) []Skill {
	return discoverSkills(workRoot)
}

func (defaultResourceLoader) PromptTemplates(workRoot string) []promptTemplate {
	return discoverPromptTemplates(workRoot)
}

// SystemPrompt 系统提示组装的唯一函数（蓝图 §4.4，Phase 4）。
// 按固定顺序返回需前置的 system 消息：skills → AGENTS/globs → plan → tool guidance。
// AGENTS/globs 与 skills **刻意与 UseTools 无关**——P29/P41 的「指引挂在工具开关下」
// 错误在此结构上不再可能。
func (defaultResourceLoader) SystemPrompt(req SystemPromptRequest) []ChatMessage {
	var out []ChatMessage
	if sk := skillsGuidance(discoverSkills(req.WorkRoot)); sk != "" {
		out = append(out, ChatMessage{Role: "system", Content: sk})
	}
	if g := agentsGuidance(req.WorkRoot, req.Globs); g != "" {
		out = append(out, ChatMessage{Role: "system", Content: g})
	}
	if req.PlanGuidance != "" {
		out = append(out, ChatMessage{Role: "system", Content: req.PlanGuidance})
	}
	if req.UseTools {
		out = append(out, ChatMessage{Role: "system", Content: toolGuidanceText(req.WorkRoot)})
	}
	return out
}

// NewAgentCore 组装 Agent Core。store 可为 nil（无头测试场景），其余为值适配器。
func NewAgentCore(store SessionStoreIface, tools ToolRegistry, model ModelProvider, policy PolicyLayer, bus EventBus, resources ResourceLoader) *AgentCore {
	return &AgentCore{
		Store:     store,
		Tools:     tools,
		Model:     model,
		Policy:    policy,
		Bus:       bus,
		Resources: resources,
	}
}

// streamModelCore 模型流式调用的纯核心：构造请求、SSE 解析、增量回调、usage 回调，
// 返回最终工具调用与终止标志。不涉及 Wails 事件、usage 落库或 DSH 插件宿主——
// 这些是调用方（ChatService / 传输适配器）的职责。与 ChatService.streamOnce 共用，
// 行为保持不变。
func streamModelCore(ctx context.Context, baseURL, apiKey, model, reasoningEffort string, conversation []reqMessage, tools []map[string]any, onDelta func(delta, reasoning string), onUsage func(*usageInfo)) ([]*ToolCall, bool, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := newChatRequestRaw(reqCtx, baseURL, apiKey, model, conversation, reasoningEffort, tools)
	if err != nil {
		return nil, false, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("网络请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := extractAPIError(string(body), resp.StatusCode)
		return nil, false, &APIError{Status: resp.StatusCode, Msg: msg}
	}

	acc := map[int]*ToolCall{}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	finish := ""
	sawTerminal := false
	var lastUsage *usageInfo
	var block []string
	flush := func() error {
		if len(block) == 0 {
			return nil
		}
		f, _ := parseSSEFrame(block)
		block = block[:0]
		if f.apiError != "" {
			return fmt.Errorf("%s", f.apiError)
		}
		if f.done {
			sawTerminal = true
		}
		if len(f.toolCalls) > 0 {
			ParseToolCalls(f.toolCalls, acc)
		}
		if f.content != "" && onDelta != nil {
			onDelta(f.content, "")
		}
		if f.reasoning != "" && onDelta != nil {
			onDelta("", f.reasoning)
		}
		if f.usage != nil {
			lastUsage = f.usage
		}
		if f.terminal {
			finish = f.finish
			sawTerminal = true
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return nil, false, err
			}
			continue
		}
		block = append(block, line)
	}
	if err := flush(); err != nil {
		return nil, false, err
	}
	if err := scanner.Err(); err != nil {
		if reqCtx.Err() != nil {
			return nil, false, fmt.Errorf("读取响应流中断: %w", reqCtx.Err())
		}
		return nil, false, fmt.Errorf("读取响应流失败: %w", err)
	}
	if reqCtx.Err() != nil {
		return nil, false, fmt.Errorf("请求已取消: %w", reqCtx.Err())
	}
	if !sawTerminal {
		return nil, false, fmt.Errorf("响应流被截断（未收到 [DONE] 或 finish_reason）")
	}
	if onUsage != nil && lastUsage != nil {
		onUsage(lastUsage)
	}
	ordered := orderedToolCalls(acc)
	if len(ordered) > 0 && (finish == "tool_calls" || finish == "") {
		return ordered, false, nil
	}
	return ordered, true, nil
}
