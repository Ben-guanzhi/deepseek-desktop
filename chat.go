package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// httpClient 共享 HTTP 客户端。流式响应可能持续较久，不设整体超时，
// 由请求 Context 在应用退出时统一取消。
//
// 审计 C3（2026-11-16）：连接建立与响应头必须有界——对端挂起（TCP 建连后
// 不回包）会让工具循环无限等待。Transport 级超时只约束「拨号 / TLS / 响应头」，
// **不影响已建立的流式响应体**（模型推理在 body 里流式传输，不受这些超时约束）。
var httpClient = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		MaxIdleConns:          20,
		IdleConnTimeout:       90 * time.Second,
	},
}

// ChatMessage 一条对话消息。Role 为 "system" / "user" / "assistant" / "tool"。
// Attachments 支持多模态输入（图片 → image_url，文本文件 → 内联文本）。
type ChatMessage struct {
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
}

// chatDelta 事件负载：一次流式增量。
// SessionID 让前端在**并行多会话**时把增量归到正确的会话缓冲区（P4）。
type chatDelta struct {
	Delta     string `json:"delta"`
	SessionID string `json:"sessionID,omitempty"`
}

// settingsProvider 抽象设置读取；拦截器可返回覆盖视图（scopedSettings）。
// 对应论文 §3.2 Σinter：读取时元数据可覆盖组件提供的值（右偏）。
type settingsProvider interface {
	GetSettings() Settings
}

// ChatOverride 一次请求的设置覆盖（如临时切换模型/地址/推理档位），仅本次请求生效。
// 经隔离上下文（Σiso）+ 右偏拦截器（Σinter）应用，不泄漏到共享设置。
type ChatOverride struct {
	Model           string `json:"model"`
	BaseURL         string `json:"baseURL"`
	ReasoningEffort string `json:"reasoningEffort"` // OpenAI 推理档位（网关映射），如 "high"
}

// scopedSettings 在共享设置之上叠加请求级覆盖（右偏：override 覆盖 base）。
// ScopedBaseURL 是构造时由 override 推导的纯标记：resolveChatEndpoint 必须尊重它，
// 不能被网关探测结果二次覆盖（否则「临时切换地址」形同虚设）。
type scopedSettings struct {
	base          settingsProvider
	override      ChatOverride
	ScopedBaseURL bool
}

// GetSettings 返回覆盖后的设置：非空 override 字段覆盖 base 对应字段（无副作用）。
func (s *scopedSettings) GetSettings() Settings {
	st := s.base.GetSettings()
	if s.override.Model != "" {
		st.Model = s.override.Model
	}
	if s.override.BaseURL != "" {
		st.BaseURL = s.override.BaseURL
	}
	return st
}

// isScopedBaseURL 实现 scopedBaseURLMarker（B3：provider 可能被项目层包装，
// resolveChatEndpointFor 必须经接口而非硬断言识别这一标记）。
func (s *scopedSettings) isScopedBaseURL() bool { return s.ScopedBaseURL }

// ChatService 调用 DeepSeek（OpenAI 兼容）接口，实现流式对话。
// 对应 shi-spatiotemporal-composability 论文 §3.3 Context Paradigm：
// 组件通过 AppContext 声明/解析依赖（settings、sessionStore），不直接持有具体服务指针。
//
// P4：并发控制从「服务级单例」改为「每会话 run 注册表」——
// 不同会话可同时生成（受并发上限约束），同一会话仍严格串行。
type ChatService struct {
	ctx  *AppContext
	runs *RunRegistry

	// confirmMu 串行化工具确认（P1-1）。
	// 同一轮多个 tool_call 并行执行时，若不加锁会同时弹出 N 个确认框，
	// 用户无法判断先后、也会互相覆盖 UI 状态。这里保证「一次只问一个」。
	confirmMu sync.Mutex

	// perms 权限规则集（P3-1）：有序规则表，最后一条匹配生效，无匹配默认 ask。
	// 在 NewChatService 里按数据目录加载；规则文件缺失时行为与旧版完全一致。
	perms *PermissionSet

	// hooks 内部钩子注册表（P5-1）：session_start/turn_end/tool_call/
	// tool_result/compaction/prompt。先内部注册，不做外部插件加载。
	hooks *HookRegistry

	// mcp MCP 注册表（P5-2，local stdio 子集）：服务器配置来自 settings，
	// 启动时异步同步并注入进程级 MCP 工具源（GetMCPSource）。
	mcp *MCPRegistry

	// worktrees 会话 → Git worktree 映射（P5-4）：并行会话各自占一个 worktree，
	// 工具的工作根随之切换，实现文件系统层的 Σiso 隔离。
	worktrees *WorktreeRegistry

	// plugins 外部插件注册表（C2）：六类钩子事件经 stdio 暴露给本机可执行文件。
	plugins *externalPluginRegistry

	// lastUsage 每会话最后一次请求的 token 计量（P0-4）。
	// 事件派发是异步的，而前端在 StreamChat 返回后立刻落盘；为避免竞态丢数据，
	// 这里同步缓存，前端通过 GetLastUsage 主动拉取（不依赖事件时序）。
	usageMu   sync.Mutex
	lastUsage map[string]*usageInfo

	// compactionThrashMu 守护 compactionThrash（压缩 thrashing 检测，Claude Code 对齐）。
	compactionThrashMu sync.Mutex
	compactionThrash   map[string]*compactionThrash

	// goalArmed 自动续跑许可（D1，审计对齐 DSH goal-round-driver 的 process-local
	// armed 标志）：目标状态本身持久化（session_goals 表），但「要不要自动续跑」
	// 是进程本地决策——session resume/fork 后需 resume 动作重 arm（与 DSH 语义一致）。
	// 由 goalRoundMu 保护。
	goalRoundMu sync.Mutex
	goalArmed   map[string]bool

	// core Agent Core 组合根（蓝图 Phase 1）：把存储/工具/模型/权限/事件/资源
	// 收拢为接口，供 Phase 2–7 的调用方迁移。构造时由现有实现接线，行为不变。
	core *AgentCore

	// ext Extension Host（蓝图 Phase 5）：统一进程内钩子、外部插件、MCP 三类扩展
	// 的拦截分发与生命周期。
	ext *ExtensionHost

	// clockFn 本服务使用的时钟（默认真实时钟；测试可注入 SimulatedClock）。
	clockFn Clock

	// approvalOverrideMu 保护 approvalOverride；非 nil 时替代 Wails 弹窗（如 RPC 双向审批桥）。
	approvalOverrideMu sync.RWMutex
	approvalOverride   func(ctx context.Context, sessionID, tool, detail, action, resource string) string
}

// setApprovalOverride 设置/清除工具审批回调（RPC 模式桥接 server_request 到客户端）。
func (c *ChatService) setApprovalOverride(fn func(ctx context.Context, sessionID, tool, detail, action, resource string) string) {
	c.approvalOverrideMu.Lock()
	c.approvalOverride = fn
	c.approvalOverrideMu.Unlock()
}

func (c *ChatService) getApprovalOverride() func(ctx context.Context, sessionID, tool, detail, action, resource string) string {
	c.approvalOverrideMu.RLock()
	defer c.approvalOverrideMu.RUnlock()
	return c.approvalOverride
}

// clock 返回本服务时钟；未显式设置时优先读 AppContext["clock"]，否则回退真实时钟。
func (c *ChatService) clock() Clock {
	if c == nil {
		return realClock{}
	}
	if c.clockFn != nil {
		return c.clockFn
	}
	if c.ctx != nil {
		if clk, ok := GetTyped[Clock](c.ctx, "clock"); ok && clk != nil {
			return clk
		}
	}
	return realClock{}
}

// NewChatService 创建服务：声明对 "settings" / "sessionStore" 的依赖，通过上下文解析。
func NewChatService(ctx *AppContext) *ChatService {
	c := &ChatService{
		ctx: ctx, runs: NewRunRegistry(defaultMaxConcurrentRuns),
		hooks:            NewHookRegistry(),
		lastUsage:        map[string]*usageInfo{},
		worktrees:        NewWorktreeRegistry(),
		plugins:          NewExternalPluginRegistry(),
		goalArmed:        map[string]bool{},
		compactionThrash: map[string]*compactionThrash{},
	}
	if path, err := permissionsPath(); err == nil {
		c.perms = NewPermissionSet(path)
	} else {
		c.perms = NewPermissionSet("")
	}
	// P5-2：MCP 注册表（local stdio 子集）。配置来自 settings（声明式持久化）；
	// 启动时**异步**同步——单个服务器 initialize 最坏 mcpInitializeTimeout，不能阻塞窗口启动。
	// 未配置时 registry 为空，Resolve 恒 false，行为与 MCP 引入前完全一致。
	c.mcp = NewMCPRegistry(nil)
	if ctx != nil {
		if sp, serr := c.settingsService(ctx); serr == nil {
			c.mcp = NewMCPRegistry(sanitizeMCPServers(sp.GetSettings().MCPServers))
		}
	}
	SetMCPSource(c.mcp)
	// Phase 6：mcpSource 收编进 AppContext（key-value 语义），供 GetTyped 业务解析。
	if ctx != nil {
		ctx.Set("mcpSource", c.mcp)
		ctx.Set("mutationQueues", mutationQueues)
		ctx.Set("goalLifecycles", goalLifecycleRegistry)
		ctx.Set("repeatTracker", repeatTracker)
		ctx.Set("planReviews", planReviewRegistry)
		ctx.Set("toolConfirms", toolConfirmRegistry)
		ctx.Set("questions", questionRegistry)
		// 子代理/团队运行时表：若外部预置了自定义实例（测试隔离用）则复用，
		// 否则默认注册包级默认表（与既有直接引用默认表的测试兼容）。
		tbl, ok := GetTyped[*subagentRegistryTable](ctx, "subagents")
		if !ok || tbl == nil {
			tbl = subagentRegistry
			ctx.Set("subagents", tbl)
		}
		tbl.setHost(c)
		tbl.teamTable() // 确保 teams 配对表非 nil
	}
	if len(c.mcp.Configs()) > 0 {
		syncCtx, cancel := context.WithTimeout(context.Background(), mcpInitializeTimeout+time.Second)
		go func() {
			c.mcp.Sync(syncCtx)
			cancel()
		}()
	}
	// Phase 1/2：装配 Agent Core 组合根（蓝图 §4）。store 尽力从上下文解析；
	// 其余组件为现有实现的值适配器。行为不变，供 Phase 2–7 调用方迁移。
	var storeIface SessionStoreIface
	if c.ctx != nil {
		if st, serr := c.sessionStore(); serr == nil {
			storeIface = st
		}
	}
	c.core = NewAgentCore(storeIface, builtinToolRegistry{}, sseModelProvider{}, c.perms, wailsEventBus{}, defaultResourceLoader{})
	// Phase 5：装配 Extension Host，统一进程内钩子、外部插件、MCP 三类扩展。
	c.ext = NewExtensionHost()
	c.ext.Register(&hookExtension{r: c.hooks})
	c.ext.Register(&pluginExtension{r: c.plugins})
	c.ext.Register(&mcpExtension{r: c.mcp})
	return c
}

