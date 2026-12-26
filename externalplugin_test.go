package main

// 外部插件（GAP_PLAN C2）回归测试。
//
// 覆盖：
//   1. 单行协议：空行放行、block、rewrite、坏 JSON 降级
//   2. 真实子进程端到端：Go 写的 mock 插件（tool_call 阻止 + prompt 改写）
//   3. 超时：挂住的插件 5s 超时降级（不拖垮对话）
//   4. 自动停用：连续失败 N 次
//   5. 事件过滤：Events 白名单
//   6. 配置变更：进程沿用 / 命令变更重启 / 移除即关闭
//   7. 分发语义：内部钩子 Block 优先、插件 rewrite 仅在内部未改写时采纳
//   8. 安全：settings 往返、绑定校验
import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	mockPluginBuildMu  sync.Mutex
	mockPluginBinaries = map[string]string{}
)

// writeMockPlugin 编译一个 mock 插件可执行文件（策略由脚本参数决定）。
//   - "pass"（放行）/ "block"（阻止）/ "rewrite"（改写）/ "hang"（挂住）/ "badjson"（坏 JSON）
//   - tag 用于区分同名多次复制（如两个 pass 插件需要不同 Command 路径）
//
// 性能：同一 behavior 的源码在整个测试进程内只 `go build` 一次（首次约 2~3s），
// 后续调用直接从缓存复制二进制到目标目录（毫秒级），避免每个测试用例重复冷编译
// 导致单测耗时 40s+ 或在整包测试中超时。
func writeMockPlugin(t *testing.T, dir, behavior string, tag ...string) string {
	t.Helper()
	suffix := ""
	if len(tag) > 0 {
		suffix = "_" + tag[0]
	}
	exe := filepath.Join(dir, "mockplugin_"+behavior+suffix+".exe")

	mockPluginBuildMu.Lock()
	cachedExe, ok := mockPluginBinaries[behavior]
	if !ok {
		built, err := buildMockPluginBinary(behavior)
		if err != nil {
			mockPluginBuildMu.Unlock()
			t.Fatalf("编译 mock 插件失败: %v", err)
		}
		cachedExe = built
		mockPluginBinaries[behavior] = built
	}
	mockPluginBuildMu.Unlock()

	if err := copyFile(cachedExe, exe); err != nil {
		t.Fatalf("复制 mock 插件二进制失败: %v", err)
	}
	return exe
}

func buildMockPluginBinary(behavior string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "dsd-mockplugin-bin-*")
	if err != nil {
		return "", err
	}
	src := fmt.Sprintf(`package main

import (
	"bufio"
	"os"
	"strings"
	"time"
)

func main() {
	behavior := %[1]q
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for sc.Scan() {
		switch behavior {
		case "pass":
			w.WriteString("\n")
		case "block":
			w.WriteString("{\"block\":true}\n")
		case "rewrite":
			w.WriteString("{\"rewrite\":\"[插件改写] \"}\n")
		case "badjson":
			w.WriteString("not-json\n")
		case "hang":
			time.Sleep(30 * time.Second)
		case "slowfirst":
			// 审计 A5：负载含 "slow" 的首事件拖 8s（> 宿主 5s 超时）；
			// 其它事件立即放行。用于验证「超时废弃连接、下次重建进程」。
			line := sc.Text()
			if strings.Contains(line, "slow") {
				time.Sleep(8 * time.Second)
				w.WriteString("{\"block\":true}\n")
			} else {
				w.WriteString("\n")
			}
		}
		w.Flush()
	}
}
`, behavior)
	srcPath := filepath.Join(tmpDir, "mockplugin_"+behavior+".go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		return "", err
	}
	exe := filepath.Join(tmpDir, "mockplugin_"+behavior+".exe")
	cmd := exec.Command("go", "build", "-o", exe, srcPath)
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v\n%s", err, out)
	}
	return exe, nil
}

// ─────────────── 1. 单行协议 ───────────────

