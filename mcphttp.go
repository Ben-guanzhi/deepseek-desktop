package main

// 远程 MCP 传输：Streamable HTTP（MCP 2025-03-26 规范）。
// GAP_PLAN C1 第一层——与 stdio（mcp.go）共用上层协议栈
// （initialize / tools/list / tools/call），仅传输层不同：
//
//	stdio：   子进程 stdin/stdout，换行分隔 JSON-RPC 帧，readLoop 持续读。
//	http：    POST /<endpoint>（单请求/单响应或 SSE 流），JSON-RPC 会话头
//	         `Mcp-Session-Id` 由服务端在 initialize 响应中下发。
//
// 与 stdio 的差异（规范要点）：
//   - initialize 响应头里的 Mcp-Session-Id 后续请求必须回传；
//   - 响应可为 application/json（单响应）或 text/event-stream（SSE 帧序列，
//     只有一帧带 result，其余为心跳/通知）；
//   - 无请求体的通知（notifications/initialized）用 POST + 202 Accepted 确认；
//   - 服务端可随时返回 404（会话过期）→ 客户端应重新 initialize。
//
// 测试策略：mock 远程 server 用 httptest 实现 initialize/tools/list/tools/call
// 三个方法 + Mcp-Session-Id 头 + JSON 与 SSE 两种响应形态。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// mcpHTTPClient Streamable HTTP 传输的 MCP 客户端。
// 与 stdio 的 mcpServer 实现同一组上层方法（initialize/listTools/callTool），
// 但不实现 MCPToolSource——由 MCPRegistry 统一适配（见 mcp.go Sync 的分派）。
type mcpHTTPClient struct {
	cfg    MCPServerConfig
	tokens *mcpTokenStore // 可为 nil（无鉴权的远程 server）

	mu          sync.Mutex
	sessionID   string
	initialized bool
	closed      bool
	// refTable 把暴露出来的 read_resource_/get_prompt_ 工具名映射回
	// (kind, target)：资源名会被 sanitizeToolName 安全化，不可逆。
	refTable map[string]mcpToolRef
	// tools 本轮同步的工具定义缓存（ToolDefinitions/Tools 用）。
	tools []MCPToolDef

	http *http.Client
}

func newMCPHTTPClient(cfg MCPServerConfig, tokens *mcpTokenStore) *mcpHTTPClient {
	return &mcpHTTPClient{
		cfg:      cfg,
		tokens:   tokens,
		http:     &http.Client{Timeout: 0}, // 超时由每请求 ctx 控制
		refTable: map[string]mcpToolRef{},
	}
}

// mcpHTTPResult 一次 JSON-RPC over HTTP 的响应。
type mcpHTTPResult struct {
	result json.RawMessage
	rpcErr *mcpRPCError
}

// post 发送一个 JSON-RPC 请求。返回 (status, sessionID, body, contentType, error)。
func (c *mcpHTTPClient) post(ctx context.Context, payload []byte) (int, string, []byte, string, error) {
	url := strings.TrimSuffix(c.cfg.URL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, "", nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	// OAuth bearer（有 token 才带；401 交由上层走刷新/授权流程）
	if c.tokens != nil {
		if tok := c.tokens.bearerToken(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, sid, nil, "", err
	}
	defer resp.Body.Close()
	newSID := resp.Header.Get("Mcp-Session-Id")
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxMessageBytes))
	return resp.StatusCode, newSID, body, resp.Header.Get("Content-Type"), err
}