// Core 返回本服务的 Agent Core 组合根（蓝图 Phase 1 装配结果）。
func (c *ChatService) Core() *AgentCore {
	return c.core
}

// mcpSource 解析 MCP 工具源（Phase 6：优先经 AppContext 的 GetTyped 业务解析，
// 未注册时回退到服务持有的注册表）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) mcpSource() MCPToolSource {
	if c.ctx != nil {
		if src, ok := GetTyped[MCPToolSource](c.ctx, "mcpSource"); ok && src != nil {
			return src
		}
	}
	return c.mcp
}

// mutationQueues 解析每文件 mutation queue 表（Phase 6：经 AppContext 的 GetTyped
// 业务解析；未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) mutationQueues() *mutationQueueTable {
	if c.ctx != nil {
		if q, ok := GetTyped[*mutationQueueTable](c.ctx, "mutationQueues"); ok && q != nil {
			return q
		}
	}
	return mutationQueues
}

// goalLifecycles 解析 goal 工具生命周期表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) goalLifecycles() *goalLifecycleTable {
	if c.ctx != nil {
		if t, ok := GetTyped[*goalLifecycleTable](c.ctx, "goalLifecycles"); ok && t != nil {
			return t
		}
	}
	return goalLifecycleRegistry
}

// repeatTracker 解析重复调用劝导表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) repeatTracker() *repeatReminder {
	if c.ctx != nil {
		if r, ok := GetTyped[*repeatReminder](c.ctx, "repeatTracker"); ok && r != nil {
			return r
		}
	}
	return repeatTracker
}

// planReviews 解析计划审阅注册表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) planReviews() *planReviewTable {
	if c.ctx != nil {
		if t, ok := GetTyped[*planReviewTable](c.ctx, "planReviews"); ok && t != nil {
			return t
		}
	}
	return planReviewRegistry
}

// toolConfirms 解析工具确认注册表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) toolConfirms() *toolConfirmTable {
	if c.ctx != nil {
		if t, ok := GetTyped[*toolConfirmTable](c.ctx, "toolConfirms"); ok && t != nil {
			return t
		}
	}
	return toolConfirmRegistry
}

// questions 解析提问注册表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) questions() *questionTable {
	if c.ctx != nil {
		if t, ok := GetTyped[*questionTable](c.ctx, "questions"); ok && t != nil {
			return t
		}
	}
	return questionRegistry
}

// scheduler 解析定时任务调度器（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) scheduler() *Scheduler {
	if c.ctx != nil {
		if s, ok := GetTyped[*Scheduler](c.ctx, "scheduler"); ok && s != nil {
			return s
		}
	}
	return scheduler
}

// subagents 解析子代理运行时注册表（Phase 6：经 AppContext 的 GetTyped 业务解析；
// 未注册时回退到全局默认实例）。这是 GetTyped 的真实业务调用方。
func (c *ChatService) subagents() *subagentRegistryTable {
	if c.ctx != nil {
		if t, ok := GetTyped[*subagentRegistryTable](c.ctx, "subagents"); ok && t != nil {
			return t
		}
	}
	return subagentRegistry
}

// recordUsage 同步缓存某会话最后一次 usage（P0-4：避免异步事件与前端落盘竞态）。
func (c *ChatService) recordUsage(sessionID string, u *usageInfo) {
	if c == nil || u == nil || sessionID == "" {
		return
	}
	cp := *u
	c.usageMu.Lock()
	c.lastUsage[sessionID] = &cp
	c.usageMu.Unlock()
}

// GetLastUsage 返回某会话最后一次请求的 usage（Wails 绑定，前端落盘时同步读取）。
// 返回 nil 表示 provider 未上报 usage；前端据此跳过 usage_json。
func (c *ChatService) GetLastUsage(sessionID string) *usageInfo {
	if c == nil {
		return nil
	}
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	u := c.lastUsage[sessionID]
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}

// clearLastUsage 一轮开始时清除旧 usage，避免跨轮误用。
func (c *ChatService) clearLastUsage(sessionID string) {
	if c == nil {
		return
	}
	c.usageMu.Lock()
	delete(c.lastUsage, sessionID)
	c.usageMu.Unlock()
}

// GetPermissionRules 返回权限规则（Wails 绑定：设置页展示/编辑）。
func (c *ChatService) GetPermissionRules() []PermissionRule {
	return c.perms.Rules()
}

// SetPermissionRules 替换权限规则并持久化（Wails 绑定）。
func (c *ChatService) SetPermissionRules(rules []PermissionRule) error {
	return c.perms.SetRules(rules)
}

// ── 内部钩子（P5-1）──

// Hooks 返回当前已注册的内部钩子（Wails 绑定：设置页展示）。
// 注意：Handler 是函数，json:"-" 已排除，前端只能看到元数据。
func (c *ChatService) Hooks() []Hook {
	if c == nil || c.hooks == nil {
		return nil
	}
	return c.hooks.List()
}

// SetHookEnabled 启用/禁用某条内部钩子（Wails 绑定：设置页开关）。
func (c *ChatService) SetHookEnabled(id string, enabled bool) bool {
	if c == nil || c.hooks == nil {
		return false
	}
	return c.hooks.SetEnabled(id, enabled)
}

// dispatchHook 分发一个钩子（Phase 5：经 Extension Host 统一管线）。
// 顺序固定为内置钩子 → 外部拦截器 → 插件 Block 覆盖一切，失败降级不阻断。
func (c *ChatService) dispatchHook(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	if c == nil || ev == nil {
		return HookOutcome{}
	}
	if c.ext == nil {
		return HookOutcome{}
	}
	return c.ext.Dispatch(ctx, name, ev)
}

// dispatchExternalPlugins 兼容入口：直接走插件注册表的统一分发。
func (c *ChatService) dispatchExternalPlugins(ctx context.Context, name HookName, ev *HookEvent) HookOutcome {
	if c.plugins == nil {
		return HookOutcome{}
	}
	return c.plugins.dispatch(ctx, name, ev)
}

// hookDispatcher 返回可直接传给工具循环的钩子分发器（无钩子注册时为 nil）。
func (c *ChatService) hookDispatcher() HookDispatcher {
	if c == nil || c.hooks == nil {
		return nil
	}
	return c.dispatchHook
}

// ── 外部插件（C2）──

// ExternalPlugins 返回当前插件配置（Wails 绑定：设置页展示/编辑）。
func (c *ChatService) ExternalPlugins() []ExternalPluginConfig {
	if c == nil || c.plugins == nil {
		return nil
	}
	c.plugins.mu.Lock()
	defer c.plugins.mu.Unlock()
	return append([]ExternalPluginConfig(nil), c.plugins.cfgs...)
}

// SetExternalPlugins 保存插件配置（Wails 绑定；下一轮钩子分发时生效）。
func (c *ChatService) SetExternalPlugins(cfgs []ExternalPluginConfig) error {
	if c == nil || c.plugins == nil {
		return fmt.Errorf("插件注册表未初始化")
	}
	for _, cfg := range cfgs {
		if strings.TrimSpace(cfg.Name) == "" {
			return fmt.Errorf("插件名称不能为空")
		}
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("插件 %s 的 command 不能为空", cfg.Name)
		}
	}
	c.plugins.SetConfigs(cfgs)
	return nil
}

// ── MCP local 子集（P5-2）──

// MCPServers 返回当前 MCP 服务器配置（Wails 绑定：设置页展示/编辑）。
func (c *ChatService) MCPServers() []MCPServerConfig {
	if c == nil || c.mcp == nil {
		return nil
	}
	return c.mcp.Configs()
}

// MCPTools 返回已同步的 MCP 工具扁平列表（Wails 绑定：设置页展示连接结果）。
func (c *ChatService) MCPTools() []MCPToolInfo {
	if c == nil || c.mcp == nil {
		return nil
	}
	return c.mcp.Tools()
}