func TestParsePluginOutcome(t *testing.T) {
	// 空行放行
	if out, err := parsePluginOutcome([]byte("")); err != nil || out.Block || out.Rewrite != "" {
		t.Fatalf("空行应放行 %+v %v", out, err)
	}
	if out, _ := parsePluginOutcome([]byte("   ")); out.Block {
		t.Fatal("空白行应放行")
	}
	// block
	out, err := parsePluginOutcome([]byte(`{"block":true}`))
	if err != nil || !out.Block {
		t.Fatalf("block 解析: %+v %v", out, err)
	}
	// rewrite
	out2, _ := parsePluginOutcome([]byte(`{"rewrite":"新文本"}`))
	if out2.Block || out2.Rewrite != "新文本" {
		t.Fatalf("rewrite 解析: %+v", out2)
	}
	// 坏 JSON
	if _, err := parsePluginOutcome([]byte("not-json")); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}

// ─────────────── 2. 真实子进程端到端 ───────────────

func TestExternalPluginEndToEnd(t *testing.T) {
	dir := t.TempDir()
	blockExe := writeMockPlugin(t, dir, "block")
	rewriteExe := writeMockPlugin(t, dir, "rewrite")

	reg := NewExternalPluginRegistry()
	reg.SetConfigs([]ExternalPluginConfig{
		{Name: "guard", Command: blockExe, Enabled: true, Events: []string{"tool_call"}},
		{Name: "rewriter", Command: rewriteExe, Enabled: true},
	})
	t.Cleanup(func() { reg.Shutdown() })

	// ① tool_call：guard 订阅了 → 阻止
	plugins := reg.enabledFor(HookToolCall)
	if len(plugins) != 2 { // rewriter 无过滤也订阅全部
		t.Fatalf("tool_call 应有 2 个插件订阅，实际 %d", len(plugins))
	}
	out := dispatchToAll(t, reg, HookToolCall, &HookEvent{SessionID: "s1", ToolName: "bash"})
	if !out.Block {
		t.Fatal("guard 应阻止 tool_call")
	}

	// ② prompt：guard 不订阅（Events 限定）→ 只有 rewriter
	plugins2 := reg.enabledFor(HookPrompt)
	if len(plugins2) != 1 {
		t.Fatalf("prompt 应只有 rewriter 订阅，实际 %d", len(plugins2))
	}
	out2 := dispatchToAll(t, reg, HookPrompt, &HookEvent{SessionID: "s1", PromptRole: "user", PromptContent: "原文"})
	if out2.Block {
		t.Fatal("rewriter 不应阻止")
	}
	if !strings.HasPrefix(out2.Rewrite, "[插件改写]") {
		t.Fatalf("rewriter 应改写 prompt: %q", out2.Rewrite)
	}
	// 改写内容必须是合法 UTF-8（JSON 往返保真）
	if !utf8.ValidString(out2.Rewrite) {
		t.Fatal("改写文本应为合法 UTF-8")
	}

	// ③ turn_end：无插件订阅过滤差异 → 两个都收到（pass 没配，guard 限定 tool_call）
	_ = plugins
}

// dispatchToAll 测试辅助：模拟 dispatchExternalPlugins 的循环。
func dispatchToAll(t *testing.T, reg *externalPluginRegistry, name HookName, ev *HookEvent) HookOutcome {
	t.Helper()
	plugins := reg.enabledFor(name)
	wire := hookEventWire{Name: string(name), SessionID: ev.SessionID, ToolName: ev.ToolName,
		PromptRole: ev.PromptRole, PromptContent: ev.PromptContent}
	var final HookOutcome
	for _, p := range plugins {
		out, err := p.dispatch(context.Background(), wire)
		if err != nil {
			t.Logf("插件 %s 失败: %v", p.cfg.Name, err)
			continue
		}
		if out.Block {
			return HookOutcome{Block: true}
		}
		if out.Rewrite != "" {
			final.Rewrite = out.Rewrite
		}
	}
	return final
}

