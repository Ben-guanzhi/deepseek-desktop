package main

// MCP local 子集（P5-2）测试。
//
// 采用 Go 标准的「helper process」模式：测试二进制以环境变量 FAKE_MCP_HELPER=1
// 重新执行自身，进入一个最小 stdio MCP 服务器（initialize / tools/list / tools/call）。
// 这样无需额外构建外部二进制，同时真实覆盖 JSON-RPC 分帧、initialize 握手、
// 服务器退出清理与错误传播路径。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

const fakeMCPHelperEnv = "FAKE_MCP_HELPER"
const fakeMCPVersionEnv = "FAKE_MCP_PROTOCOL_VERSION"

// ── ───────── 最小 stdio MCP 服务器（helper process） ── ─────────

type fakeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func fakeMCPServerLoop(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var req struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		if req.ID == nil {
			continue // 通知（无 id）：不回复
		}
		result, rpcErr := fakeMCPHandle(req.Method, req.Params)
		resp := map[string]any{"jsonrpc": "2.0", "id": *req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			continue
		}
		fmt.Fprintln(out, string(raw))
	}
}

func fakeMCPHandle(method string, params json.RawMessage) (any, *fakeRPCError) {
	switch method {
	case "initialize":
		version := "2024-11-05"
		if v, ok := os.LookupEnv(fakeMCPVersionEnv); ok {
			version = v // 允许测试显式返回空串（"blank" 哨兵 → ""）
			if version == "blank" {
				version = ""
			}
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{},
			"serverInfo":      map[string]any{"name": "fake", "version": "1.0"},
		}, nil
	case "tools/list":
		return map[string]any{"tools": []any{
			map[string]any{
				"name":        "echo",
				"description": "echo back the message",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"message": map[string]any{"type": "string"},
					},
					"required": []string{"message"},
				},
			},
			map[string]any{
				"name":        "add",
				"description": "add two numbers",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"a": map[string]any{"type": "number"},
						"b": map[string]any{"type": "number"},
					},
					"required": []string{"a", "b"},
				},
			},
		}}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(params, &p) != nil {
			return nil, &fakeRPCError{Code: -32602, Message: "invalid params"}
		}
		switch p.Name {
		case "echo":
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": fmt.Sprint(p.Arguments["message"])}},
				"isError": false,
			}, nil
		case "boom":
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "boom failed"}},
				"isError": true,
			}, nil
		case "sleep":
			ms := 0
			if v, ok := p.Arguments["ms"].(float64); ok {
				ms = int(v)
			}
			time.Sleep(time.Duration(ms) * time.Millisecond)
			return map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "slept"}},
			}, nil
		default:
			return nil, &fakeRPCError{Code: -32602, Message: "unknown tool"}
		}
	default:
		return nil, &fakeRPCError{Code: -32601, Message: "method not found"}
	}
}