// call 实现「请求-响应」。自动处理：
//   - 200 + application/json（单响应）
//   - 200 + text/event-stream（SSE 帧序列，取第一个带 result/error 的 data 帧）
//   - 202 Accepted（通知已收，无响应体）
//   - 404（会话过期）→ 重置会话重试一次
func (c *mcpHTTPClient) call(ctx context.Context, method string, params any, out any) error {
	if c.cfg.URL == "" {
		return fmt.Errorf("mcp/http: 服务器 %q 未配置 URL", c.cfg.Name)
	}
	req := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		status, newSID, body, contentType, err := c.post(ctx, raw)
		if err != nil {
			return fmt.Errorf("mcp/http: %s: %w", method, err)
		}
		if newSID != "" {
			c.mu.Lock()
			c.sessionID = newSID
			c.mu.Unlock()
		}
		switch {
		case (status == http.StatusNotFound || status == http.StatusBadRequest) && attempt == 0:
			// 会话过期：真实 server 的两种形态都有——
			//   404：规范推荐（会话不存在）；
			//   400 + "No valid session ID provided"：官方 TypeScript SDK 的行为
			//   （联调 server-everything 实测，HTTP 400 + JSON-RPC -32000）。
			// 两者都按「会话失效」处理：重置会话 + 重新 initialize（幂等握手）后重试一次。
			c.mu.Lock()
			c.sessionID = ""
			c.initialized = false
			c.mu.Unlock()
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if !closed {
				// 重新握手（通知失败不致命）
				if ierr := c.reinitialize(ctx); ierr != nil {
					return fmt.Errorf("mcp/http: %s: 会话过期且重新初始化失败: %w", method, ierr)
				}
			}
			continue
		case status == http.StatusUnauthorized:
			// 401：token 过期/缺失。有 token store 时试一次刷新；
			// 刷新失败或无 store → 明确报错（调用方 degrade）。
			if c.tokens != nil && attempt == 0 {
				if rerr := c.tokens.refresh(); rerr == nil {
					continue
				}
			}
			return fmt.Errorf("mcp/http: %s: 未授权（401）——请在设置中重新连接该服务器", method)
		case status == http.StatusAccepted:
			return nil // 通知被接受
		case status != http.StatusOK:
			return fmt.Errorf("mcp/http: %s: HTTP %d: %s", method, status, truncateHTTPBody(body))
		}
		// 解析响应体：JSON 或 SSE
		res, perr := parseHTTPRPCResponse(body, contentType)
		if perr != nil {
			return fmt.Errorf("mcp/http: %s: %w", method, perr)
		}
		if res.rpcErr != nil {
			return fmt.Errorf("mcp/http: %s 返回错误 %d: %s", method, res.rpcErr.Code, res.rpcErr.Message)
		}
		if out != nil && len(res.result) > 0 {
			if err := json.Unmarshal(res.result, out); err != nil {
				return fmt.Errorf("mcp/http: %s 结果解析失败: %w", method, err)
			}
		}
		return nil
	}
	return fmt.Errorf("mcp/http: %s: 会话重试后仍失败", method)
}

// parseHTTPRPCResponse 按 Content-Type 解析 JSON 或 SSE 响应。
func parseHTTPRPCResponse(body []byte, contentType string) (mcpHTTPResult, error) {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/event-stream") {
		return parseSSERPC(body)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *mcpRPCError    `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return mcpHTTPResult{}, fmt.Errorf("响应不是有效 JSON: %w", err)
	}
	return mcpHTTPResult{result: env.Result, rpcErr: env.Error}, nil
}

// parseSSERPC 从 SSE 帧序列中取第一个带 result 或 error 的 data 帧。
// 心跳帧（无 data）与通知（无 result/error）跳过。
func parseSSERPC(body []byte) (mcpHTTPResult, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), mcpMaxMessageBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  *mcpRPCError    `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			continue // 非 JSON 帧（心跳注释等）跳过
		}
		if env.Result != nil || env.Error != nil {
			return mcpHTTPResult{result: env.Result, rpcErr: env.Error}, nil
		}
	}
	return mcpHTTPResult{}, fmt.Errorf("SSE 流中未找到响应帧")
}

// truncateHTTPBody 错误信息里的响应体截断（防日志爆炸）。
func truncateHTTPBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// notify HTTP 传输下通知 = POST 无 id 请求，202 Accepted 即成功。
func (c *mcpHTTPClient) notify(method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, _, _, err = c.post(ctx, raw)
	return err
}