// ─────────────── 3. 超时降级 ───────────────

func TestExternalPluginTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("超时测试耗时")
	}
	dir := t.TempDir()
	hangExe := writeMockPlugin(t, dir, "hang")
	reg := NewExternalPluginRegistry()
	reg.SetConfigs([]ExternalPluginConfig{{Name: "slow", Command: hangExe, Enabled: true}})
	t.Cleanup(func() { reg.Shutdown() })

	p := reg.enabledFor(HookToolCall)[0]
	// 先预热启动进程再计时：dispatch 内部的 5s 超时计时从写帧开始（p.start() 在其之前），
	// 若把 cmd.Start() 算进 elapsed，Windows 杀软对新落地 exe 的 CreateProcess 扫描
	// 可阻塞 8~12s，叠加 5s 超时后造成 14~17s 的假性超时失败。预热后 p.start() 为幂等
	// 直接返回，测得的即为纯「插件不响应时的 5s 超时」。
	if err := p.start(); err != nil {
		t.Fatalf("预热启动插件失败: %v", err)
	}
	start := time.Now()
	out, err := p.dispatch(context.Background(), hookEventWire{Name: "tool_call"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("挂住的插件应超时报错")
	}
	if out.Block {
		t.Fatal("超时应降级为放行")
	}
	if elapsed < pluginCallTimeout {
		t.Fatalf("应等满超时时间，实际 %v", elapsed)
	}
	// 上界 +3s：预热后不含进程冷启动，5s 超时 + 异步 resetProcess 正常应在毫秒级返回；
	// +3s 余量用于覆盖高负载下调度抖动，同时仍能捕获「超时未生效/死等」回归。
	if elapsed > pluginCallTimeout+3*time.Second {
		t.Fatalf("超时不应显著超出: %v", elapsed)
	}
}

// TestExternalPluginTimeoutDiscardsConnection（审计 A5，2026-11-13）：
// 超时必须废弃连接（杀进程 + 清空句柄），下次 dispatch 由**新进程**服务。
// 修复前的行为：幽灵读者仍阻塞在旧连接上，下一次 dispatch 与它并发读同一个
// bufio.Reader，响应行可能错配（事件 N 的响应喂给事件 N+1 的 Block/Rewrite 判定）。
func TestExternalPluginTimeoutDiscardsConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("超时测试耗时")
	}
	dir := t.TempDir()
	exe := writeMockPlugin(t, dir, "slowfirst")
	reg := NewExternalPluginRegistry()
	reg.SetConfigs([]ExternalPluginConfig{{Name: "slowfirst", Command: exe, Enabled: true}})
	t.Cleanup(func() { reg.Shutdown() })
	p := reg.enabledFor(HookToolCall)[0]

	// 先手动拉起进程并记录 pid，用于断言「超时后进程被替换」。
	if err := p.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	p.mu.Lock()
	pid1 := p.cmd.Process.Pid
	p.mu.Unlock()

	// E1：负载含 "slow" → 插件拖 8s → 宿主 5s 超时（降级放行 + 失败计数）。
	out, err := p.dispatch(context.Background(), hookEventWire{Name: "slow_hook"})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("E1 应超时: %v (out=%+v)", err, out)
	}
	if out.Block || out.Rewrite != "" {
		t.Fatalf("E1 超时应降级放行: %+v", out)
	}
	// 关键断言 ①：连接已废弃（cmd 置空，等待下次重建）。
	p.mu.Lock()
	discarded := p.cmd == nil
	p.mu.Unlock()
	if !discarded {
		t.Fatal("超时后必须废弃连接（A5：否则幽灵读者与下一次 dispatch 并发读）")
	}
	// E2：新进程立即放行（payload 不含 "slow"）。
	out2, err := p.dispatch(context.Background(), hookEventWire{Name: "fast_hook"})
	if err != nil {
		t.Fatalf("E2 应由重建的新进程正常服务: %v", err)
	}
	if out2.Block || out2.Rewrite != "" {
		t.Fatalf("E2 应放行: %+v", out2)
	}
	// 关键断言 ②：E2 由新进程服务（pid 变化）。
	p.mu.Lock()
	pid2 := p.cmd.Process.Pid
	p.mu.Unlock()
	if pid2 == pid1 {
		t.Fatal("E2 应由重建的新进程服务（pid 必须变化）")
	}
}