// TestFakeMCPServerHelper 是 helper process 入口；仅在 FAKE_MCP_HELPER=1 时运行。
func TestFakeMCPServerHelper(t *testing.T) {
	if os.Getenv(fakeMCPHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	fakeMCPServerLoop(os.Stdin, os.Stdout)
	os.Exit(0)
}

// ── ───────── 测试基础设施 ── ─────────

// fakeMCPBinary 返回以测试二进制自身充当的 MCP 服务器命令（helper process）。
func fakeMCPBinary(t *testing.T) (string, []string, []string) {
	t.Helper()
	return os.Args[0], []string{"-test.run=TestFakeMCPServerHelper"}, []string{fakeMCPHelperEnv + "=1"}
}

func newTestRegistry(t *testing.T, enabled bool) *MCPRegistry {
	t.Helper()
	exe, args, env := fakeMCPBinary(t)
	reg := NewMCPRegistry([]MCPServerConfig{{
		Name:    "fake",
		Command: exe,
		Args:    args,
		Env:     env,
		Enabled: enabled,
	}})
	reg.Sync(withTimeout(t, 20*time.Second))
	t.Cleanup(reg.Shutdown)
	return reg
}

func withTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// ── ───────── 握手与工具发现 ── ─────────

func TestMCPRegistrySyncAndResolve(t *testing.T) {
	reg := newTestRegistry(t, true)

	server, tool, ok := reg.Resolve("fake_echo")
	if !ok || server != "fake" || tool != "echo" {
		t.Fatalf("Resolve 失败: server=%q tool=%q ok=%v", server, tool, ok)
	}
	if _, _, ok := reg.Resolve("fake_add"); !ok {
		t.Fatal("fake_add 应可解析")
	}
	if _, _, ok := reg.Resolve("read"); ok {
		t.Fatal("内置工具名不应被 MCP 解析")
	}

	defs := reg.ToolDefinitions(context.Background())
	names := map[string]bool{}
	for _, d := range defs {
		fn, _ := d["function"].(map[string]any)
		name, _ := fn["name"].(string)
		names[name] = true
		if name == "fake_echo" {
			params, _ := fn["parameters"].(map[string]any)
			if params["type"] != "object" {
				t.Fatalf("inputSchema 未正确映射为 parameters: %v", params)
			}
		}
	}
	if !names["fake_echo"] || !names["fake_add"] {
		t.Fatalf("工具定义缺失: %v", names)
	}
}

func TestMCPDisabledServerSkipped(t *testing.T) {
	reg := newTestRegistry(t, false)
	if _, _, ok := reg.Resolve("fake_echo"); ok {
		t.Fatal("禁用的服务器不应暴露工具")
	}
	if got := reg.ToolDefinitions(context.Background()); len(got) != 0 {
		t.Fatalf("禁用时不应有工具定义，得到 %d 个", len(got))
	}
}

func TestMCPConfigChangeTriggersResync(t *testing.T) {
	reg := newTestRegistry(t, true)
	if _, _, ok := reg.Resolve("fake_echo"); !ok {
		t.Fatal("初始应同步成功")
	}
	// 同名覆盖 + 新增一个禁用项：应重新同步，且工具集不变（仍只有 fake）。
	cfgs := reg.Configs()
	cfgs = append(cfgs, MCPServerConfig{Name: "ghost", Command: "nope", Enabled: false})
	if !reg.SetConfigs(cfgs) {
		t.Fatal("SetConfigs 应报告变化")
	}
	reg.Sync(withTimeout(t, 10*time.Second))
	if _, _, ok := reg.Resolve("fake_echo"); !ok {
		t.Fatal("重新同步后 fake_echo 应仍可用")
	}
	// 未变化的配置不应再次触发同步。
	if reg.SetConfigs(reg.Configs()) {
		t.Fatal("未变化的配置不应报告变化")
	}
}

// ── ───────── 调用路径 ── ─────────

func TestMCPToolCallEcho(t *testing.T) {
	reg := newTestRegistry(t, true)
	out, err := reg.Call(context.Background(), "fake", "echo", map[string]any{"message": "hello mcp"})
	if err != nil {
		t.Fatalf("Call 失败: %v", err)
	}
	if out != "hello mcp" {
		t.Fatalf("echo 返回不符: %q", out)
	}
}

func TestMCPToolCallIsErrorNotTransportError(t *testing.T) {
	reg := newTestRegistry(t, true)
	out, err := reg.Call(context.Background(), "fake", "boom", nil)
	if err != nil {
		t.Fatalf("isError 不应作为 Go error 传播: %v", err)
	}
	if !strings.Contains(out, "boom failed") {
		t.Fatalf("isError 内容应返回给模型: %q", out)
	}
}

func TestMCPToolCallUnknownTool(t *testing.T) {
	reg := newTestRegistry(t, true)
	if _, err := reg.Call(context.Background(), "fake", "nope", nil); err == nil {
		t.Fatal("未知工具应返回 JSON-RPC 错误")
	}
}

func TestMCPToolCallUnknownServer(t *testing.T) {
	reg := newTestRegistry(t, true)
	if _, err := reg.Call(context.Background(), "missing", "echo", nil); err == nil {
		t.Fatal("未知服务器应返回错误")
	}
}

func TestMCPToolCallContextCanceled(t *testing.T) {
	reg := newTestRegistry(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := reg.Call(ctx, "fake", "echo", map[string]any{"message": "x"}); err == nil {
		t.Fatal("已取消的 context 应返回错误")
	}
}

func TestMCPToolCallTimeout(t *testing.T) {
	reg := newTestRegistry(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := reg.Call(ctx, "fake", "sleep", map[string]any{"ms": 3000}); err == nil {
		t.Fatal("超时应返回错误")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("超时未及时生效")
	}
}

func TestMCPStartFailure(t *testing.T) {
	reg := NewMCPRegistry([]MCPServerConfig{{
		Name:    "dead",
		Command: "definitely-not-a-real-mcp-cmd",
		Enabled: true,
	}})
	reg.Sync(withTimeout(t, 10*time.Second))
	if _, _, ok := reg.Resolve("dead_echo"); ok {
		t.Fatal("启动失败的服务器不应有工具")
	}
	reg.Shutdown()
}

func TestMCPShutdownIsIdempotent(t *testing.T) {
	reg := newTestRegistry(t, true)
	if _, _, ok := reg.Resolve("fake_echo"); !ok {
		t.Fatal("同步应成功")
	}
	reg.Shutdown()
	reg.Shutdown() // 二次关闭不应 panic
	if _, _, ok := reg.Resolve("fake_echo"); ok {
		t.Fatal("关闭后不应再暴露工具")
	}
}

func TestMCPToolsFlatInfo(t *testing.T) {
	reg := newTestRegistry(t, true)
	tools := reg.Tools()
	if len(tools) != 2 {
		t.Fatalf("期望 2 个工具信息，得到 %d", len(tools))
	}
	if tools[0].Server != "fake" {
		t.Fatalf("工具信息应带服务器名: %+v", tools[0])
	}
}

// ── ───────── 确认门禁集成（P3） ── ─────────

func TestExecMCPConfirmDenied(t *testing.T) {
	var called bool
	fake := &fakeMCPSource{callFn: func(context.Context, string, string, map[string]any) (string, error) {
		called = true
		return "should not happen", nil
	}}

	content, err := execMCP(context.Background(),
		ToolCall{Name: "fake_echo", Arguments: map[string]any{"message": "x"}},
		func(_, _ string) bool { return false }, fake, "fake", "echo")
	if err != nil {
		t.Fatalf("拒绝不应报错: %v", err)
	}
	if called {
		t.Fatal("被拒绝时不应调用 MCP 服务器")
	}
	if !strings.Contains(content, "被用户拒绝") {
		t.Fatalf("拒绝应返回说明给模型: %q", content)
	}
}

func TestMCPToolExecuteThroughExecuteToolCtx(t *testing.T) {
	fake := &fakeMCPSource{callFn: func(_ context.Context, server, tool string, args map[string]any) (string, error) {
		return fmt.Sprintf("%s/%s:%v", server, tool, args["message"]), nil
	}}
	SetMCPSource(fake)
	t.Cleanup(func() { SetMCPSource(nil) })

	got, err := executeToolCtx(context.Background(),
		ToolCall{Name: "fake_echo", Arguments: map[string]any{"message": "hi"}},
		func(context.Context, string, string) bool { return true }, "", nil, withMCPSource(fake))
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if got != "fake/echo:hi" {
		t.Fatalf("限定名未正确路由: %q", got)
	}
}

func TestMCPToolExecuteUnknownFallsThrough(t *testing.T) {
	SetMCPSource(NewMCPRegistry(nil))
	t.Cleanup(func() { SetMCPSource(nil) })
	// 内置工具名在空 registry 下不会被 MCP 拦截。
	if _, _, ok := GetMCPSource().Resolve("read"); ok {
		t.Fatal("空 registry 不应拦截内置工具")
	}
}

func TestMCPNormalizeActionAndResource(t *testing.T) {
	if got := normalizeAction(ActionMCP); got != ActionMCP {
		t.Fatalf("normalizeAction 应保留 mcp: %q", got)
	}
	if got := normalizeResource(ActionMCP, " server_tool "); got != "server_tool" {
		t.Fatalf("mcp resource 应原样（去空白）: %q", got)
	}
}

// ── ───────── 配置规范化 ── ─────────

func TestSanitizeMCPServers(t *testing.T) {
	in := []MCPServerConfig{
		{Name: "a", Command: "cmd-a", Enabled: true},
		{Name: "  ", Command: "cmd-empty"},            // 空名丢弃
		{Name: "b", Command: "   "},                   // 空命令丢弃
		{Name: "a", Command: "cmd-a2", Enabled: true}, // 同名覆盖
		{Name: "bad name", Command: "cmd"},            // 含空白名丢弃
		{Name: "c", Command: "cmd-c", Args: []string{" --x", ""}},
	}
	got := sanitizeMCPServers(in)
	if len(got) != 2 {
		t.Fatalf("期望 2 个（a 覆盖、c），得到 %d: %+v", len(got), got)
	}
	if got[0].Name != "a" || got[0].Command != "cmd-a2" {
		t.Fatalf("同名后写未生效: %+v", got[0])
	}
	if len(got[1].Args) != 1 || got[1].Args[0] != "--x" {
		t.Fatalf("Args 未规范化: %+v", got[1].Args)
	}
	if sanitizeMCPServers(nil) != nil {
		t.Fatal("空输入应返回 nil")
	}
}

func TestSettingsMCPServersSanitizedInSave(t *testing.T) {
	// 直接验证保存路径使用的规范化（SaveSettings 内部调用 sanitizeMCPServers）。
	got := sanitizeMCPServers([]MCPServerConfig{
		{Name: "local", Command: "npx", Args: []string{"-y", "server"}, Enabled: true},
		{Name: "bad", Command: ""},
	})
	if len(got) != 1 || got[0].Name != "local" {
		t.Fatalf("MCP 配置未规范化: %+v", got)
	}
}

// TestMCPNegotiatedProtocolVersion 验证 MCP initialize 握手：
// 服务端返回受支持的版本（含回退版本）时协商成功并记录；返回未知/空版本时
// 明确拒绝、不进入就绪态（NACK，不让后续 tools/list/call 挂住）。
func TestMCPNegotiatedProtocolVersion(t *testing.T) {
	run := func(version string) (*mcpServer, error) {
		exe, args, env := fakeMCPBinary(t)
		env = append(env, fakeMCPVersionEnv+"="+version)
		s := newMCPServer(MCPServerConfig{Name: "fake", Command: exe, Args: args, Env: env, Enabled: true})
		err := s.start(withTimeout(t, 20*time.Second))
		return s, err
	}

	// 受支持版本（含服务端回退到旧版本）
	for _, version := range []string{"2024-11-05", "2025-06-18"} {
		s, err := run(version)
		if err != nil {
			t.Fatalf("版本 %q 应协商成功: %v", version, err)
		}
		s.mu.Lock()
		got := s.negotiatedVersion
		s.mu.Unlock()
		if got != version {
			t.Fatalf("协商版本 = %q, want %q", got, version)
		}
		s.shutdown()
	}

	// 不支持的空串/未知版本：NACK
	for _, version := range []string{"blank", "1999-01-01"} {
		s, err := run(version)
		if err == nil {
			s.shutdown()
			t.Fatalf("版本 %q 应被拒绝", version)
		}
		if s.ready() {
			t.Fatalf("版本 %q 被拒后不应进入就绪态", version)
		}
	}
}

// ── ───────── 假 MCP 源（门禁测试用） ── ─────────

type fakeMCPSource struct {
	callFn func(context.Context, string, string, map[string]any) (string, error)
}

func (f *fakeMCPSource) Resolve(name string) (string, string, bool) {
	switch name {
	case "fake_echo", "fake_add":
		i := strings.LastIndex(name, "_")
		if i < 0 {
			return "", "", false
		}
		return "fake", name[i+1:], true
	default:
		return "", "", false
	}
}

func (f *fakeMCPSource) Call(ctx context.Context, server, tool string, args map[string]any) (string, error) {
	if f.callFn != nil {
		return f.callFn(ctx, server, tool, args)
	}
	return "ok", nil
}
