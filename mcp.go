package main

// MCP local 子集（ROADMAP P5-2）：仅 stdio 传输的 Model Context Protocol 客户端。
//
// 范围（刻意收敛，对齐 Pi 的「先本地、可插拔」路线）：
//   - 传输：stdio（子进程）+ Streamable HTTP（C1，含 OAuth PKCE 与本地回环回调）。
//   - 方法：initialize / notifications/initialized / tools/list / tools/call
//     （+ resources/list / prompts/list，按配置作为只读工具暴露）。
//   - 命名：工具以 `<server>_<tool>` 暴露，避免与内置工具（read/write/...）冲突。
//   - 权限：MCP 调用走 P3 的逐次确认门禁（action = "mcp"，resource = 限定名），
//     可被 permissions.json 的规则表覆盖（allow / ask / deny）。
//   - 不做：resource 订阅（list+read 已覆盖只读场景）、sampling、进度回调。
//
// 与内置工具的关系：内置工具编译期已知、可 diff / 可快照（P1-4 / P2-2）；
// MCP 工具走同一套 confirm 门禁，但**不**参与文件快照——其副作用发生在
// MCP 服务器进程侧，本进程无从记录前像。这是「工具可插拔」与「撤销精确性」
// 之间的显式取舍（对齐 Pi：MCP 是工具源，不是可逆操作的载体）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// mcpProtocolVersion 客户端声明的协议版本。服务端可回更低版本，以响应为准。
	mcpProtocolVersion = "2024-11-05"

	// mcpInitializeTimeout 单服务器 initialize 超时。无响应的子进程不能让启动卡死，
	// 故此处给一个硬上限（工具调用本身的超时另计）。
	mcpInitializeTimeout = 15 * time.Second
	// mcpCallTimeout 单次 tools/call 的默认超时。长任务可被上层 ctx 提前取消。
	mcpCallTimeout = 5 * time.Minute
	// mcpMaxMessageBytes 单条 stdio 消息上限（64 MiB）：覆盖工具返回大段文本的场景。
	mcpMaxMessageBytes = 64 << 20
)

// errMCPClosed 连接已关闭（进程退出或主动 shutdown）。
var errMCPClosed = errors.New("mcp: 连接已关闭")

// mcpSupportedProtocolVersions MCP 已发布且本客户端兼容的协议版本集合。
// 服务端返回集合外版本（含空串）时拒绝握手，不进入就绪态。
var mcpSupportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
}

// mcpSource 是当前进程的 MCP 工具源（P5-2）。
// 采用进程级单例（与 SetToolOutputLimits 的「进程级配置快照」一致）：ChatService
// 构造时注入、关闭时清理；工具执行层（tools.go）据此把 `<server>_<tool>` 路由到 MCP。
// 之所以不逐层传参：工具执行链（runToolLoopObserved → executeToolBatch → runSingleTool →
// executeToolCtx）已有 4 个可选能力参数，再加一个会显著放大签名；而 MCP 是进程级
// 能力（服务器配置随 Settings 持久化），进程内唯一来源合理。
var (
	mcpSourceMu sync.RWMutex
	mcpSource   MCPToolSource
)

// SetMCPSource 注入 MCP 工具源；传 nil 表示禁用 MCP。
func SetMCPSource(s MCPToolSource) {
	mcpSourceMu.Lock()
	mcpSource = s
	mcpSourceMu.Unlock()
}

// GetMCPSource 返回当前 MCP 工具源（可能为 nil）。
func GetMCPSource() MCPToolSource {
	mcpSourceMu.RLock()
	defer mcpSourceMu.RUnlock()
	return mcpSource
}

// ─────────────── 配置与类型 ───────────────