// ReloadMCP 更新并同步 MCP 服务器配置（Wails 绑定）。
// 同步等待（有界超时），返回首个启用服务器的失败信息；无启用服务器时返回 nil。
func (c *ChatService) ReloadMCP(cfgs []MCPServerConfig) error {
	if c == nil || c.mcp == nil {
		return fmt.Errorf("MCP 未启用")
	}
	cfgs = sanitizeMCPServers(cfgs)
	c.mcp.SetConfigs(cfgs)
	ctx, cancel := context.WithTimeout(context.Background(), mcpInitializeTimeout+5*time.Second)
	defer cancel()
	c.mcp.Sync(ctx)
	// 有启用服务器但一个都没连上时给出可读反馈。
	hasEnabled := false
	for _, s := range c.mcp.Configs() {
		if s.Enabled {
			hasEnabled = true
			break
		}
	}
	if hasEnabled && len(c.mcp.Tools()) == 0 {
		return fmt.Errorf("MCP 服务器均已连接失败，请检查命令与参数（详见日志）")
	}
	return nil
}

// syncMCPAsync 异步同步 MCP 配置（启动时与设置保存后调用，不阻塞调用方）。
func (c *ChatService) syncMCPAsync(cfgs []MCPServerConfig) {
	if c == nil || c.mcp == nil {
		return
	}
	c.mcp.SetConfigs(cfgs)
	ctx, cancel := context.WithTimeout(context.Background(), mcpInitializeTimeout+time.Second)
	go func() {
		c.mcp.Sync(ctx)
		cancel()
	}()
}

// ── 项目信任（P3-2）──

// WorkspaceTrustStatus 工作区的信任状态查询（Wails 绑定）。
type WorkspaceTrustStatus struct {
	Trusted bool   `json:"trusted"` // 已信任
	Decided bool   `json:"decided"` // 用户已做出决策（false = 未决策，UI 应弹框）
	Dir     string `json:"dir"`
}

// WorkspaceTrust 返回目录的信任状态。
func (c *ChatService) WorkspaceTrust(dir string) WorkspaceTrustStatus {
	t := loadTrustStore()
	trusted, decided := t.Decision(dir)
	if !decided {
		// 默认策略：ask → 未决策视为未信任；always 视为已信任
		trusted = t.default_ == TrustAlways
	}
	return WorkspaceTrustStatus{Trusted: trusted, Decided: decided, Dir: dir}
}

// SetWorkspaceTrust 保存信任决策（Wails 绑定）。
func (c *ChatService) SetWorkspaceTrust(dir string, trusted bool) error {
	return TrustWorkspace(dir, trusted)
}

// ── Prompt 模板（P3-3）──

// ListPromptTemplates 返回可用模板（项目覆盖全局）。
func (c *ChatService) ListPromptTemplates(workspaceDir string) []promptTemplate {
	return discoverPromptTemplates(workspaceDir)
}

// ExpandPromptTemplate 展开模板正文（$1/$@/${1:-default}），供前端预览后再发送。
func (c *ChatService) ExpandPromptTemplate(workspaceDir, name, args string) (string, error) {
	for _, tpl := range discoverPromptTemplates(workspaceDir) {
		if tpl.Name != name {
			continue
		}
		return expandPromptTemplate(tpl.Body, splitTemplateArgs(args)), nil
	}
	return "", fmt.Errorf("模板 %q 不存在", name)
}

// ── Skills（agentskills.io / Pi，P6）──

// ListSkills 返回可用技能（项目优先于全局；项目级需已信任）。
func (c *ChatService) ListSkills(workspaceDir string) []Skill {
	return discoverSkills(workspaceDir)
}

// ExpandSkill 展开技能正文（供 /skill:<name> 强制加载；参数追加在正文之后，
// 与 Pi 的「参数追加为用户请求」一致）。
func (c *ChatService) ExpandSkill(workspaceDir, name, args string) (string, error) {
	return expandSkill(workspaceDir, name, args)
}

// expandSkill 是 ExpandSkill 的纯函数版本（便于单测与未来的其他调用方）。
func expandSkill(workspaceDir, name, args string) (string, error) {
	skills := discoverSkills(workspaceDir)
	sk, ok := FindSkill(skills, name)
	if !ok {
		return "", fmt.Errorf("技能 %q 不存在", name)
	}
	body, err := LoadSkillBody(sk)
	if err != nil {
		return "", err
	}
	if args = strings.TrimSpace(args); args != "" {
		body = body + "\n\n## 用户参数\n\n" + args
	}
	return body, nil
}

// ── 分支摘要（Pi 的 branch summary，P6）──

// SummarizeBranch 用 LLM 为指定分支生成说明并落库。
//
// 前端只传 sessionID/leafUID；端点（baseURL/apiKey/model）由服务自己解析，
// 且**必须走 resolveChatEndpointFor**——网关模式下生效端点是本地 DSH 网关，
// 直接用 settings.BaseURL 会拿网关的 key 去打官方地址，被 401 拒掉（实测踩到）。
func (c *ChatService) SummarizeBranch(sessionID, leafUID string) (string, error) {
	store, err := c.sessionStore()
	if err != nil {
		return "", err
	}
	svc, err := c.settingsService(c.ctx)
	if err != nil {
		return "", err
	}
	baseURL, apiKey, _ := resolveChatEndpointFor(svc)
	s := svc.GetSettings()
	return store.SummarizeBranch(sessionID, leafUID, baseURL, apiKey, s.Model)
}

// splitTemplateArgs 按引号分组拆参数。// 引号语义（对齐 Pi）：引号只在**参数开头**才开始引用；词内撇号（doesn't）保留为文本；
// 闭合引号本身不写入参数值；未闭合引号保留为文本。
func splitTemplateArgs(s string) []string {
	var out []string
	var cur strings.Builder
	// quote: 0=无；'"' 或 '\''——只在参数开头设置
	var quote byte
	atStart := true
	flush := func() {
		if v := strings.TrimSpace(cur.String()); v != "" {
			out = append(out, v)
		}
		cur.Reset()
		atStart = true
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0 // 闭合引号：吞掉，不写入
			} else {
				cur.WriteByte(ch)
			}
		case (ch == '"' || ch == '\'') && atStart:
			quote = ch // 仅参数开头的引号生效
			atStart = false
		case ch == ' ' || ch == '\t':
			flush()
		default:
			cur.WriteByte(ch)
			atStart = false
		}
	}
	flush()
	return out
}

// MaxConcurrentRuns 返回并发上限（供 UI 提示）。
func (c *ChatService) MaxConcurrentRuns() int {
	return cap(c.runs.slots)
}

// ActiveRuns 返回当前正在生成的会话 ID（Wails 绑定：前端给会话列表加「运行中」徽标）。
func (c *ChatService) ActiveRuns() []string {
	if c.runs == nil {
		return nil
	}
	return c.runs.ActiveSessions()
}

// settingsService 从指定上下文解析设置 provider（依赖注入：组件通过 Context 获取 provider）。
// 上下文可为根上下文（共享设置）或隔离上下文（右偏拦截器覆盖后的视图）。
func (c *ChatService) settingsService(ctx *AppContext) (settingsProvider, error) {
	v := ctx.Get("settings")
	p, ok := v.(settingsProvider)
	if !ok || p == nil {
		return nil, fmt.Errorf("设置服务未在上下文中注册")
	}
	return p, nil
}

// sessionStore 从上下文解析会话存储（依赖声明见 main.go）。
func (c *ChatService) sessionStore() (*SessionStore, error) {
	v := c.ctx.Get("sessionStore")
	st, ok := v.(*SessionStore)
	if !ok || st == nil {
		return nil, fmt.Errorf("会话存储未在上下文中注册")
	}
	return st, nil
}

// mustSessionStore 同 sessionStore，但错误时返回 nil（工具层自行降级）。
// 供工具执行路径使用：store 在应用启动时注册，缺失属异常态，
// 此时让工具返回明确错误比让整轮失败更好（degrade-not-block）。
func (c *ChatService) mustSessionStore() *SessionStore {
	st, err := c.sessionStore()
	if err != nil {
		return nil
	}
	return st
}

// confirmFunc 返回工具执行确认函数（经 tool:confirm 事件询问前端）。
// 兼容旧签名；streamChat 使用 confirmFuncCtx 以获得可取消能力。
func (c *ChatService) confirmFunc() ConfirmFunc {
	return func(tool, detail string) bool {
		return requestToolConfirm(tool, detail)
	}
}

// confirmFuncCtx 返回可取消、**规则感知**的确认函数（P3-1）。
//
// 求值顺序：
//  0. shell 命令扫描（fail closed）：无法安全解析（动态求值/引号不闭合）→ 直接拒绝
//  1. 规则表 → deny：直接拒绝，不弹框（规则是显式意愿，优先级最高）
//  2. 规则表 → allow：**逐条**检查拆出的每个子命令——全部 allow 才放行
//  3. 规则表 → ask 或无匹配：弹出三态确认框
//     - "once"：仅本次
//     - "always"：持久化为 allow 规则（永不覆盖显式 deny）
//     - "reject"：拒绝，并清空本会话其它 pending（对齐 OpenCode 的连带拒绝）
//
// P1-1：用 confirmMu 串行化——并行工具一次只弹一个确认框；
// 取消（ctx.Done）时仍立即返回 false，不会因为排队而死等。
func (c *ChatService) confirmFuncCtx() ConfirmFuncCtx {
	return func(ctx context.Context, tool, detail string) bool {
		if err := ctx.Err(); err != nil {
			return false
		}
		// P3-1：规则求值。resource 由工具名 + 参数摘要构成。
		action := normalizeAction(tool)
		resource := normalizeResource(action, detail)
		// 0. shell 扫描：只对 shell 动作；复合命令拆成子命令后逐条求值
		subs := []string{resource}
		if action == ActionShell {
			parsed, err := scanShellCommand(detail)
			if err != nil {
				return false // fail closed
			}
			subs = parsed
		}
		needAsk := false
		for _, sub := range subs {
			switch c.perms.Evaluate(action, normalizeResource(action, sub)) {
			case EffectDeny:
				return false // 任一子命令被显式拒绝 → 整条拒绝
			case EffectAsk:
				needAsk = true
			}
		}
		if !needAsk {
			return true // 全部子命令 allow → 放行
		}
		// ask（或无匹配）→ 弹框（对整条命令确认一次）
		c.confirmMu.Lock()
		defer c.confirmMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false
		}
		var choice string
		if ov := c.getApprovalOverride(); ov != nil {
			choice = ov(ctx, c.currentSession(), tool, detail, action, resource)
		} else {
			choice = requestToolConfirmCtx(ctx, c.toolConfirms(), tool, detail, c.currentSession(), action, resource)
		}
		switch choice {
		case "always":
			// 持久化 allow：对整条命令的每个子命令都记一条（下次免弹）
			for _, sub := range subs {
				_ = c.perms.AddAllow(action, normalizeResource(action, sub))
			}
			return true
		case "once":
			return true
		case "reject":
			// 连带拒绝：清空本会话其它待确认（OpenCode 语义）
			c.rejectPendingFor(c.currentSession())
			return false
		default:
			return false
		}
	}
}

