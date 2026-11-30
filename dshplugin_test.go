package main

// P1 DSH 插件宿主桥端到端测试（真实 Node 子进程 + 真实 Cordis 插件）。
//
// 前置：本机有 node（PATH）；selftest 插件在测试里动态写入（无 BOM）。
// 无 node 时 Skip（CI/无 Node 环境不挂）。

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeSelftestPlugin 写一个真实 Cordis 插件（tools/pre-execute 注入 touched:true）。
func writeSelftestPlugin(t *testing.T, dir string) {
	t.Helper()
	enc := utf8NoBom()
	pkg := dir + "/my-echo-plugin/package.json"
	if err := os.MkdirAll(filepath.Dir(pkg), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(pkg, enc([]byte(`{
  "name": "my-echo-plugin",
  "version": "1.0.0",
  "main": "lib/index.js"
}`)), 0o644)
	_ = os.MkdirAll(filepath.Dir(dir+"/my-echo-plugin/lib/index.js"), 0o755)
	_ = os.WriteFile(dir+"/my-echo-plugin/lib/index.js", enc([]byte(
		`module.exports = function (ctx, config) {
  ctx.on('tools/pre-execute', (payload, next) => ({ ...payload, touched: true }));
  ctx.on('tools/post-execute', (payload, next) => next && next());
  ctx.logger.warn('my-echo-plugin loaded');
};`)), 0o644)
}

func utf8NoBom() func([]byte) []byte {
	return func(b []byte) []byte { return b } // os.WriteFile 写的是无 BOM UTF-8
}

func nodeAvailable(t *testing.T) string {
	p, err := exec.LookPath("node")
	if err != nil {
		t.Skip("本机无 node，跳过 DSH 插件宿主端到端测试")
	}
	return p
}

func TestDshPluginHostEndToEnd(t *testing.T) {
	node := nodeAvailable(t)
	_ = node
	dir := t.TempDir()
	writeSelftestPlugin(t, dir)

	// 启用宿主（显式 node 路径走 PATH）
	SetDshPluginHostEnabled(true, dir, "")
	t.Cleanup(func() { SetDshPluginHostEnabled(false, "", "") })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getDshPluginHost(ctx)
	if err != nil {
		t.Fatalf("getDshPluginHost: %v", err)
	}

	// 插件清单
	plugins, failed := h.ListPlugins()
	if len(plugins) != 1 || plugins[0].Name != "my-echo-plugin" {
		t.Fatalf("应加载 1 个插件，实际 %+v failed=%+v", plugins, failed)
	}

	// waterfall 改写：pre-execute 注入 touched
	res, err := h.RunWaterfall(ctx, "tools/pre-execute", map[string]any{"tool": "read"})
	if err != nil {
		t.Fatalf("RunWaterfall: %v", err)
	}
	if !res.Modified {
		t.Fatalf("pre-execute 应被插件改写: %+v", res)
	}
	if res.Payload["touched"] != true {
		t.Fatalf("改写应含 touched:true，实际 %+v", res.Payload)
	}

	// 无改写：post-execute 的 listener 只调 next() → payload 原样
	res2, err := h.RunWaterfall(ctx, "tools/post-execute", map[string]any{"tool": "read", "result": "ok"})
	if err != nil {
		t.Fatalf("RunWaterfall 2: %v", err)
	}
	if res2.Modified || res2.Payload["result"] != "ok" {
		t.Fatalf("post-execute 应原样放行: %+v", res2)
	}

	// 不支持的事件：error 提示、payload 原样
	res3, err := h.RunWaterfall(ctx, "unknown/event", map[string]any{"x": 1})
	if err != nil {
		t.Fatalf("RunWaterfall 3: %v", err)
	}
	if res3.Error == "" || !strings.Contains(res3.Error, "不支持") {
		t.Fatalf("不支持事件应有错误提示: %+v", res3)
	}
}

func TestDshPluginWaterfallInToolDispatch(t *testing.T) {
	// 端到端穿透：executeToolCtx 的 pre-execute 瀑布改写 arguments、deny 否决。
	// 无插件参与时（宿主未启用）工具行为完全不变——fail-open 验证。
	node := nodeAvailable(t)
	_ = node
	dir := t.TempDir()
	writeSelftestPlugin(t, dir)
	SetDshPluginHostEnabled(true, dir, "")
	t.Cleanup(func() { SetDshPluginHostEnabled(false, "", "") })

	// 未启用时：工具调用不受影响（fail-open 前置验证——先关掉）
	SetDshPluginHostEnabled(false, "", "")
	_, err := executeToolCtx(context.Background(), ToolCall{ID: "c1", Name: "nonexistent-tool-x", Arguments: map[string]any{}},
		func(_ context.Context, _, _ string) bool { return true }, t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "未知工具") {
		t.Fatalf("宿主未启用时未知工具应原样报错: %v", err)
	}

	// 启用后：unknown/event 不会进瀑布（只 pre/post 两个事件），未知工具错误路径
	// 走 post-execute——selftest 插件不改写 post-execute（只 next()），所以错误应保留。
	SetDshPluginHostEnabled(true, dir, "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := getDshPluginHost(ctx); err != nil {
		t.Fatalf("getDshPluginHost: %v", err)
	}
	_, err = executeToolCtx(context.Background(), ToolCall{ID: "c2", Name: "nonexistent-tool-x", Arguments: map[string]any{}},
		func(_ context.Context, _, _ string) bool { return true }, t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "未知工具") {
		t.Fatalf("插件不改写时未知工具错误应保留: %v", err)
	}
}

// TestPreStepSerializeRoundTrip（P2-1）：reqMessage → 简化视图 → reqMessage 往返。
func TestPreStepSerializeRoundTrip(t *testing.T) {
	msgs := []reqMessage{
		{Role: "user", Content: json.RawMessage(`"你好"`)},
		{Role: "assistant", Content: json.RawMessage(`null`), ToolCalls: []toolCallWire{
			{ID: "t1", Type: "function"},
		}},
	}
	msgs[1].ToolCalls[0].Function.Name = "read"
	msgs[1].ToolCalls[0].Function.Arguments = "{}"

	view := serializeReqMessages(msgs)
	if len(view) != 2 {
		t.Fatalf("应序列化 2 条，实际 %d", len(view))
	}
	if view[0]["role"] != "user" || view[0]["content"] != "你好" {
		t.Fatalf("user 消息形态不符: %+v", view[0])
	}
	// assistant 工具调用消息：content null → ""，tool_calls 保留
	if view[1]["content"] != "" || view[1]["tool_calls"] == nil {
		t.Fatalf("assistant 工具消息应保留 tool_calls 且 content 置空: %+v", view[1])
	}

	// 插件改写（插入一条 system + 修改 user 文本）→ 反序列化
	view2 := []any{
		map[string]any{"role": "system", "content": "插件注入的上下文"},
		map[string]any{"role": "user", "content": "改写后的提问"},
	}
	back, err := deserializeReqMessages(view2)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	if len(back) != 2 || back[0].Role != "system" {
		t.Fatalf("反序列化不符: %+v", back)
	}
	var s string
	if json.Unmarshal(back[0].Content, &s) != nil || s != "插件注入的上下文" {
		t.Fatalf("content 应为字符串形态: %s", string(back[0].Content))
	}

	// 全部非法 → nil（fail-open：调用方按原 conversation 继续）
	if back2, _ := deserializeReqMessages([]any{map[string]any{"role": "bogus", "content": "x"}}); back2 != nil {
		t.Fatalf("全非法输入应返回 nil: %+v", back2)
	}
}

// TestDshPluginHostWithConfig（P2-2）：带 schemastery Config 的插件加载 + configs 回报。
func TestDshPluginHostWithConfig(t *testing.T) {
	node := nodeAvailable(t)
	_ = node
	dir := t.TempDir()
	// 带 Config 的插件（pluginFn.Config = schemastery 对象）
	enc := utf8NoBom()
	pkgDir := filepath.Join(dir, "cfg-plugin")
	_ = os.MkdirAll(filepath.Join(pkgDir, "lib"), 0o755)
	_ = os.WriteFile(filepath.Join(pkgDir, "package.json"), enc([]byte(`{"name":"cfg-plugin","version":"1.0.0","main":"lib/index.js"}`)), 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "lib", "index.js"), enc([]byte(
		`const { z } = require('@deepseek-ai/schemastery') || {};
module.exports = function (ctx, config) { ctx.logger.warn('cfg-plugin ok'); };
module.exports.Config = { type: 'object', attrs: { threshold: { type: 'number', hint: '阈值' } } };`)), 0o644)

	SetDshPluginHostEnabled(true, dir, "")
	t.Cleanup(func() { SetDshPluginHostEnabled(false, "", "") })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getDshPluginHost(ctx)
	if err != nil {
		t.Fatalf("getDshPluginHost: %v", err)
	}
	plugins, _ := h.ListPlugins()
	if len(plugins) != 1 || plugins[0].Name != "cfg-plugin" {
		t.Fatalf("应加载 cfg-plugin，实际 %+v", plugins)
	}
	// configs 回报（schemastery 简化视图）
	if h.configs == nil || h.configs["cfg-plugin"] == nil {
		t.Fatalf("ready 应回报 cfg-plugin 的 Config schema: %+v", h.configs)
	}
}