// storeTools 缓存本轮同步的工具定义（ToolDefinitions/Tools 用）。
func (c *mcpHTTPClient) storeTools(tools []MCPToolDef) {
	c.mu.Lock()
	c.tools = tools
	c.mu.Unlock()
}

// toolsSnapshot 返回缓存的工具定义（与 stdio mcpServer 同语义）。
func (c *mcpHTTPClient) toolsSnapshot() []MCPToolDef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]MCPToolDef(nil), c.tools...)
}

// isInitialized 会话是否已完成握手。
func (c *mcpHTTPClient) isInitialized() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initialized
}

// initialize 握手（与 stdio 同语义）。
func (c *mcpHTTPClient) initialize(ctx context.Context) error {
	// 会话重置（initialize 自身不带旧会话头）
	c.mu.Lock()
	c.sessionID = ""
	c.mu.Unlock()
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "deepseek-desktop", "version": appVersion},
	}
	var result struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.call(ctx, "initialize", params, &result); err != nil {
		return err
	}
	_ = c.notify("notifications/initialized", map[string]any{})
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

// reinitialize 404 会话过期后的重新握手（initialize 的别名，语义上是恢复）。
func (c *mcpHTTPClient) reinitialize(ctx context.Context) error {
	return c.initialize(ctx)
}