// currentSession 返回「正在运行」的会话 ID（供确认事件与连带拒绝定位）。
// 并行多会话下可能有多个，这里取**最旧**的一个——确认请求本身是串行的，
// 弹框时用户看到的第一个就是最早发起的。
func (c *ChatService) currentSession() string {
	active := c.runs.ActiveSessions()
	if len(active) == 0 {
		return ""
	}
	return active[0]
}

// rejectPendingFor 清空指定会话的待确认请求（连带拒绝）。空 sessionID 忽略。
func (c *ChatService) rejectPendingFor(sessionID string) {
	if sessionID == "" {
		return
	}
	// pending 不带 sessionID 元数据，这里用「清空全部」最安全——
	// 因为确认是全局串行的（confirmMu），存在多个 pending 时必然是
	// 并行工具在同轮内同时发起；用户拒绝其中一个通常意味着不信任整轮。
	c.toolConfirms().clearAll()
}

// StopChat 停止指定会话的生成（Wails 绑定）。
// sessionID 为空时停止**全部**（全局停止 / 托盘退出等场景）。
// 内置 HTTP 流会中断请求；Pi CLI 模式下会杀死子进程。该会话未在生成时为空操作。
//
// I2（2026-11-17）：用户主动停止 = 明确中断意图——必须同时解除 goal 自动续跑许可
// （armed 是进程本地标志，仅 update_goal(resume) 能重 arm）。修复前 StopChat 只
// 取消运行，settled defer 看到 armed 仍 true 会自动再发起下一轮，直接违背用户意图。
func (c *ChatService) StopChat(sessionID string) {
	if c.runs == nil {
		return
	}
	if sessionID == "" {
		c.runs.CancelAll()
		// 全局停止：解除所有会话的自动续跑许可
		c.goalRoundMu.Lock()
		c.goalArmed = map[string]bool{}
		c.goalRoundMu.Unlock()
		return
	}
	c.runs.Cancel(sessionID)
	// 单会话停止：解除该会话的续跑许可（目标状态本身仍持久，用户可 resume）
	c.disarmGoal(sessionID)
}

// CleanupSession 清理会话的进程内存态（Wails 绑定；审计 H2）。
// 前端在 DeleteSession 成功后调用——避免 goal-armed/观察窗口/重复调用窗口
// 随会话删除永久残留，也避免新会话复用同一 id 继承旧状态。
func (c *ChatService) CleanupSession(sessionID string) {
	c.CleanupSessionRuntime(sessionID)
}

// thrashBlocked 该会话的自动压缩是否已被 thrashing 检测暂停。
func (c *ChatService) thrashBlocked(sessionID string) bool {
	if c == nil {
		return false
	}
	c.compactionThrashMu.Lock()
	defer c.compactionThrashMu.Unlock()
	return c.compactionThrash[sessionID].shouldBlock()
}

// recordThrash 记录一次自动压缩尝试的收益，返回当前连续低收益次数（nil 状态返回 0）。
func (c *ChatService) recordThrash(sessionID string, lowGain bool) int {
	if c == nil {
		return 0
	}
	c.compactionThrashMu.Lock()
	defer c.compactionThrashMu.Unlock()
	st := c.compactionThrash[sessionID]
	if st == nil {
		st = &compactionThrash{}
		c.compactionThrash[sessionID] = st
	}
	st.record(lowGain)
	return st.consecutiveLow
}

// clearThrash 解除该会话的压缩暂停（手动压缩成功 / 会话清理）。
func (c *ChatService) clearThrash(sessionID string) {
	if c == nil {
		return
	}
	c.compactionThrashMu.Lock()
	defer c.compactionThrashMu.Unlock()
	if st := c.compactionThrash[sessionID]; st != nil {
		st.clear()
	}
}

// shutdown 取消全部运行并等待其退出（最多 5 秒），用于应用关闭时避免残留 Pi 子进程。
func (c *ChatService) shutdown() {
	// N2：先关 RunRegistry——之后所有 Begin（300ms 后的 goal 续跑、fire 边界的
	// runJob）快速失败，消除「CancelAll/Wait 不覆盖尚未 Begin 的后台发起方」的竞态窗口。
	if c.runs != nil {
		c.runs.Close()
	}
	// H3：应用关闭时清理全部会话的进程内存态（放在最前——
	// 后续 CancelAll/Wait 期间若有事件到达，不应再看到僵尸会话态）。
	c.CleanupAllSessionRuntime()
	// B4：先停调度器（它可能正要 fire 新一轮），再取消运行中的会话。
	if cs := c.scheduler(); cs != nil {
		cs.Stop()
	}
	if c.runs != nil {
		c.runs.CancelAll()
		c.runs.Wait(5 * time.Second)
	}
	// Phase 5：经 Extension Host 统一关闭 MCP 与外部插件（逆序生命周期）。
	if c.ext != nil {
		c.ext.Shutdown(context.Background())
	}
	if GetMCPSource() == c.mcp {
		SetMCPSource(nil)
	}
}

// streamRequest / streamResponse 对流式接口的请求与响应（SSE 分片）。
type streamRequest struct {
	Model           string           `json:"model"`
	Messages        []reqMessage     `json:"messages"`
	Stream          bool             `json:"stream"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"` // 网关/OpenAI 推理档位（"本次 R1"）
	Tools           []map[string]any `json:"tools,omitempty"`            // 仅 UseTools 时携带
	// StreamOptions 请求每请求 usage（P0-4，OpenAI 兼容规范：最后一个 chunk 携带 usage）。
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

// streamOptions OpenAI 流式请求的附加选项。
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// usageInfo 一次请求的 token 计量（P0-4）+ 估算金额。
// 字段名对齐 OpenAI usage 对象；CachedTokens 来自 prompt_tokens_details。
//
// Cost/Currency 是**本地估算**（见 pricing.go）：按价格表的每百万 token 单价
// 线性折算，标注为估算而非 provider 账单。匹配不到价格规则时保持零值
// （omitempty 保证 usage_json 里不出现该字段），UI 据此不显示金额。
type usageInfo struct {
	PromptTokens     int `json:"promptTokens"`
	CompletionTokens int `json:"completionTokens"`
	TotalTokens      int `json:"totalTokens"`
	CachedTokens     int `json:"cachedTokens,omitempty"`
	ReasoningTokens  int `json:"reasoningTokens,omitempty"`
	// Cost 估算金额（元/美元，由 Currency 决定）
	Cost float64 `json:"cost,omitempty"`
	// Currency 币种（CNY / USD）
	Currency string `json:"currency,omitempty"`
}

// isZeroUsage 判断 usage 是否为「全零占位」。
// 实测 DSH 网关的 miaoshou/LongCat-2.5 会回
// `{prompt_tokens:0, completion_tokens:0, total_tokens:0}` 占位帧；
// 这类数据不应进入会话累计或展示为「0 in · 0 out」。
func isZeroUsage(u *usageInfo) bool {
	return u == nil || (u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0)
}

// reqMessage 发送给模型的单条消息；content 可以是字符串或多模态数组（OpenAI 规范）。
// 带附件时 content 为 [{type:text,...},{type:image_url,...}]；
// 工具调用时 assistant 消息的 content 为 null、tool 消息带 ToolCallID。
type reqMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []toolCallWire  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// toolCallWire OpenAI 工具调用线格式。
type toolCallWire struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON 字符串
	} `json:"function"`
}

// buildReqMessages 把内部消息转换为请求消息。
// 无附件时 content 为字符串；有附件时转为多模态数组（image_url / 内联文本）。
func buildReqMessages(messages []ChatMessage) ([]reqMessage, error) {
	out := make([]reqMessage, 0, len(messages))
	for _, m := range messages {
		if len(m.Attachments) == 0 {
			content, err := json.Marshal(m.Content)
			if err != nil {
				return nil, err
			}
			out = append(out, reqMessage{Role: m.Role, Content: content})
			continue
		}
		parts := make([]map[string]any, 0, len(m.Attachments)+1)
		if m.Content != "" {
			parts = append(parts, map[string]any{"type": "text", "text": m.Content})
		}
		for _, att := range m.Attachments {
			switch att.Type {
			case "image":
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": att.Data}})
			case "file":
				parts = append(parts, map[string]any{"type": "text", "text": "【附件 " + att.Name + "】\n" + att.Data})
			}
		}
		content, err := json.Marshal(parts)
		if err != nil {
			return nil, err
		}
		out = append(out, reqMessage{Role: m.Role, Content: content})
	}
	return out, nil
}

