package main

// extension.go — Extension Host（蓝图 §4.3，Phase 5）。
//
// 把四套扩展机制中的三套拦截/工具载体（进程内钩子、外部 stdio 插件、MCP）
// 统一为一个 Extension 接口与一条分发管线：
//   - 内置钩子 → 外部拦截器 → 插件 Block 覆盖一切（保留 P51 安全闸门语义）；
//   - 工具执行管线只面对 Extension.Caps().Tools()；
//   - Shutdown 统一生命周期（A5 超时重建等上升为 Host 职责）。

import (
	"context"
	"log"
	"sync"
)

// Caps 一个扩展声明的能力。
type Caps struct {
	// Tools 提供的工具定义（OpenAI function 格式）；无工具能力为空。
	Tools []map[string]any
}

// Extension 统一扩展点（蓝图 §4.3）。三类载体都实现它：
//   - 进程内钩子：提供拦截器（Dispatch）；
//   - 外部 stdio 插件：提供拦截器（Dispatch）；
//   - MCP 服务器：提供工具（Caps.Tools），不参与拦截。
type Extension interface {
	ID() string
	Caps() Caps
	Dispatch(ctx context.Context, name HookName, ev *HookEvent) HookOutcome
	Shutdown(ctx context.Context) error
}

// ExtensionHost 单一扩展宿主：持有扩展列表，提供统一分发、工具合并与生命周期。
type ExtensionHost struct {
	mu   sync.RWMutex
	exts []Extension
}

// NewExtensionHost 创建空宿主。
func NewExtensionHost() *ExtensionHost {
	return &ExtensionHost{}
}

// Register 注册一个扩展（按注册顺序参与分发）。
func (h *ExtensionHost) Register(ext Extension) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.exts = append(h.exts, ext)
}

// Dispatch 统一拦截分发：按注册顺序执行各扩展的 Dispatch。
// 语义：任一扩展 Block 即整体 Block（Block 覆盖改写）；Rewrite 取最后一个非空。
func (h *ExtensionHost) Dispatch(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	h.mu.RLock()
	exts := append([]Extension(nil), h.exts...)
	h.mu.RUnlock()

	var out HookOutcome
	for _, ext := range exts {
		o := ext.Dispatch(ctx, name, ev)
		if o.Block {
			out.Block = true
			out.Rewrite = "" // Block 优先：改写无意义
			if o.Err != nil || o.BlockReason != "" {
				// 安全闸门的失败阻断原因优先保留（不被后续普通 Block 吞掉诊断信息）。
				if out.Err == nil {
					out.Err = o.Err
				}
				if out.BlockReason == "" {
					out.BlockReason = o.BlockReason
				}
			}
		} else if out.Rewrite == "" && o.Rewrite != "" {
			out.Rewrite = o.Rewrite
		}
	}
	return out
}

// Tools 合并所有扩展声明的工具定义。
func (h *ExtensionHost) Tools(ctx context.Context) []map[string]any {
	h.mu.RLock()
	exts := append([]Extension(nil), h.exts...)
	h.mu.RUnlock()
	var out []map[string]any
	for _, ext := range exts {
		out = append(out, ext.Caps().Tools...)
	}
	return out
}

// Shutdown 逆序关闭所有扩展（统一生命周期）。
func (h *ExtensionHost) Shutdown(ctx context.Context) {
	h.mu.Lock()
	exts := append([]Extension(nil), h.exts...)
	h.exts = nil
	h.mu.Unlock()
	for i := len(exts) - 1; i >= 0; i-- {
		if err := exts[i].Shutdown(ctx); err != nil {
			log.Printf("扩展 %q 关闭失败: %v", exts[i].ID(), err)
		}
	}
}

// hookExtension 进程内钩子载体：把 HookRegistry 适配为 Extension。
type hookExtension struct {
	r *HookRegistry
}

func (e *hookExtension) ID() string                     { return "hooks" }
func (e *hookExtension) Caps() Caps                     { return Caps{} }
func (e *hookExtension) Shutdown(context.Context) error { return nil }

func (e *hookExtension) Dispatch(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	if e.r == nil || !e.r.Enabled(name) {
		return HookOutcome{}
	}
	out, errs := e.r.Dispatch(ctx, name, ev)
	for _, err := range errs {
		if isSecurityGateHook(name) {
			log.Printf("内部安全钩子失败（%s，fail-closed 阻断）: %v", name, err)
		} else {
			log.Printf("内部钩子失败（%s，fail-open 降级继续）: %v", name, err)
		}
	}
	return out
}

// pluginExtension 外部 stdio 插件载体：把 externalPluginRegistry 适配为 Extension。
type pluginExtension struct {
	r *externalPluginRegistry
}

func (e *pluginExtension) ID() string { return "external-plugins" }
func (e *pluginExtension) Caps() Caps { return Caps{} }
func (e *pluginExtension) Shutdown(context.Context) error {
	if e.r != nil {
		e.r.Shutdown()
	}
	return nil
}

func (e *pluginExtension) Dispatch(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	if e.r == nil {
		return HookOutcome{}
	}
	return e.r.dispatch(ctx, name, ev)
}

// mcpExtension MCP 服务器载体：提供工具能力，不参与拦截分发。
type mcpExtension struct {
	r *MCPRegistry
}

func (e *mcpExtension) ID() string { return "mcp" }

func (e *mcpExtension) Caps() Caps {
	if e.r == nil {
		return Caps{}
	}
	return Caps{Tools: e.r.ToolDefinitions(context.Background())}
}

func (e *mcpExtension) Dispatch(context.Context, HookName, *HookEvent) HookOutcome {
	return HookOutcome{}
}

func (e *mcpExtension) Shutdown(context.Context) error {
	if e.r != nil {
		e.r.Shutdown()
	}
	return nil
}