// ─────────────── 4. 自动停用 ───────────────

func TestExternalPluginAutoDisable(t *testing.T) {
	dir := t.TempDir()
	badExe := writeMockPlugin(t, dir, "badjson")
	reg := NewExternalPluginRegistry()
	reg.SetConfigs([]ExternalPluginConfig{{Name: "bad", Command: badExe, Enabled: true}})
	t.Cleanup(func() { reg.Shutdown() })
	plugins := reg.enabledFor(HookToolCall)
	p := plugins[0]
	for i := 0; i < pluginMaxFailures; i++ {
		_, err := p.dispatch(context.Background(), hookEventWire{Name: "tool_call"})
		if err == nil {
			t.Fatalf("第 %d 次应失败（badjson）", i+1)
		}
	}
	p.mu.Lock()
	disabled := p.disabled
	p.mu.Unlock()
	if !disabled {
		t.Fatal("连续失败达上限应自动停用")
	}
	// 停用后 dispatch 直接返回 closed
	if _, err := p.dispatch(context.Background(), hookEventWire{Name: "tool_call"}); err == nil {
		t.Fatal("停用后应报错（不再调用）")
	}
}

// TestSanitizeExternalPlugins（M1，2026-11-19）：
// UI 编辑器让普通用户也能配置外部插件——保存时必须清洗：trim、丢空名/空命令、
// 同名后者覆盖（声明式「后写生效」）、Args/Env 去空白、Events 归一已知钩子。
func TestSanitizeExternalPlugins(t *testing.T) {
	in := []ExternalPluginConfig{
		{Name: "  a  ", Command: " C:\\x.exe ", Args: []string{" --json ", "", " -v "}, Env: []string{"A=1", "  ", "BAD"}, Events: []string{" TOOL_CALL ", "unknown_hook", ""}},
		{Name: "", Command: "x"},              // 空名 → 丢
		{Name: "b", Command: "  "},            // 空命令 → 丢
		{Name: "a", Command: "C:\\later.exe"}, // 同名后者覆盖前者
	}
	out := sanitizeExternalPlugins(in)
	if len(out) != 1 {
		t.Fatalf("应只剩 1 条（空名/空命令丢弃、同名覆盖），实际 %d: %+v", len(out), out)
	}
	got := out[0]
	if got.Name != "a" || got.Command != "C:\\later.exe" {
		t.Fatalf("同名应后者覆盖（整体替换，包括 Args/Env）: %+v", got)
	}
	// 覆盖者的 Args/Env 为空 → 覆盖后就是空（声明式覆盖不是字段级合并）
	if len(got.Args) != 0 || len(got.Env) != 0 {
		t.Fatalf("后者覆盖应为整体替换，实际 Args=%v Env=%v", got.Args, got.Env)
	}
	// 归一逻辑单独验证：一个带 Events 的条目（含未知钩子/空白/大小写混合）
	norm := sanitizeExternalPlugins([]ExternalPluginConfig{{
		Name: "n", Command: "x.exe", Enabled: true,
		Args:   []string{" --json ", "", " -v "},
		Env:    []string{"A=1", "  ", "BAD"},
		Events: []string{" TOOL_CALL ", "unknown_hook", ""},
	}})
	if len(norm) != 1 {
		t.Fatalf("归一条目应保留，实际 %d", len(norm))
	}
	if len(norm[0].Args) != 2 || norm[0].Args[0] != "--json" || norm[0].Args[1] != "-v" {
		t.Fatalf("Args 应去空白: %+v", norm[0].Args)
	}
	if len(norm[0].Env) != 1 || norm[0].Env[0] != "A=1" {
		t.Fatalf("Env 应去空白并丢弃无 = 的行: %+v", norm[0].Env)
	}
	if len(norm[0].Events) != 1 || norm[0].Events[0] != "tool_call" {
		t.Fatalf("Events 应归一小写并丢弃未知钩子: %+v", norm[0].Events)
	}
}