type streamResponse struct {
	Choices []struct {
		Delta struct {
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// Usage 仅在最后一个 chunk（含 stream_options.include_usage）出现（P0-4）。
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// extractUsage 从响应帧提取 usage（不存在返回 nil）。
func extractUsage(sr *streamResponse) *usageInfo {
	if sr == nil || sr.Usage == nil {
		return nil
	}
	u := sr.Usage
	out := &usageInfo{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		out.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	return out
}

// StreamChat 发起一次流式对话（共享设置）。
//
// 事件：
//   - "chat:delta"  chatDelta  正文增量
//   - "chat:error"  string     出错信息
//   - "chat:done"   string     正常结束（无负载含义，值为空串）
//   - "agent:settled"          权威空闲信号（P0-3）
//
// sessionID 用于：① 从 store 构建上下文（应用 context_edit + compaction）；
// ② 压缩与快照按会话持久化。messages 作为「前端当前视图」的兜底输入。
func (c *ChatService) StreamChat(sessionID string, messages []ChatMessage, workspacePath string) error {
	return c.streamChat(c.ctx, sessionID, messages, "", workspacePath)
}

// StreamChatScoped 使用隔离上下文（Σiso）+ 右偏拦截器（Σinter）覆盖设置，
// 如临时切换模型/地址/推理档位。覆盖仅作用于本次请求的隔离层（σ），不泄漏到共享设置（ρ）。
// workspacePath 为当前工作区绑定目录（工具调用工作根）。
func (c *ChatService) StreamChatScoped(sessionID string, messages []ChatMessage, override ChatOverride, workspacePath string) error {
	iso := c.ctx.Isolate()
	defer iso.Close()
	// 右偏拦截：在隔离层读取 settings 时叠加请求级覆盖，不写共享表
	iso.Intercept("settings", func(key string, value any) any {
		base, ok := value.(settingsProvider)
		if !ok {
			return value
		}
		return &scopedSettings{base: base, override: override, ScopedBaseURL: override.BaseURL != ""}
	})
	return c.streamChat(iso, sessionID, messages, override.ReasoningEffort, workspacePath)
}

// streamChat 是流式对话核心实现；由 StreamChat（共享设置）与
// StreamChatScoped（隔离 + 覆盖设置）共用。
// 支持工具循环：UseTools 时请求携带工具定义，若模型返回 tool_calls，
// 经用户确认执行工具并把结果回传，循环直至模型输出最终正文（上限 25 轮）。
// UsePiCLI 时改为调用本机 Pi CLI（见 pi.go）。
// workspacePath 为当前工作区绑定目录，作为工具执行的工作根（工具可在工作区访问本地文件系统）。
func (c *ChatService) streamChat(ctx *AppContext, sessionID string, messages []ChatMessage, reasoningEffort, workspacePath string) error {
	// Phase 2：运行循环已迁入 AgentSession.Prompt（蓝图 §4.1）。本方法仅作
	// ChatService 侧的薄入口，保持既有调用方（StreamChat/StreamChatScoped、
	// subagent、scheduler 等）的签名与行为不变。
	return c.newAgentSession().Prompt(ctx, sessionID, messages, reasoningEffort, workspacePath)
}

// newAgentSession 构造绑定本服务的 AgentSession（核心组件 + Runtime Services）。
func (c *ChatService) newAgentSession() *AgentSession {
	core := c.core
	if core == nil {
		var store SessionStoreIface
		if st, serr := c.sessionStore(); serr == nil {
			store = st
		}
		core = NewAgentCore(store, builtinToolRegistry{}, sseModelProvider{}, c.perms, wailsEventBus{}, defaultResourceLoader{})
	}
	return NewAgentSession(core, c)
}

// streamFunc 单轮流式请求的抽象（供 runToolLoop 与单测注入）。
// 返回：(待执行工具调用列表, 是否正常终止(stop/无工具), 错误)。
type streamFunc func(conversation []reqMessage) ([]*ToolCall, bool, error)

// prependToolGuidance 在工具启用时于消息头部注入系统提示：
// 采用 Pi（earendil-works/pi）风格的「工具片段 + 使用准则」，引导模型直接操作工作区，
// 而不是要求用户手动运行 tree/dir/type 等命令。
// toolGuidanceText 生成工具使用指引的 system 文本（供 SystemPrompt 与 prependToolGuidance 共用）。
func toolGuidanceText(workspacePath string) string {
	var sb strings.Builder
	sb.WriteString("你可以使用以下工具直接操作本地文件系统")
	if workspacePath != "" {
		sb.WriteString("，当前工作区目录是：" + workspacePath)
	}
	sb.WriteString("。\n")
	sb.WriteString("- read：读取文件内容，可用 offset/limit 分段读大文件；替代 cat/sed。\n")
	sb.WriteString("- write：整文件写入（新建或整体重写），自动创建父目录。\n")
	sb.WriteString("- edit：精确文本替换编辑；每个 edits[].oldText 必须在原文唯一且互不重叠，同一处的多处改动请合并为一个 edit。\n")
	sb.WriteString("- bash：执行一条 shell 命令（需用户逐次确认，高风险）。\n")
	sb.WriteString("- powershell：执行一条 Windows PowerShell 命令（需逐次确认；仅 Windows）。\n")
	sb.WriteString("- ls：列出目录内容，目录以 / 结尾。\n")
	sb.WriteString("- grep：在文件内容中搜索（正则或字面量），可用 glob 过滤文件。\n")
	sb.WriteString("- find：按 glob 查找文件。\n")
	sb.WriteString("优先用 ls / read / grep / find 自己查证，不要让用户手动运行 tree、dir、type 再贴给你。\n")
	sb.WriteString("修改既有代码请用 read 先看清上下文，再用 edit 做最小精确替换，避免用 write 整体覆盖。\n")
	sb.WriteString("如果工具返回错误，请阅读错误信息并修正参数后重试，不要重复同样的失败调用。")
	return sb.String()
}

// prependToolGuidance 在工具启用时于消息头部注入系统提示（兼容旧调用与单测）。
func prependToolGuidance(messages []ChatMessage, workspacePath string) []ChatMessage {
	return append([]ChatMessage{{Role: "system", Content: toolGuidanceText(workspacePath)}}, messages...)
}

// runToolLoop 执行工具调用循环：streamer 每轮返回工具调用即执行并回传，
// 直至 streamer 返回 stop 或错误；工具轮数上限 25，防止模型陷入死循环。
// workDir 为工具执行工作根（工作区目录）。兼容旧调用（无 ctx / 无观察者）。
func runToolLoop(conversation []reqMessage, streamer streamFunc, confirm ConfirmFunc, workDir string) ([]reqMessage, error) {
	return runToolLoopCtx(context.Background(), conversation, streamer,
		func(_ context.Context, tool, detail string) bool { return confirm(tool, detail) }, workDir)
}

// runToolLoopCtx 是带取消上下文的版本：ctx 会一路传到工具确认门禁，
// 使 StopChat / 应用关闭能中断「等待用户批准」的阻塞（见 ANALYSIS.md §2 A1）。
func runToolLoopCtx(ctx context.Context, conversation []reqMessage, streamer streamFunc, confirm ConfirmFuncCtx, workDir string) ([]reqMessage, error) {
	return runToolLoopObserved(ctx, "", nil, nil, nil, nil, nil, nil, nil, nil, nil, conversation, streamer, confirm, workDir, nil, nil)
}

// runToolLoopObserved 在 runToolLoopCtx 基础上接受工具生命周期观察者与内部钩子分发器。
// 保证：每个工具调用都**恰好**有一次 start 与一次 end（含拒绝、被钩子阻止与错误路径）。
//
// P1-1：同一轮内的多个 tool_call **并行执行**（Pi: tool calls run in parallel by
// default）。改动安全由每文件 mutation queue 保证（写工具内部入队），
// 因此「不同文件并行、同一文件串行」。
// 结果按**原始调用顺序**回填，满足 OpenAI 对 tool 消息顺序的要求。
// P2-2：可选 snapshots sink，用于记录文件前像（/undo）。
// P5-1：hooks 为内部钩子分发器；非 nil 时对每个 tool_call 应用 HookToolCall
// （可 Block 阻止、或 Rewrite 改写参数），并对结果应用 HookToolResult（可改写文本）。
func runToolLoopObserved(ctx context.Context, sessionID string, store *SessionStore, mcpSource MCPToolSource, queues *mutationQueueTable, goalLifecycles *goalLifecycleTable, repeat *repeatReminder, planReviews *planReviewTable, questions *questionTable, scheduler *Scheduler, subagents *subagentRegistryTable, conversation []reqMessage, streamer streamFunc, confirm ConfirmFuncCtx, workDir string, observe ToolObserver, hooks HookDispatcher, snapshots ...SnapshotSink) ([]reqMessage, error) {
	var snap SnapshotSink
	if len(snapshots) > 0 {
		snap = snapshots[0]
	}
	emit := func(ev ToolEvent) {
		if observe != nil {
			observe(ev)
		}
	}
	seq := 0
	for i := 0; i < 25; i++ {
		if err := ctx.Err(); err != nil {
			return conversation, err
		}
		toolCalls, stop, err := streamer(conversation)
		if err != nil {
			return conversation, err
		}
		if stop || len(toolCalls) == 0 {
			return conversation, nil
		}
		// P5-1：tool_call 钩子（可 block / 改写参数）。
		// 改写参数必须在 assistant(tool_calls) 消息与执行**之前**完成，
		// 否则记录给模型的参数与实际执行不一致。
		blocked := make(map[string]string)
		if hooks != nil {
			for _, tc := range toolCalls {
				ev := &HookEvent{ToolName: tc.Name, ToolArgs: tc.Arguments}
				out := hooks(ctx, HookToolCall, ev)
				if out.Block {
					// 显式 Block 保持默认文案；fail-closed / 带原因 Block 把原因透出给模型。
					blocked[tc.ID] = "工具调用被内部钩子阻止"
					if out.BlockReason != "" {
						blocked[tc.ID] = "工具调用被安全钩子阻止：" + out.BlockReason
					} else if out.Err != nil {
						blocked[tc.ID] = "工具调用被安全钩子阻止（fail-closed）：" + out.Err.Error()
					}
					continue
				}
				if out.Rewrite != "" {
					var args map[string]any
					if json.Unmarshal([]byte(out.Rewrite), &args) == nil {
						tc.Arguments = args
					}
				}
			}
		}
		// 追加 assistant(tool_calls) 消息（OpenAI 要求 content=null + tool_calls）
		conversation = append(conversation, assistantToolCallMsg(toolCalls))
		results, err := executeToolBatch(ctx, sessionID, store, mcpSource, queues, goalLifecycles, repeat, planReviews, questions, scheduler, subagents, toolCalls, confirm, workDir, emit, &seq, blocked, snap)
		if err != nil {
			return conversation, err
		}
		// P5-1：tool_result 钩子（可改写返回给模型的文本）。
		for i := range results {
			r := results[i]
			if hooks != nil && i < len(toolCalls) {
				ev := &HookEvent{ToolName: toolCalls[i].Name, ToolResult: r.content}
				if out := hooks(ctx, HookToolResult, ev); out.Rewrite != "" {
					r.content = out.Rewrite
				}
			}
			conversation = append(conversation, toolResultMsg(r.callID, r.content))
		}
	}
	return conversation, fmt.Errorf("工具调用轮数超过上限（25 轮）")
}

// toolBatchResult 一条工具结果（按调用顺序回填时使用）。
type toolBatchResult struct {
	callID  string
	content string
}

// maxParallelTools 限制单轮并行度：模型偶尔会一次发起大量调用，
// 无限制开 goroutine 会打爆进程/文件句柄。
const maxParallelTools = 8

// SnapshotSink 文件前像回调（P2-2）：由 ChatService 注入，写入 SnapshotRecorder。
type SnapshotSink func(path string, existed bool, content []byte, mode os.FileMode)

// executeToolBatch 并行执行同一轮的多个工具调用，按**输入顺序**返回结果。
//
// 事件顺序保证：start 在启动 goroutine 之前发出（保持 seq 与调用顺序一致），
// update/end 由各 goroutine 并发发出（前端按 callID 归并）。
// P5-1：blocked 是「被 HookToolCall 阻止」的调用 → 不执行、直接返回阻止文本，
// 但仍发出 start/end 事件（前端能看到「已发生」），保持每调用恰好一次的契约。
func executeToolBatch(ctx context.Context, sessionID string, store *SessionStore, mcpSource MCPToolSource, queues *mutationQueueTable, goalLifecycles *goalLifecycleTable, repeat *repeatReminder, planReviews *planReviewTable, questions *questionTable, scheduler *Scheduler, subagents *subagentRegistryTable, toolCalls []*ToolCall, confirm ConfirmFuncCtx, workDir string, emit func(ToolEvent), seq *int, blocked map[string]string, snap SnapshotSink) ([]toolBatchResult, error) {
	n := len(toolCalls)
	results := make([]toolBatchResult, n)
	// 先 Finalize 并把参数解析结果与序号固定下来，避免 goroutine 内再改共享结构。
	type job struct {
		idx      int
		call     ToolCall
		seqNo    int
		blockMsg string
	}
	jobs := make([]job, 0, n)
	for i, tc := range toolCalls {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tc.Finalize()
		*seq++
		jobs = append(jobs, job{idx: i, call: *tc, seqNo: *seq, blockMsg: blocked[tc.ID]})
	}
	// start 事件在派发前统一发出：保证 seq 单调、前端展示顺序稳定。
	for _, j := range jobs {
		emit(ToolEvent{Kind: "start", Call: j.call, Detail: summarizeDetail(j.call), Seq: j.seqNo})
	}

	if n == 1 {
		// 单调用：不必开 goroutine（保留更直接的栈与更低的调度开销）。
		j := jobs[0]
		results[j.idx] = runSingleTool(ctx, sessionID, store, mcpSource, queues, goalLifecycles, repeat, planReviews, questions, scheduler, subagents, j.call, confirm, workDir, emit, j.blockMsg, snap)
		return results, nil
	}

	sem := make(chan struct{}, maxParallelTools)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[j.idx] = runSingleTool(ctx, sessionID, store, mcpSource, queues, goalLifecycles, repeat, planReviews, questions, scheduler, subagents, j.call, confirm, workDir, emit, j.blockMsg, snap)
		}(j)
	}
	wg.Wait()
	return results, nil
}

// runSingleTool 执行单个工具并发出 end 事件（任何结果都必须发 end）。
// blockMsg 非空表示该调用被内部钩子阻止：直接返回阻止文本，不执行工具。
func runSingleTool(ctx context.Context, sessionID string, store *SessionStore, mcpSource MCPToolSource, queues *mutationQueueTable, goalLifecycles *goalLifecycleTable, repeat *repeatReminder, planReviews *planReviewTable, questions *questionTable, scheduler *Scheduler, subagents *subagentRegistryTable, call ToolCall, confirm ConfirmFuncCtx, workDir string, emit func(ToolEvent), blockMsg string, snap SnapshotSink) toolBatchResult {
	started := time.Now()
	if blockMsg != "" {
		if emit != nil {
			emit(ToolEvent{Kind: "end", Call: call, Result: blockMsg, Elapsed: time.Since(started)})
		}
		return toolBatchResult{callID: call.ID, content: blockMsg}
	}
	var progress func(string)
	if emit != nil {
		progress = func(partial string) {
			emit(ToolEvent{Kind: "update", Call: call, Partial: partial, Elapsed: time.Since(started)})
		}
	}
	// P1-4：写改类工具上报 diff；用 withDiffSink 注入（可变参数，不改既有签名）。
	var onDiff func(ToolDiff)
	if emit != nil {
		onDiff = func(d ToolDiff) {
			d.CallID = call.ID
			emit(ToolEvent{Kind: "diff", Call: call, Diff: &d, Elapsed: time.Since(started)})
		}
	}
	var opts []toolExecOpt
	if onDiff != nil {
		opts = append(opts, withDiffSink(onDiff))
	}
	// P2-2：注入快照 sink（写改类工具在写入前记录前像，供 /undo）。
	if snap != nil {
		opts = append(opts, withSnapshotSink(snap))
	}
	// A1：question 工具的事件路由需要会话 ID。
	opts = append(opts, withSessionID(sessionID))
	// A5：todo 工具需要持久化通道（按会话整体覆盖）。
	opts = append(opts, withStore(store))
	// Phase 6：MCP 工具源经工具链注入（替代 GetMCPSource 全局旁路）。
	opts = append(opts, withMCPSource(mcpSource))
	// Phase 6：每文件 mutation queue 表经工具链注入（替代全局旁路）。
	opts = append(opts, withMutationQueues(queues))
	// Phase 6：goal 工具生命周期表经工具链注入（替代全局旁路）。
	opts = append(opts, withGoalLifecycles(goalLifecycles))
	// Phase 6：重复调用劝导表经工具链注入（替代全局旁路）。
	opts = append(opts, withRepeat(repeat))
	// Phase 6：计划审阅注册表经工具链注入（替代全局旁路）。
	opts = append(opts, withPlanReviews(planReviews))
	// Phase 6：提问注册表经工具链注入（替代全局旁路）。
	opts = append(opts, withQuestions(questions))
	// Phase 6：定时任务调度器经工具链注入（替代全局旁路）。
	opts = append(opts, withScheduler(scheduler))
	// Phase 6：子代理运行时注册表经工具链注入（替代全局旁路）。
	opts = append(opts, withSubagents(subagents))
	// A7：持久 shell（审计 A3，2026-11-13：此行此前被损坏的注释吞掉——行内嵌着
	// 字面 \n 且引用了作用域内不存在的 settings 变量，功能静默失效）。
	// 取值走进程级开关（persistentshell.go，设置加载/保存时同步），与 ACL 沙箱同一模式。
	opts = append(opts, withPersistentShell(PersistentShellFlag()))
	// B1：Code Mode 的内部工具调用复用同一套确认门禁。
	opts = append(opts, withConfirm(confirm))
	// A4：ACL 沙箱（Windows 专属；关闭时行为与引入前完全一致）。
	opts = append(opts, withAclSandbox(AclSandboxEnabled()))
	// D1：goal 工具的自动续跑许可回调（create/resume → arm；pause/complete/block/clear → disarm）。
	// Phase 6：经工具链注入的表读取（未注入时回退全局），与 MCP source 同一模式。
	if lc := goalLifecycleFor(toolExecOpts{goalLifecycles: goalLifecycles}).lookup(sessionID); lc != nil {
		opts = append(opts, withGoalLifecycle(lc.arm, lc.disarm))
		// D5：create_worktree 的执行回调（同一注册表）。
		if lc.createWorktree != nil {
			opts = append(opts, withCreateWorktree(lc.createWorktree))
		}
		// D7：present 的持久化回调（同一注册表）。
		if lc.setDeliverables != nil {
			opts = append(opts, withDeliverables(lc.setDeliverables))
		}
	}
	content, terr := ExecuteToolWithProgress(ctx, call, confirm, workDir, progress, opts...)
	elapsed := time.Since(started)
	rejected := terr == nil && isToolRejection(content)
	if terr != nil {
		content = "工具执行错误: " + terr.Error()
	}
	// D3：重复调用劝导（advisory，不阻断）——同参数调用在滑动窗口内越线时
	// 注入提醒前缀（仅成功执行的结果；错误/拒绝不参与重复统计）。
	if terr == nil && !rejected && sessionID != "" {
		key := toolCallKey(call.Name, call.Arguments)
		if remind, count := repeatFor(toolExecOpts{repeat: repeat}).record(sessionID, key); remind {
			content = repeatAdviceText(call.Name, count) + content
		}
	}
	emit(ToolEvent{Kind: "end", Call: call, Result: content, Err: terr, Rejected: rejected, Elapsed: elapsed})
	return toolBatchResult{callID: call.ID, content: content}
}

// assistantToolCallMsg 构造带 tool_calls 的 assistant 消息（content=null）。
func assistantToolCallMsg(toolCalls []*ToolCall) reqMessage {
	wires := make([]toolCallWire, 0, len(toolCalls))
	for _, tc := range toolCalls {
		argsJSON, _ := json.Marshal(tc.Arguments)
		if tc.Arguments == nil {
			argsJSON = []byte("{}")
		}
		var w toolCallWire
		w.ID = tc.ID
		w.Type = "function"
		w.Function.Name = tc.Name
		w.Function.Arguments = string(argsJSON)
		wires = append(wires, w)
	}
	return reqMessage{Role: "assistant", Content: json.RawMessage("null"), ToolCalls: wires}
}

// toolResultMsg 构造 tool 消息（带 tool_call_id）。
func toolResultMsg(toolCallID, content string) reqMessage {
	c, _ := json.Marshal(content)
	return reqMessage{Role: "tool", Content: c, ToolCallID: toolCallID}
}

// sseFrame 一条完整的 SSE data 帧（按空行分界；多行 data: 拼接为单个 payload）。
// 对应 SICP「序列作为信号流接口」：把「读行 → 拼帧 → 解析」拆成显式阶段，
// 避免把多行 JSON（大 delta、长 tool arguments）静默丢弃。
type sseFrame struct {
	data      string
	done      bool   // 见到 [DONE]
	terminal  bool   // 见到 finish_reason（任意值）
	finish    string // finish_reason 值
	toolCalls []json.RawMessage
	content   string
	reasoning string
	apiError  string
	usage     *usageInfo // P0-4：仅最后一个 chunk 携带
}

// parseSSEFrame 把一个事件块（若干行）解析为结构化的 sseFrame（纯函数，便于单测）。
// SSE 规范：一个 event 的 data 是「直到空行为止所有 data: 行的拼接」；": " 开头为注释行。
func parseSSEFrame(lines []string) (sseFrame, bool) {
	var f sseFrame
	var dataParts []string
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue // event:/id:/retry: 等非 data 字段忽略
		}
		payload := strings.TrimPrefix(line, "data:")
		if len(payload) > 0 && payload[0] == ' ' {
			payload = payload[1:]
		}
		if payload == "[DONE]" {
			f.done = true
			continue
		}
		dataParts = append(dataParts, payload)
	}
	if len(dataParts) == 0 {
		return f, f.done
	}
	// SSE 规范：多行 data: 用 "\n" 拼接。但部分网关会把一个 JSON 字符串
	// 从中间硬拆（无换行语义），此时改用 "" 拼接重试，避免静默丢帧。
	payload := strings.Join(dataParts, "\n")
	var sr streamResponse
	if err := json.Unmarshal([]byte(payload), &sr); err != nil {
		joined := strings.Join(dataParts, "")
		if err2 := json.Unmarshal([]byte(joined), &sr); err2 != nil {
			// 畸形帧不再静默吞掉：交给调用方记录并跳过（返回 ok=false 但不含 apiError）。
			return f, false
		}
		payload = joined
	}
	if sr.Error != nil && sr.Error.Message != "" {
		f.apiError = "API 错误: " + sr.Error.Message
		return f, true
	}
	if len(sr.Choices) > 0 {
		ch := sr.Choices[0]
		f.toolCalls = ch.Delta.ToolCalls
		f.content = ch.Delta.Content
		f.reasoning = ch.Delta.ReasoningContent
		if ch.FinishReason != "" {
			f.terminal = true
			f.finish = ch.FinishReason
		}
	}
	// P0-4：usage 帧（通常在 [DONE] 之前的最后一个 chunk）
	f.usage = extractUsage(&sr)
	return f, true
}