// MCPServerConfig 一个 stdio MCP 服务器的声明式配置（随 Settings 持久化）。
type MCPServerConfig struct {
	Name    string   `json:"name"`
	Command string   `json:"command"` // stdio 传输的命令（HTTP 传输留空）
	Args    []string `json:"args,omitempty"`
	Env     []string `json:"env,omitempty"` // KEY=VALUE，追加到进程环境
	Enabled bool     `json:"enabled"`
	// ── C1 远程 MCP（Streamable HTTP）──
	// URL 非空 = HTTP 传输（Command 留空）；两者互斥。
	URL string `json:"url,omitempty"`
	// OAuth（可选）：URL 非空且需要鉴权时填。clientID 由授权服务方提供。
	AuthURL  string   `json:"authUrl,omitempty"`  // AS 的 /authorize
	TokenURL string   `json:"tokenUrl,omitempty"` // AS 的 /token
	ClientID string   `json:"clientId,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	// Resources/Prompts（可选）：把服务器的资源/提示模板暴露为工具（C1 第三层）。
	ExposeResources bool `json:"exposeResources,omitempty"`
	ExposePrompts   bool `json:"exposePrompts,omitempty"`
}

// MCPToolDef 服务器自报的工具定义（tools/list 的单项）。
type MCPToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// MCPToolInfo 供前端展示的扁平工具信息（Wails 绑定）。
type MCPToolInfo struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// MCPToolSource 暴露 MCP 工具的「解析限定名」与「调用」两个能力。
// 工具执行层（tools.go）只依赖此接口，便于测试注入假实现。
type MCPToolSource interface {
	// Resolve 把 `<server>_<tool>` 拆成 server / tool；非 MCP 工具返回 ok=false。
	Resolve(name string) (server, tool string, ok bool)
	// Call 在指定服务器上调用工具。
	Call(ctx context.Context, server, tool string, args map[string]any) (string, error)
}

// mcpToolRef 限定名 → 服务器/工具（C1：kind 区分 tool/resource/prompt）。
type mcpToolRef struct {
	server string
	tool   string
	// kind: "tool"（默认）| "resource" | "prompt"。resource/prompt 只在 HTTP
	// 服务器上出现（stdio 服务器未暴露这两类能力面）。
	kind   string
	target string // resource 的 URI / prompt 的模板名
}

// MCPRegistry 管理若干 stdio MCP 服务器：按需启动、缓存 tools/list、暴露限定名工具。
// 并发安全：配置更新与工具查询可并行进行。
type MCPRegistry struct {
	mu          sync.RWMutex
	cfgs        []MCPServerConfig
	servers     map[string]*mcpServer     // stdio 服务器（按 Name）
	httpServers map[string]*mcpHTTPClient // C1：HTTP 服务器（按 Name）
	byTool      map[string]mcpToolRef     // `<server>_<tool>` → ref
	dirty       bool                      // 配置变更后需重新同步
}

// NewMCPRegistry 创建注册表；cfgs 可为空（此时工具集为空，行为与未启用 MCP 一致）。
func NewMCPRegistry(cfgs []MCPServerConfig) *MCPRegistry {
	return &MCPRegistry{
		cfgs:        append([]MCPServerConfig(nil), cfgs...),
		servers:     map[string]*mcpServer{},
		httpServers: map[string]*mcpHTTPClient{},
		byTool:      map[string]mcpToolRef{},
		dirty:       len(cfgs) > 0,
	}
}

// SetConfigs 更新服务器配置；返回是否发生变化。变化时标记 dirty，由后续 Sync 生效。
func (r *MCPRegistry) SetConfigs(cfgs []MCPServerConfig) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sameMCPConfigs(r.cfgs, cfgs) {
		return false
	}
	r.cfgs = append([]MCPServerConfig(nil), cfgs...)
	r.dirty = true
	return true
}

// Configs 返回当前配置副本（供 UI 展示）。
func (r *MCPRegistry) Configs() []MCPServerConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]MCPServerConfig(nil), r.cfgs...)
}

// Sync 确保所有启用的服务器已连接并缓存其 tools/list。
// 幂等：无配置或已同步时立即返回。单个服务器失败只记日志并跳过，不阻塞其余服务器。
func (r *MCPRegistry) Sync(ctx context.Context) {
	r.mu.RLock()
	dirty := r.dirty
	r.mu.RUnlock()
	if !dirty {
		return
	}

	// 抢占式清 dirty，避免并发 Sync 重复启动进程。
	r.mu.Lock()
	if !r.dirty {
		r.mu.Unlock()
		return
	}
	r.dirty = false
	cfgs := append([]MCPServerConfig(nil), r.cfgs...)
	existing := map[string]*mcpServer{}
	existingHTTP := map[string]*mcpHTTPClient{}
	for name, s := range r.servers {
		existing[name] = s
	}
	for name, s := range r.httpServers {
		existingHTTP[name] = s
	}
	r.mu.Unlock()

	live := map[string]*mcpServer{}
	liveHTTP := map[string]*mcpHTTPClient{}
	byTool := map[string]mcpToolRef{}
	for _, cfg := range cfgs {
		if !cfg.Enabled || strings.TrimSpace(cfg.Name) == "" {
			continue
		}
		// C1：按配置选择传输——URL 非空走 Streamable HTTP，否则 stdio 子进程。
		if cfg.URL != "" {
			srv := existingHTTP[cfg.Name]
			if srv == nil || srv.cfg.URL != cfg.URL {
				if srv != nil {
					srv.close()
				}
				var tokens *mcpTokenStore
				if cfg.AuthURL != "" && cfg.TokenURL != "" && cfg.ClientID != "" {
					tokens = newMCPTokenStore(cfg.Name, cfg.AuthURL, cfg.TokenURL, cfg.ClientID, cfg.Scopes)
				}
				srv = newMCPHTTPClient(cfg, tokens)
			}
			tools, err := syncHTTPServer(ctx, srv, cfg)
			if err != nil {
				log.Printf("MCP 服务器 %q (http) 同步失败: %v", cfg.Name, err)
				continue
			}
			liveHTTP[cfg.Name] = srv
			byTool = appendToolRefs(byTool, cfg.Name, tools, cfg)
			continue
		}
		srv := existing[cfg.Name]
		if srv == nil {
			srv = newMCPServer(cfg)
		}
		if !srv.ready() {
			if err := srv.start(ctx); err != nil {
				log.Printf("MCP 服务器 %q 启动失败: %v", cfg.Name, err)
				continue
			}
		}
		tools, err := srv.listTools(ctx)
		if err != nil {
			log.Printf("MCP 服务器 %q tools/list 失败: %v", cfg.Name, err)
			continue
		}
		live[cfg.Name] = srv
		byTool = appendToolRefs(byTool, cfg.Name, tools, cfg)
	}

	// 关闭被移除/禁用的服务器，避免僵尸进程/僵尸会话。
	for name, srv := range existing {
		if _, keep := live[name]; !keep {
			srv.shutdown()
		}
	}
	for name, srv := range existingHTTP {
		if _, keep := liveHTTP[name]; !keep {
			srv.close()
		}
	}

	r.mu.Lock()
	r.servers = live
	r.httpServers = liveHTTP
	r.byTool = byTool
	r.mu.Unlock()
}

// syncHTTPServer HTTP 传输的握手 + tools/list（stdio 版的对应物）。
// 401 时若配置了 OAuth 则启动交互式授权流程（浏览器 + 回环回调）后重试一次。
func syncHTTPServer(ctx context.Context, srv *mcpHTTPClient, cfg MCPServerConfig) ([]MCPToolDef, error) {
	if !srv.isInitialized() {
		if err := srv.initialize(ctx); err != nil {
			// 401 且配置了 OAuth → 启动授权流程再试一次
			if strings.Contains(err.Error(), "401") && srv.tokens != nil {
				if ferr := srv.tokens.runOAuthFlow(); ferr != nil {
					return nil, fmt.Errorf("OAuth 授权未完成: %w", ferr)
				}
				if err := srv.initialize(ctx); err != nil {
					return nil, err
				}
			} else {
				return nil, err
			}
		}
	}
	tools, err := srv.listTools(ctx)
	if err != nil {
		return nil, err
	}
	// C1 第三层：Resources/Prompts 作为只读工具暴露（按配置）。
	if cfg.ExposeResources {
		if rtools, rerr := srv.listResourceTools(ctx); rerr == nil {
			tools = append(tools, rtools...)
		} else {
			log.Printf("MCP 服务器 %q resources/list 失败（忽略）: %v", cfg.Name, rerr)
		}
	}
	if cfg.ExposePrompts {
		if ptools, perr := srv.listPromptTools(ctx); perr == nil {
			tools = append(tools, ptools...)
		} else {
			log.Printf("MCP 服务器 %q prompts/list 失败（忽略）: %v", cfg.Name, perr)
		}
	}
	// 缓存工具定义：ToolDefinitions/Tools 的只读快照来源（stdio 版存于 mcpServer.tools）。
	srv.storeTools(tools)
	return tools, nil
}

// appendToolRefs 把工具列表登记进限定名表 + Resources/Prompts 的调用适配。
func appendToolRefs(byTool map[string]mcpToolRef, server string, tools []MCPToolDef, cfg MCPServerConfig) map[string]mcpToolRef {
	for _, t := range tools {
		if strings.TrimSpace(t.Name) == "" {
			continue
		}
		byTool[server+"_"+t.Name] = mcpToolRef{server: server, tool: t.Name}
	}
	return byTool
}

// Resolve 实现 MCPToolSource。
func (r *MCPRegistry) Resolve(name string) (string, string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ref, ok := r.byTool[name]
	if !ok {
		return "", "", false
	}
	return ref.server, ref.tool, true
}

// Call 实现 MCPToolSource。
func (r *MCPRegistry) Call(ctx context.Context, server, tool string, args map[string]any) (string, error) {
	// C1：先查 HTTP 服务器（remote），再查 stdio（local）——名字不冲突（同一张 cfgs 表）。
	r.mu.RLock()
	hsrv := r.httpServers[server]
	ssrv := r.servers[server]
	r.mu.RUnlock()
	if hsrv != nil {
		return hsrv.callTool(ctx, tool, args)
	}
	if ssrv == nil {
		return "", fmt.Errorf("mcp: 未找到服务器 %q", server)
	}
	return ssrv.callTool(ctx, tool, args)
}

// ToolDefinitions 返回供模型使用的 MCP 工具定义（OpenAI function 格式）。
// 会先触发 Sync（若配置变更），因此应在请求开始时调用一次并复用。
func (r *MCPRegistry) ToolDefinitions(ctx context.Context) []map[string]any {
	r.Sync(ctx)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]map[string]any, 0, len(r.byTool))
	// 按服务器名排序，保证同一次请求内工具顺序稳定（模型对顺序敏感度低，但可复现性重要）。
	// C1：stdio 与 HTTP 服务器合并排序（工具限定名不分传输）。
	servers := make([]string, 0, len(r.servers)+len(r.httpServers))
	for name := range r.servers {
		servers = append(servers, name)
	}
	for name := range r.httpServers {
		servers = append(servers, name)
	}
	sortStrings(servers)
	for _, name := range servers {
		if srv, ok := r.servers[name]; ok {
			for _, t := range srv.toolsSnapshot() {
				out = append(out, mcpToolDefinition(name, t))
			}
			continue
		}
		if hsrv, ok := r.httpServers[name]; ok {
			for _, t := range hsrv.toolsSnapshot() {
				out = append(out, mcpToolDefinition(name, t))
			}
		}
	}
	return out
}

// Tools 返回扁平工具信息（供 UI 展示）。按服务器分组遍历一次，避免
// 以 byTool 为外层导致同一服务器的工具被重复追加。
func (r *MCPRegistry) Tools() []MCPToolInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	servers := make([]string, 0, len(r.servers)+len(r.httpServers))
	for name := range r.servers {
		servers = append(servers, name)
	}
	for name := range r.httpServers {
		servers = append(servers, name)
	}
	sortStrings(servers)
	out := make([]MCPToolInfo, 0, len(r.byTool))
	for _, name := range servers {
		if srv, ok := r.servers[name]; ok {
			for _, t := range srv.toolsSnapshot() {
				out = append(out, MCPToolInfo{Server: name, Name: t.Name, Description: t.Description})
			}
			continue
		}
		if hsrv, ok := r.httpServers[name]; ok {
			for _, t := range hsrv.toolsSnapshot() {
				out = append(out, MCPToolInfo{Server: name, Name: t.Name, Description: t.Description})
			}
		}
	}
	sortMCPToolInfos(out)
	return out
}

// Shutdown 关闭全部服务器进程。
func (r *MCPRegistry) Shutdown() {
	r.mu.Lock()
	servers := make([]*mcpServer, 0, len(r.servers))
	for _, s := range r.servers {
		servers = append(servers, s)
	}
	r.servers = map[string]*mcpServer{}
	r.byTool = map[string]mcpToolRef{}
	r.mu.Unlock()
	for _, s := range servers {
		s.shutdown()
	}
}

// mcpToolDefinition 把 MCP 的 inputSchema 直接映射为 OpenAI function parameters。
func mcpToolDefinition(server string, t MCPToolDef) map[string]any {
	schema := t.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        server + "_" + t.Name,
			"description": t.Description,
			"parameters":  schema,
		},
	}
}

// sameMCPConfigs 用 JSON 规范化比较两组配置（顺序敏感：列表顺序影响启动顺序）。
func sameMCPConfigs(a, b []MCPServerConfig) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ab, bb)
}

// ─────────────── JSON-RPC 帧 ───────────────

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpResponse struct {
	result json.RawMessage
	rpcErr *mcpRPCError
}

// ─────────────── 单个 stdio 服务器 ───────────────

type mcpServer struct {
	cfg MCPServerConfig

	// mu 守护进程句柄、id 分配、pending 表与工具缓存。
	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	nextID    int64
	pending   map[int64]chan mcpResponse
	tools     []MCPToolDef
	readyFlag bool
	// negotiatedVersion 服务端在 initialize 响应中确认的协议版本（遵循服务端回退值）。
	negotiatedVersion string
	closed            bool
	done              chan struct{}

	closeOnce sync.Once

	// callMu 串行化同一服务器的请求（JSON-RPC id 单调递增，写帧需有序）。
	callMu  sync.Mutex
	writeMu sync.Mutex
}

func newMCPServer(cfg MCPServerConfig) *mcpServer {
	return &mcpServer{
		cfg:     cfg,
		pending: map[int64]chan mcpResponse{},
		done:    make(chan struct{}),
	}
}

// start 启动子进程并完成 initialize 握手。
func (s *mcpServer) start(ctx context.Context) error {
	s.mu.Lock()
	if s.readyFlag {
		s.mu.Unlock()
		return nil
	}
	if s.closed {
		s.mu.Unlock()
		return errMCPClosed
	}
	s.mu.Unlock()

	cmd := exec.Command(s.cfg.Command, s.cfg.Args...)
	if len(s.cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), s.cfg.Env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("mcp: 创建 stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("mcp: 创建 stdout: %w", err)
	}
	prepareProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("mcp: 启动 %q 失败: %w", s.cfg.Command, err)
	}

	s.mu.Lock()
	s.cmd = cmd
	s.stdin = stdin
	s.stdout = stdout
	s.done = make(chan struct{})
	s.mu.Unlock()
	go s.readLoop()

	initCtx, cancel := context.WithTimeout(ctx, mcpInitializeTimeout)
	defer cancel()
	if err := s.initialize(initCtx); err != nil {
		s.shutdown()
		return fmt.Errorf("mcp: initialize %q: %w", s.cfg.Name, err)
	}

	s.mu.Lock()
	s.readyFlag = true
	s.mu.Unlock()
	return nil
}

// initialize 发送 initialize 请求并随后发出 initialized 通知。
func (s *mcpServer) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "deepseek-desktop", "version": appVersion},
	}
	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := s.call(ctx, "initialize", params, &result); err != nil {
		return err
	}
	// 按 MCP 规范校验服务端确认的版本：允许服务端回退到受支持的旧版本，
	// 但空串/未知版本属于协议不兼容（Envoy NACK：拒绝时不进入就绪态）。
	if !mcpSupportedProtocolVersions[result.ProtocolVersion] {
		return fmt.Errorf("mcp: 服务器 %q 返回不支持的协议版本 %q（客户端请求 %q）",
			s.cfg.Name, result.ProtocolVersion, mcpProtocolVersion)
	}
	// notifications/initialized 是规范握手第二步；写失败说明管道已断，
	// 不能继续当作就绪（否则后续 tools/list/call 会挂到超时）。
	if err := s.notify("notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("mcp: 发送 initialized 通知失败: %w", err)
	}
	s.mu.Lock()
	s.negotiatedVersion = result.ProtocolVersion
	s.mu.Unlock()
	return nil
}

// listTools 拉取并缓存 tools/list。
func (s *mcpServer) listTools(ctx context.Context) ([]MCPToolDef, error) {
	var res struct {
		Tools []MCPToolDef `json:"tools"`
	}
	if err := s.call(ctx, "tools/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.tools = res.Tools
	s.mu.Unlock()
	return res.Tools, nil
}

// mcpCallResult tools/call 的响应结构。
type mcpCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// render 把内容块拼成文本。非 text 块退化为 JSON；空结果给明确占位，
// 避免模型拿到空字符串而困惑。
func (r mcpCallResult) render() string {
	texts := make([]string, 0, len(r.Content))
	for _, b := range r.Content {
		if b.Type == "text" || b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n")
	}
	if raw, err := json.Marshal(r.Content); err == nil {
		return string(raw)
	}
	return "(MCP 工具无文本输出)"
}

// callTool 调用单个工具。isError=true 时把内容当作错误说明返回（不中断工具循环，
// 让模型自行决定下一步）；传输/协议错误才返回 error。
func (s *mcpServer) callTool(ctx context.Context, tool string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	var res mcpCallResult
	if err := s.call(callCtx, "tools/call", map[string]any{"name": tool, "arguments": args}, &res); err != nil {
		return "", fmt.Errorf("mcp: 服务器 %q 工具 %q 调用失败: %w", s.cfg.Name, tool, err)
	}
	return res.render(), nil
}

// call 发送一个 JSON-RPC 请求并等待配对响应。
func (s *mcpServer) call(ctx context.Context, method string, params any, out any) error {
	s.callMu.Lock()
	defer s.callMu.Unlock()

	s.mu.Lock()
	if s.closed || s.stdin == nil {
		s.mu.Unlock()
		return errMCPClosed
	}
	id := s.nextID
	s.nextID++
	ch := make(chan mcpResponse, 1)
	s.pending[id] = ch
	s.mu.Unlock()

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		s.removePending(id)
		return err
	}
	if err := s.writeLine(raw); err != nil {
		s.removePending(id)
		return err
	}

	select {
	case resp := <-ch:
		s.removePending(id)
		if resp.rpcErr != nil {
			return fmt.Errorf("mcp: %s 返回错误 %d: %s", method, resp.rpcErr.Code, resp.rpcErr.Message)
		}
		if out != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, out); err != nil {
				return fmt.Errorf("mcp: %s 结果解析失败: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		s.removePending(id)
		return ctx.Err()
	case <-s.done:
		s.removePending(id)
		return errMCPClosed
	}
}

// notify 发送一条 JSON-RPC 通知（无 id，不等待响应）。
func (s *mcpServer) notify(method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return s.writeLine(raw)
}

// writeLine 写一帧（消息 + '\n'）。
func (s *mcpServer) writeLine(raw []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	stdin := s.stdin
	s.mu.Unlock()
	if stdin == nil {
		return errMCPClosed
	}
	if _, err := stdin.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("mcp: 写入服务器 %q 失败: %w", s.cfg.Name, err)
	}
	return nil
}

// readLoop 持续读取响应帧，按 id 分发给等待者；退出时关闭连接。
func (s *mcpServer) readLoop() {
	defer s.shutdown()
	sc := bufio.NewScanner(s.stdout)
	sc.Buffer(make([]byte, 0, 64*1024), mcpMaxMessageBytes)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		s.dispatch(line)
	}
}

// dispatch 解析一帧并把响应交给对应 pending 通道。无 id 的帧（通知）忽略。
func (s *mcpServer) dispatch(line []byte) {
	var env struct {
		ID     *int64          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *mcpRPCError    `json:"error"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return
	}
	if env.ID == nil {
		return
	}
	s.mu.Lock()
	ch := s.pending[*env.ID]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	// 通道 buffered(1)：非阻塞发送；若接收方已超时/取消则丢弃。
	select {
	case ch <- mcpResponse{result: env.Result, rpcErr: env.Error}:
	default:
	}
}

