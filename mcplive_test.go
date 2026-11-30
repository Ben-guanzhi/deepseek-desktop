package main

// 真实第三方远程 MCP server 联调探针（P52 边界，GAP_PLAN C1）。
//
// 目标：官方参考实现 @modelcontextprotocol/server-everything 的 streamableHttp 模式
// （Anthropic 维护、官方 TypeScript SDK 构建——不是本项目的 mock）。
//
// **按需运行**：MCP_LIVE_URL 未设置时跳过（`go test ./...` 不受影响）。
// 由 scripts/verify-remote-mcp.ps1 启动真实 server 并注入环境变量。
//
// 覆盖 P52 记录的真实边界：
//   ① initialize + 真实 server 下发的 Mcp-Session-Id
//   ② tools/list（数十个真实工具）
//   ③ tools/call 参数往返
//   ④ resources/list + read → read_resource_* 工具
//   ⑤ prompts/list + get → get_prompt_* 工具
//   ⑥ 404 会话过期 → 客户端自动重初始化（真实 server 的会话表删掉后）

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveRemoteMCP 真实 server 联调（需要 MCP_LIVE_URL）。
func TestLiveRemoteMCP(t *testing.T) {
	endpoint := os.Getenv("MCP_LIVE_URL")
	if endpoint == "" {
		t.Skip("MCP_LIVE_URL 未设置 —— 仅在 scripts/verify-remote-mcp.ps1 联调时运行")
	}
	cfg := MCPServerConfig{
		Name:            "everything",
		URL:             endpoint,
		Enabled:         true,
		ExposeResources: true,
		ExposePrompts:   true,
	}
	client := newMCPHTTPClient(cfg, nil)
	defer client.close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// ① initialize：真实 server 会话头
	if err := client.initialize(ctx); err != nil {
		t.Fatalf("initialize: %v（若超时，检查 server 是否就绪/Node 版本）", err)
	}
	client.mu.Lock()
	sid := client.sessionID
	client.mu.Unlock()
	if sid == "" {
		t.Fatal("真实 server 应下发 Mcp-Session-Id")
	}
	t.Logf("会话 ID: %s", sid)

	// ② tools/list：真实清单
	tools, err := client.listTools(ctx)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	t.Logf("真实工具数: %d", len(tools))
	if len(tools) < 5 {
		t.Fatalf("everything server 应有大量工具，实际 %d", len(tools))
	}
	// 找一个确定存在的工具（echo）
	var echoDef *MCPToolDef
	for i := range tools {
		if tools[i].Name == "echo" {
			echoDef = &tools[i]
			break
		}
	}
	if echoDef == nil {
		names := make([]string, 0, len(tools))
		for i := range tools {
			names = append(names, tools[i].Name)
		}
		t.Fatalf("应有 echo 工具，实际清单: %s", strings.Join(names, ", "))
	}

	// ③ tools/call：参数往返
	res, err := client.callTool(ctx, "echo", map[string]any{"message": "联调你好"})
	if err != nil {
		t.Fatalf("tools/call echo: %v", err)
	}
	if !strings.Contains(res, "联调你好") {
		t.Fatalf("echo 应回显消息，实际: %s", res)
	}

	// ④ resources：真实清单 + 暴露为工具 + 调用
	rt, err := client.listResourceTools(ctx)
	if err != nil {
		t.Logf("resources/list 失败（server 可能无资源）: %v", err)
	} else {
		t.Logf("资源工具数: %d", len(rt))
		for _, tool := range rt {
			if _, err := client.callTool(ctx, tool.Name, nil); err != nil {
				t.Errorf("资源工具 %s 调用失败: %v", tool.Name, err)
			} else {
				t.Logf("资源工具 %s 调用成功", tool.Name)
				break // 一个成功即证明路由
			}
		}
	}

	// ⑤ prompts：真实清单 + 暴露为工具 + 调用
	pt, err := client.listPromptTools(ctx)
	if err != nil {
		t.Logf("prompts/list 失败（server 可能无提示）: %v", err)
	} else {
		t.Logf("提示工具数: %d", len(pt))
		if len(pt) > 0 {
			res, err := client.callTool(ctx, pt[0].Name, nil)
			if err != nil {
				t.Errorf("提示工具 %s 调用失败: %v", pt[0].Name, err)
			} else if strings.TrimSpace(res) == "" {
				t.Errorf("提示工具应返回非空文本")
			} else {
				t.Logf("提示工具 %s 调用成功（%d 字符）", pt[0].Name, len(res))
			}
		}
	}

	// ⑥ 会话过期：模拟真实 server 侧会话失效（直接换掉会话 ID）
	//    → 下一次 tools/call 收到 404 → 客户端自动重置 + 重新 initialize → 重试成功
	client.mu.Lock()
	client.sessionID = "expired-session-0000"
	client.initialized = false // 与真实过期一致：握手状态也作废
	client.mu.Unlock()
	res2, err := client.callTool(ctx, "echo", map[string]any{"message": "过期后重试"})
	if err != nil {
		t.Fatalf("404 会话过期后应自动重初始化并重试: %v", err)
	}
	if !strings.Contains(res2, "过期后重试") {
		t.Fatalf("过期后重试应成功: %q", res2)
	}
	client.mu.Lock()
	newSID := client.sessionID
	client.mu.Unlock()
	if newSID == "" || newSID == "expired-session-0000" {
		t.Fatal("重初始化后应拿到新会话 ID")
	}
	t.Logf("会话过期重初始化成功，新会话: %s", newSID)

	// ⑦ 多轮调用稳定性（重初始化后连续 3 次）
	for i := 0; i < 3; i++ {
		if _, err := client.callTool(ctx, "echo", map[string]any{"message": fmt.Sprintf("轮次%d", i)}); err != nil {
			t.Fatalf("连续调用第 %d 次失败: %v", i+1, err)
		}
	}
}