// streamOnce 执行单轮流式请求：构造请求、发送、解析 SSE。
// 返回累积的工具调用（若需执行）、是否正常终止（stop/无工具调用）、错误。
//
// 与旧实现的差异（见 ANALYSIS.md §2 B1-B6）：
//   - 按空行累积多行 data:，不再逐行 unmarshal
//   - 显式记录 sawTerminal（[DONE] 或 finish_reason）；连接被截断返回错误而非「成功」
//   - 见到 finish_reason 仍 drain 到流结束（不提前 break），不丢后续 delta
//   - scanner.Err() 一律返回错误；取消时返回 context.Canceled 而非伪装成功
//   - chat:error 由 streamChat 统一发射一次，此处不再重复 Emit
//
// streamModel 模型流式调用的共享入口：DSH 宿主 agent/pre-step 瀑布 + 纯核心
// streamModelCore。只负责请求构造与流式解析；增量/usage 经回调交给调用方
// （Wails 事件、EventBus、落库等职责由调用方承担）。
func (c *ChatService) streamModel(ctx context.Context, sessionID, baseURL, apiKey, model, reasoningEffort string, conversation []reqMessage, tools []map[string]any, onDelta func(delta, reasoning string), onUsage func(*usageInfo)) ([]*ToolCall, bool, error) {
	// P2-1（DSH 插件宿主桥）：agent/pre-step 瀑布——插件可审查/改写本轮消息序列。
	// fail-open：宿主未启用/超时/错误按原 conversation 继续。
	if exec, hErr := getDshPluginHost(ctx); hErr == nil {
		payload := map[string]any{"model": model, "messages": serializeReqMessages(conversation)}
		if res, wErr := exec.RunWaterfall(ctx, "agent/pre-step", payload); wErr == nil && res.Modified {
			if msgs, ok := res.Payload["messages"].([]any); ok {
				if rewritten, pErr := deserializeReqMessages(msgs); pErr == nil && len(rewritten) > 0 {
					conversation = rewritten
				}
			}
		}
	}
	return streamModelCore(ctx, baseURL, apiKey, model, reasoningEffort, conversation, tools, onDelta, onUsage)
}