// listTools / callTool 与 stdio 版同语义。
func (c *mcpHTTPClient) listTools(ctx context.Context) ([]MCPToolDef, error) {
	var res struct {
		Tools []MCPToolDef `json:"tools"`
	}
	if err := c.call(ctx, "tools/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	return res.Tools, nil
}

func (c *mcpHTTPClient) callTool(ctx context.Context, tool string, args map[string]any) (string, error) {
	// C1：资源/提示工具按 refTable 路由（tools/list 的定义与实际调用一一对应）。
	c.mu.Lock()
	ref, isRef := c.refTable[tool]
	c.mu.Unlock()
	if isRef {
		switch ref.kind {
		case "resource":
			return c.readResource(ctx, ref.target)
		case "prompt":
			return c.getPrompt(ctx, ref.target, args)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	var res mcpCallResult
	if err := c.call(callCtx, "tools/call", map[string]any{"name": tool, "arguments": args}, &res); err != nil {
		return "", fmt.Errorf("mcp: 服务器 %q 工具 %q 调用失败: %w", c.cfg.Name, tool, err)
	}
	return res.render(), nil
}

// close HTTP 传输无子进程；会话由服务端超时回收。
func (c *mcpHTTPClient) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

// ─────────────── C1 第三层：Resources / Prompts 作为只读工具 ───────────────
//
// 把服务器的资源与提示模板暴露成 `<server>_read_resource_<name>` /
// `<server>_get_prompt_<name>` 两个动作的**逐项工具**：
//   - 资源：resources/list 列出 URI → 每个资源一个工具，调用 = resources/read；
//   - 提示：prompts/list 列出模板 → 每个模板一个工具，调用 = prompts/get
//     （arguments 透传，模型按 inputSchema 填）。
//
// 为什么做成逐项工具而非「列资源」元工具：模型的 progressive admission——
// 看得到清单才会用，元工具要求两轮调用。

// mcpResource 一个远程资源（resources/list 的单项子集）。
type mcpResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// mcpPrompt 一个提示模板（prompts/list 的单项子集）。
type mcpPrompt struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Arguments   []struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Required    bool   `json:"required,omitempty"`
	} `json:"arguments,omitempty"`
}

// listResourceTools 把每个资源包成一个工具定义。
func (c *mcpHTTPClient) listResourceTools(ctx context.Context) ([]MCPToolDef, error) {
	var res struct {
		Resources []mcpResource `json:"resources"`
	}
	if err := c.call(ctx, "resources/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	// 上限：资源过多的服务器不该把工具清单撑爆（与 A3 的 maxFiles 同思路）。
	const maxResourceTools = 32
	tools := make([]MCPToolDef, 0, len(res.Resources))
	for _, r := range res.Resources {
		if r.URI == "" || len(tools) >= maxResourceTools {
			break
		}
		name := "read_resource_" + sanitizeToolName(r.Name, r.URI)
		desc := fmt.Sprintf("读取远程资源 %q（%s）。返回资源的文本内容。", r.Name, r.URI)
		if r.Description != "" {
			desc = r.Description + "（" + desc + "）"
		}
		c.mu.Lock()
		c.refTable[name] = mcpToolRef{server: c.cfg.Name, kind: "resource", target: r.URI}
		c.mu.Unlock()
		tools = append(tools, MCPToolDef{
			Name:        name,
			Description: desc,
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		})
	}
	return tools, nil
}

// listPromptTools 把每个提示模板包成一个工具定义。
func (c *mcpHTTPClient) listPromptTools(ctx context.Context) ([]MCPToolDef, error) {
	var res struct {
		Prompts []mcpPrompt `json:"prompts"`
	}
	if err := c.call(ctx, "prompts/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	const maxPromptTools = 32
	tools := make([]MCPToolDef, 0, len(res.Prompts))
	for _, p := range res.Prompts {
		if p.Name == "" || len(tools) >= maxPromptTools {
			break
		}
		name := "get_prompt_" + sanitizeToolName(p.Name, p.Name)
		props := map[string]any{}
		var required []string
		for _, a := range p.Arguments {
			props[a.Name] = map[string]any{"type": "string", "description": a.Description}
			if a.Required {
				required = append(required, a.Name)
			}
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		c.mu.Lock()
		c.refTable[name] = mcpToolRef{server: c.cfg.Name, kind: "prompt", target: p.Name}
		c.mu.Unlock()
		tools = append(tools, MCPToolDef{
			Name:        name,
			Description: fmt.Sprintf("获取远程提示模板 %q 的渲染文本。", p.Name),
			InputSchema: schema,
		})
	}
	return tools, nil
}

// '// readResource 调 resources/read 并渲染文本内容块。
func (c *mcpHTTPClient) readResource(ctx context.Context, uri string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	var res struct {
		Contents []struct {
			URI      string `json:"uri"`
			MimeType string `json:"mimeType,omitempty"`
			Text     string `json:"text,omitempty"`
			Blob     string `json:"blob,omitempty"`
		} `json:"contents"`
	}
	if err := c.call(callCtx, "resources/read", map[string]any{"uri": uri}, &res); err != nil {
		return "", fmt.Errorf("mcp: 服务器 %q 资源 %q 读取失败: %w", c.cfg.Name, uri, err)
	}
	var b strings.Builder
	for _, item := range res.Contents {
		if item.Text != "" {
			b.WriteString(item.Text)
			b.WriteString("\n")
		} else if item.Blob != "" {
			b.WriteString(fmt.Sprintf("[二进制资源 %s，%d 字节 base64——不支持展示]", item.MimeType, len(item.Blob)))
			b.WriteString("\n")
		}
	}
	if b.Len() == 0 {
		return "(资源为空)", nil
	}
	return b.String(), nil
}

// getPrompt 调 prompts/get 并把 messages 渲染成文本。
func (c *mcpHTTPClient) getPrompt(ctx context.Context, name string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	callCtx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()
	var res struct {
		Messages []struct {
			Role    string `json:"role"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := c.call(callCtx, "prompts/get", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		return "", fmt.Errorf("mcp: 服务器 %q 提示 %q 获取失败: %w", c.cfg.Name, name, err)
	}
	var b strings.Builder
	for _, m := range res.Messages {
		b.WriteString(fmt.Sprintf("【%s】%s\n\n", m.Role, m.Content.Text))
	}
	if b.Len() == 0 {
		return "(提示模板为空)", nil
	}
	return b.String(), nil
}

// sanitizeToolName 从名称/URI 生成工具名安全片段（字母数字-_, 其余转 _）。'
func sanitizeToolName(name, fallback string) string {
	s := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
	s = strings.Trim(s, "_")
	if s == "" {
		s = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, fallback)
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}