func (s *mcpServer) removePending(id int64) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

func (s *mcpServer) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyFlag
}

func (s *mcpServer) toolsSnapshot() []MCPToolDef {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]MCPToolDef(nil), s.tools...)
}

// shutdown 关闭连接并终止进程。幂等。
func (s *mcpServer) shutdown() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		stdin := s.stdin
		cmd := s.cmd
		done := s.done
		s.closed = true
		s.readyFlag = false
		s.mu.Unlock()
		if done != nil {
			close(done)
		}
		if stdin != nil {
			_ = stdin.Close()
		}
		if cmd != nil {
			// 结束进程树（Windows 下 taskkill /T 处理 cmd.exe 包装的孙进程）。
			killProcessTree(cmd)
		}
	})
}

// sanitizeMCPServers 规范化 MCP 服务器列表：丢弃空名与含空白的服务器名，
// 同名后者覆盖前者（声明式配置「后写生效」），Args/Env 去空白。
// C1：URL 型服务器（Command 为空）合法——URL 非空即 HTTP 传输。
// 配置损坏不应让应用崩溃（对齐权限规则的容错策略）。
func sanitizeMCPServers(in []MCPServerConfig) []MCPServerConfig {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]int{}
	out := make([]MCPServerConfig, 0, len(in))
	for _, s := range in {
		name := strings.TrimSpace(s.Name)
		cmd := strings.TrimSpace(s.Command)
		s.URL = strings.TrimSpace(s.URL)
		// 名字必填且无空白；Command 与 URL 至少有一个（传输二选一）
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			continue
		}
		if cmd == "" && s.URL == "" {
			continue
		}
		s.Name = name
		s.Command = cmd
		s.Args = trimStringSlice(s.Args)
		s.Env = trimStringSlice(s.Env)
		if idx, dup := seen[name]; dup {
			out[idx] = s
			continue
		}
		seen[name] = len(out)
		out = append(out, s)
	}
	return out
}