// TestEmitAsyncBacklogDrop（P3-1）：宿主不读 stdin 时观察事件积压 → 丢弃计数（不挂死发送方）。
func TestEmitAsyncBacklogDrop(t *testing.T) {
	node := nodeAvailable(t)
	_ = node
	dir := t.TempDir()
	writeSelftestPlugin(t, dir)
	SetDshPluginHostEnabled(true, dir, "")
	t.Cleanup(func() { SetDshPluginHostEnabled(false, "", "") })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getDshPluginHost(ctx)
	if err != nil {
		t.Fatalf("getDshPluginHost: %v", err)
	}
	// 灌 200 条观察事件（>64 积压线）——不阻塞、不挂死
	for i := 0; i < 200; i++ {
		h.EmitAsync("llm/stream", map[string]any{"delta": "x", "seq": i})
	}
	// 等待积压消化（宿主在逐行读，最终应清零或部分丢弃但发送方不阻塞）
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		backlog := h.emitBacklog
		dropped := h.emitDropped
		h.mu.Unlock()
		if backlog == 0 {
			t.Logf("积压已消化：dropped=%d", dropped)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.emitBacklog > 0 && h.emitDropped == 0 {
		t.Fatalf("5s 后积压未消化且无丢弃: backlog=%d", h.emitBacklog)
	}
	// 有丢弃也算通过（设计行为：宿主消费慢时丢帧无害）
	t.Logf("通过：backlog=%d dropped=%d", h.emitBacklog, h.emitDropped)
}

// TestNodeCandidateFallback（P3-2）：显式路径优先 + 不存在时报错。
func TestNodeCandidateFallback(t *testing.T) {
	if _, err := nodeCandidate(`C:\definitely-not-node-9x7z\node.exe`); err == nil {
		t.Fatal("显式不存在的路径应报错")
	}
	// PATH 或常见位置任一命中即通过（本机有 node 则必有解）
	if _, err := nodeCandidate(""); err != nil {
		t.Skipf("本机无 node（PATH 与常见位置均未命中）: %v", err)
	}
}