func (c *ChatService) streamOnce(ctx context.Context, app *application.App, sessionID, baseURL, apiKey, model string, conversation []reqMessage, reasoningEffort string, tools []map[string]any) ([]*ToolCall, bool, error) {
	// 模型流式调用委托给 streamModel（dsh 宿主 pre-step + 纯核心 streamModelCore）；
	// Wails 事件与 DSH 宿主转发由回调承担，usage 落库/金额估算保留在本函数尾部（行为不变）。
	var lastUsage *usageInfo
	toolCalls, stop, err := c.streamModel(ctx, sessionID, baseURL, apiKey, model, reasoningEffort, conversation, tools,
		func(delta, reasoning string) {
			if delta != "" {
				app.Event.Emit("chat:delta", chatDelta{Delta: delta, SessionID: sessionID})
				// P3-1（DSH 插件宿主桥）：llm/stream 观察型转发——插件可观察流式
				// token（统计/记录/敏感词检测）。emit 而非 waterfall（观察不改写——
				// 与 DSH 的改写型 listener 语义差异如实记录于 PLUGIN_HOSTING_EVAL），
				// 异步（单独 goroutine + 宿主侧丢弃积压），流式循环零阻塞。
				if exec, hErr := getDshPluginHost(ctx); hErr == nil {
					exec.EmitAsync("llm/stream", map[string]any{
						"sessionID": sessionID, "delta": delta, "model": model,
					})
				}
			}
			if reasoning != "" {
				app.Event.Emit("chat:reasoning", chatDelta{Delta: reasoning, SessionID: sessionID})
			}
		},
		func(u *usageInfo) { lastUsage = u },
	)
	if err != nil {
		return nil, false, err
	}
	// P0-4：每轮（含工具调用轮）usage 都同步缓存 + 发事件。
	// 缓存供前端 finalizeStream 拉取（异步事件可能晚于落盘，见 GetLastUsage 注释）。
	// 金额估算在这里补齐：本函数是唯一知道「本次请求用的是哪个 model」的位置，
	// 而价格表按模型匹配，放到记录/发事件之前算最不容易漏。
	annotateUsageCost(model, lastUsage)
	c.recordUsage(sessionID, lastUsage)
	emitUsage(app, sessionID, lastUsage)
	return toolCalls, stop, nil
}

// orderedToolCalls 按 index 排序累积的工具调用。
func orderedToolCalls(acc map[int]*ToolCall) []*ToolCall {
	if len(acc) == 0 {
		return nil
	}
	idx := make([]int, 0, len(acc))
	for k := range acc {
		idx = append(idx, k)
	}
	sort.Ints(idx)
	out := make([]*ToolCall, 0, len(idx))
	for _, k := range idx {
		out = append(out, acc[k])
	}
	return out
}