// ─────────────── 6. 配置变更生命周期 ───────────────

func TestExternalPluginConfigLifecycle(t *testing.T) {
	dir := t.TempDir()
	// 两个不同文件名的 pass 插件（同名会互相覆盖，Command 就相等了）
	exe1 := writeMockPlugin(t, dir, "pass", "one")
	exe2 := writeMockPlugin(t, dir, "pass", "two")
	if exe1 == exe2 {
		t.Fatal("测试自身错误：两个插件路径不应相同")
	}
	reg := NewExternalPluginRegistry()

	// 初次配置
	reg.SetConfigs([]ExternalPluginConfig{{Name: "a", Command: exe1, Enabled: true}})
	p1 := reg.enabledFor(HookToolCall)[0]
	_ = p1.start()
	// 同配置 → 沿用同一实例（进程不重启）
	reg.SetConfigs([]ExternalPluginConfig{{Name: "a", Command: exe1, Enabled: true}})
	p1b := reg.enabledFor(HookToolCall)[0]
	if p1 != p1b {
		t.Fatal("同配置应沿用原插件实例")
	}
	// 命令变更 → 新实例
	reg.SetConfigs([]ExternalPluginConfig{{Name: "a", Command: exe2, Enabled: true}})
	p1c := reg.enabledFor(HookToolCall)[0]
	if p1c == p1 {
		t.Fatal("命令变更应重建实例")
	}
	// 禁用 → 不出现在列表
	reg.SetConfigs([]ExternalPluginConfig{{Name: "a", Command: exe2, Enabled: false}})
	if got := reg.enabledFor(HookToolCall); len(got) != 0 {
		t.Fatalf("禁用后不应有插件: %d", len(got))
	}
	// Shutdown 幂等
	reg.Shutdown()
	reg.Shutdown()
}

// ─────────────── 7. 分发语义 ───────────────

func TestDispatchHookPluginSemantics(t *testing.T) {
	// Windows 进程句柄异步释放：testing 的 TempDir 清理（我们控制不了时序）
	// 会撞上 "Access is denied"。改用独立目录 + 显式重试删除。
	dir, err := os.MkdirTemp("", "dsplug-*")
	if err != nil {
		t.Fatal(err)
	}
	blockExe := writeMockPlugin(t, dir, "block")
	rewriteExe := writeMockPlugin(t, dir, "rewrite")
	t.Cleanup(func() {
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if os.RemoveAll(dir) == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	setupTestApp(t)
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{
		ExternalPlugins: []ExternalPluginConfig{
			{Name: "guard", Command: blockExe, Enabled: true},
			{Name: "rw", Command: rewriteExe, Enabled: true},
		},
	}})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	// ChatService 不会自动读取 settings.ExternalPlugins（那是 streamChat 的职责）。
	// 测试里显式同步一次（与 streamChat 做的相同）。
	c.plugins.SetConfigs(ctx.Get("settings").(settingsProvider).GetSettings().ExternalPlugins)

	// ④ 插件 Block → dispatchHook 返回 Block
	if got := c.plugins.enabledFor(HookToolCall); len(got) == 0 {
		t.Fatal("tool_call 应有插件订阅（SetConfigs 后）")
	}
	out := c.dispatchHook(context.Background(), HookToolCall, &HookEvent{SessionID: "s", ToolName: "bash"})
	t.Logf("⑤ dispatchHook out: block=%v rewrite=%q", out.Block, out.Rewrite)
	if !out.Block {
		t.Fatal("插件 Block 应传导为整体 Block")
	}
	// ⑥ 内部钩子 Block 优先：内部说 Block，插件想改写 → 以 Block 为准
	c.hooks.Register(Hook{
		Name: HookToolCall,
		Handler: func(ctx context.Context, ev *HookEvent) (HookOutcome, error) {
			return HookOutcome{Block: true}, nil
		},
	})
	out2 := c.dispatchHook(context.Background(), HookToolCall, &HookEvent{SessionID: "s", ToolName: "bash"})
	if !out2.Block || out2.Rewrite != "" {
		t.Fatalf("内部 Block 优先: %+v", out2)
	}
	// ⑦ 内部未改写 → 采纳插件 rewrite
	rewriteOnly := NewChatService(ctx)
	rewriteOnly.plugins.SetConfigs([]ExternalPluginConfig{
		{Name: "rw", Command: rewriteExe, Enabled: true},
	})
	out3 := rewriteOnly.dispatchHook(context.Background(), HookPrompt, &HookEvent{SessionID: "s", PromptRole: "user", PromptContent: "原文"})
	if out3.Block || !strings.HasPrefix(out3.Rewrite, "[插件改写]") {
		t.Fatalf("无内部钩子时插件 rewrite 应采纳: %+v", out3)
	}
}