// trimStringSlice 去除切片元素首尾空白并丢弃空串。
func trimStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ─────────────── 工具执行集成 ───────────────

// execMCP 执行一次 MCP 工具调用（P5-2）。
// 安全模型与内置工具一致：先过 P3 的逐次确认门禁（action=mcp，resource=限定名），
// 用户拒绝则不执行并把拒绝说明当作工具结果返回模型（而非报错，避免中断工具循环）。
// 结果经统一的工具输出上限处理（tools.go spillToolOutput：超限内容落盘而非丢弃），
// 防止超大响应撑爆上下文。
func execMCP(ctx context.Context, call ToolCall, confirm ConfirmFunc, src MCPToolSource, server, tool string) (string, error) {
	qualified := server + "_" + tool
	if !confirm(ActionMCP, qualified) {
		return "MCP 工具调用被用户拒绝: " + qualified, nil
	}
	content, err := src.Call(ctx, server, tool, call.Arguments)
	if err != nil {
		return "", err
	}
	// 与内置 exec 工具同一口径：超限输出落盘而非丢弃（P1-3），
	// 结果里附完整文件路径，模型可用 read 工具按需取用。
	return spillToolOutput(content), nil
}

// ─────────────── 排序小工具（避免在热路径引入 sort 的额外开销由编译器内联） ───────────────

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func sortMCPToolInfos(s []MCPToolInfo) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && mcpToolInfoLess(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func mcpToolInfoLess(a, b MCPToolInfo) bool {
	if a.Server != b.Server {
		return a.Server < b.Server
	}
	return a.Name < b.Name
}