// resolveChatEndpoint 返回生效的 baseURL/apiKey（兼容旧调用方与单测）。
// 网关可用且启用时（UseGateway 且探测成功）走 DSH 本地网关，否则回退直连。
func resolveChatEndpoint(settings Settings) (baseURL, apiKey string) {
	baseURL = strings.TrimSuffix(settings.BaseURL, "/")
	apiKey = settings.APIKey
	if settings.UseGateway {
		if gw, ok := cachedHubGateway(); ok {
			baseURL = strings.TrimSuffix(gw.BaseURL, "/")
			if gw.APIKey != "" {
				apiKey = gw.APIKey
			}
		}
	}
	return baseURL, apiKey
}

// resolveChatEndpointFor 是 streamChat 使用的 provider 感知版本。
// 请求级覆盖显式指定 BaseURL 时（Σinter 右偏），网关探测不得二次覆盖它；
// 第三返回值表示本次是否确实经网关（供匿名网关的 API Key 守卫使用）。
// scopedBaseURLMarker 暴露「本次请求是否显式指定了 baseURL」。
// resolveChatEndpointFor 不能对 *scopedSettings 做硬类型断言——
// B3 之后 provider 可能是 projectSettingsProvider{base: scopedSettings}，
// 断言失败会让 ScopedBaseURL 丢失、网关探测覆盖用户的临时地址（P32 缺陷复发）。
type scopedBaseURLMarker interface {
	isScopedBaseURL() bool
}

func resolveChatEndpointFor(provider settingsProvider) (baseURL, apiKey string, gateway bool) {
	settings := provider.GetSettings()
	scopedURL := false
	if m, ok := provider.(scopedBaseURLMarker); ok {
		scopedURL = m.isScopedBaseURL()
	}
	baseURL = strings.TrimSuffix(settings.BaseURL, "/")
	apiKey = settings.APIKey
	if settings.UseGateway && !scopedURL {
		if gw, ok := cachedHubGateway(); ok {
			baseURL = strings.TrimSuffix(gw.BaseURL, "/")
			if gw.APIKey != "" {
				apiKey = gw.APIKey
			}
			gateway = true
		}
	}
	return baseURL, apiKey, gateway
}

// newChatRequest 构造 /chat/completions 请求（单测便捷入口）。
// Authorization 头必须使用 resolveChatEndpoint 解析出的 apiKey：
// 网关模式下该 key 来自 DSH（~/.dsh/openai-gateway/api-key），而非 settings.APIKey，
// 否则网关会返回 "Missing or invalid API key"。
func newChatRequest(ctx context.Context, baseURL, apiKey, model string, messages []ChatMessage, reasoningEffort string) (*http.Request, error) {
	conversation, err := buildReqMessages(messages)
	if err != nil {
		return nil, err
	}
	return newChatRequestRaw(ctx, baseURL, apiKey, model, conversation, reasoningEffort, nil)
}

// newChatRequestRaw 以 reqMessage 与可选的 tools 构造请求。
func newChatRequestRaw(ctx context.Context, baseURL, apiKey, model string, messages []reqMessage, reasoningEffort string, tools []map[string]any) (*http.Request, error) {
	reqBody, err := json.Marshal(streamRequest{
		Model:           model,
		Messages:        messages,
		Stream:          true,
		ReasoningEffort: reasoningEffort,
		Tools:           tools,
		StreamOptions:   &streamOptions{IncludeUsage: true}, // P0-4：每请求 usage
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "text/event-stream")
	return req, nil
}

// extractAPIError 尽力从错误响应里提取可读信息。
// 自动重试默认值（对齐 Pi 的 retry.* 语义）。
const (
	defaultRetryMaxAttempts = 3
	defaultRetryBaseDelayMs = 1000
	retryMaxDelay           = 30 * time.Second
)

// APIError 带 HTTP 状态码的 provider 错误。
//
// 存在的意义是**重试判定**：extractAPIError 拼出的消息在 provider 返回
// JSON error.message 时会丢掉状态码，光看字符串无法区分「429 限流」与
// 「400 参数错」。带上类型化状态码后 isRetryableError 才能做正确决策。
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return e.Msg }

// isRetryableError 判断一个错误是否值得自动重试（对齐 Pi 的 retry 语义）。
//
// **刻意只覆盖「尚未向用户流式输出任何内容」的错误**：
//   - HTTP 429 / 5xx：请求被拒，一个 token 都没发出去 → 安全
//   - 建连阶段的网络错误：同上
//
// **不重试**：
//   - 4xx（除 429）：参数/鉴权问题，重试只会再失败一次
//   - 上下文溢出：走 compact-and-retry（另一条路径）
//   - 流式中段的失败（已读取部分响应）：**用户已经看到半成品**，
//     重试会产生重复内容。要支持它必须先缓冲整段流，代价远大于收益。
//   - context.Canceled / DeadlineExceeded：用户主动停止
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
	}
	msg := strings.ToLower(err.Error())
	// 建连阶段：请求发出前/响应头到达前失败（streamer 里响应体开始读取之后的
	// 错误文案是「读取响应流…」，不在此列）。
	return strings.Contains(msg, "网络请求失败")
}

// retryDelay 计算第 attempt 次重试前的退避时长（指数退避 + full jitter，带上限）。
//
// full jitter（审计 B12，2026-11-16）：在指数上界内随机取值——多客户端同时
// 429 时，无抖动的整齐退避会让它们在同一时刻集体重试（共振），服务端持续
// 拒绝。取 [0, d] 均匀分布是 AWS《Exponential Backoff and Jitter》推荐的
// full jitter 形态；期望延迟约为无抖动值的一半，重试分布因此摊平。
func retryDelay(attempt, baseDelayMs int) time.Duration {
	if baseDelayMs <= 0 {
		baseDelayMs = defaultRetryBaseDelayMs
	}
	d := time.Duration(baseDelayMs) * time.Millisecond
	for i := 0; i < attempt; i++ {
		d *= 2
		if d > retryMaxDelay {
			d = retryMaxDelay
			break
		}
	}
	// full jitter：[0, d] 均匀分布
	j := rand.Int64N(int64(d) + 1)
	return time.Duration(j)
}

// retryDelayWithRand 同 retryDelay，但随机源可注入（SimulatedClock 提供确定性随机序列）。
func retryDelayWithRand(attempt, baseDelayMs int, randFloat func() float64) time.Duration {
	if baseDelayMs <= 0 {
		baseDelayMs = defaultRetryBaseDelayMs
	}
	d := time.Duration(baseDelayMs) * time.Millisecond
	for range attempt {
		d *= 2
		if d > retryMaxDelay {
			d = retryMaxDelay
			break
		}
	}
	if randFloat == nil {
		randFloat = func() float64 { return rand.Float64() }
	}
	f := randFloat()
	if f < 0 {
		f = 0
	} else if f >= 1 {
		f = 0.999999999
	}
	return time.Duration(f * float64(d+1))
}

// retryState 一轮对话的重试计数（跨「首轮 / 溢出恢复重跑」共享）。
type retryState struct {
	attempts int
	toolsRun int
}

// runTurnWithRetry 执行一轮工具循环，对**可安全重试**的 provider 错误做指数退避重试。
//
// 两条硬性约束：
//  1. **工具执行过就绝不重试**（st.toolsRun > 0）。bash/powershell 等工具有副作用，
//     整体重跑会让命令二次执行——这不是「可能出错」，是「必然出错」。
//  2. 只重试 isRetryableError 认定的错误（尚未流式输出的 429/5xx 与建连失败）。
//
// app 为 nil（测试）时静默退避。
type retryTuning struct {
	clk      Clock
	randFunc func() float64
}

// retryOpt 注入重试退避的时钟与随机源（默认真实时钟 + 全局 rand.Float64）。
type retryOpt func(*retryTuning)

func withRetryClock(clk Clock) retryOpt {
	return func(t *retryTuning) { t.clk = clk }
}

func withRetryRand(fn func() float64) retryOpt {
	return func(t *retryTuning) { t.randFunc = fn }
}

func runTurnWithRetry(
	ctx context.Context,
	run func() error,
	st *retryState,
	settings Settings,
	bus EventBus,
	sessionID string,
	opts ...retryOpt,
) error {
	tuning := retryTuning{clk: realClock{}, randFunc: func() float64 { return rand.Float64() }}
	for _, opt := range opts {
		opt(&tuning)
	}
	if tuning.clk == nil {
		tuning.clk = realClock{}
	}
	for {
		err := run()
		if err == nil {
			return nil
		}
		if !settings.RetryEnabled || !isRetryableError(err) ||
			st.toolsRun > 0 || st.attempts >= settings.RetryMaxAttempts {
			return err
		}
		delay := retryDelayWithRand(st.attempts, settings.RetryBaseDelayMs, tuning.randFunc)
		log.Printf("请求失败，%s 后自动重试（第 %d/%d 次）: %v",
			delay, st.attempts+1, settings.RetryMaxAttempts, err)
		if bus != nil && sessionID != "" {
			bus.Emit(Event{Type: "chat:retry", Payload: RetryEvent{
				SessionID:   sessionID,
				Attempt:     st.attempts + 1,
				MaxAttempts: settings.RetryMaxAttempts,
				DelayMs:     delay.Milliseconds(),
				Reason:      err.Error(),
			}})
		}
		timer := tuning.clk.Timer(delay)
		select {
		case <-timer.C():
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		st.attempts++
	}
}

func extractAPIError(body string, status int) string {
	var er struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &er); err == nil && er.Error.Message != "" {
		return er.Error.Message
	}
	if body != "" {
		return fmt.Sprintf("API 返回 %d: %s", status, body)
	}
	return fmt.Sprintf("API 返回 %d", status)
}