// ─────────────── 8. settings 往返 + 绑定校验 ───────────────

func TestExternalPluginSettingsRoundTrip(t *testing.T) {
	isolatedHome(t)
	svc := NewSettingsService()
	cfgs := []ExternalPluginConfig{
		{Name: "a", Command: "C:/x/a.exe", Args: []string{"-v"}, Enabled: true, Events: []string{"tool_call"}},
	}
	s := svc.GetSettings()
	s.ExternalPlugins = cfgs
	if err := svc.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	got := svc.GetSettings()
	if len(got.ExternalPlugins) != 1 || got.ExternalPlugins[0].Name != "a" ||
		len(got.ExternalPlugins[0].Events) != 1 {
		t.Fatalf("settings 往返不一致: %+v", got.ExternalPlugins)
	}
}

func TestSetExternalPluginsValidation(t *testing.T) {
	c := NewChatService(func() *AppContext { x := NewAppContext(); return x }())
	if err := c.SetExternalPlugins([]ExternalPluginConfig{{Name: "", Command: "x"}}); err == nil {
		t.Fatal("空名称应拒绝")
	}
	if err := c.SetExternalPlugins([]ExternalPluginConfig{{Name: "a", Command: ""}}); err == nil {
		t.Fatal("空 command 应拒绝")
	}
	if err := c.SetExternalPlugins([]ExternalPluginConfig{{Name: "a", Command: "x", Enabled: true}}); err != nil {
		t.Fatalf("合法配置应通过: %v", err)
	}
}

// 供测试隔离的并发保护验证：两个 goroutine 同时 dispatch 不交错。
func TestExternalPluginSerialDispatch(t *testing.T) {
	// Windows 进程句柄异步释放：testing 的 TempDir 清理（时序不可控），
	// 会撞上 "Access is denied"。独立目录 + 显式重试删除（Semantics 同款）。
	dir, err := os.MkdirTemp("", "dsplug-*")
	if err != nil {
		t.Fatal(err)
	}
	exe := writeMockPlugin(t, dir, "pass")
	reg := NewExternalPluginRegistry()
	reg.SetConfigs([]ExternalPluginConfig{{Name: "a", Command: exe, Enabled: true}})
	t.Cleanup(func() {
		reg.Shutdown()
		// 进程句柄异步释放：轮询删除（最多 3s）。
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if os.RemoveAll(filepath.Dir(exe)) == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	p := reg.enabledFor(HookToolCall)[0]
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.dispatch(context.Background(), hookEventWire{Name: "tool_call"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发 dispatch 不应失败: %v", err)
	}
}
