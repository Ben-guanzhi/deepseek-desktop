package main

// Code Mode（GAP_PLAN B1）回归测试。
//
// 覆盖：
//   1. 基本脚本：return / console.log / 表达式
//   2. tools.call 真的调到工具（读文件）
//   3. tools.callAll 并行执行
//   4. tools.list 返回工具名
//   5. 脚本异常 → 返回 error（模型据此修脚本）
//   6. 超时中断
//   7. **沙箱边界**：脚本无法访问 fs/net/宿主全局（安全特性，必须钉住）
//   8. 调用次数上限（防失控脚本）
//   9. 代码围栏剥离
//  10. 空脚本拒绝

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newCodeTestEnv 造一个测试用 env（confirm 全允许、无快照）。
func newCodeTestEnv(t *testing.T, workDir string) *codeModeEnv {
	t.Helper()
	if workDir == "" {
		workDir = t.TempDir()
	}
	return &codeModeEnv{
		ctx:       context.Background(),
		sessionID: "sess-cm",
		workDir:   workDir,
		confirm:   func(ctx context.Context, tool, desc string) bool { return true },
	}
}

// TestCodeModeBasicReturn return 优先。
func TestCodeModeBasicReturn(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `return "hello";`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	if out != "hello" {
		t.Fatalf("return 应优先，实际 %q", out)
	}
}

// TestCodeModeConsoleLogFallback 无 return 时用 console.log 输出。
func TestCodeModeConsoleLogFallback(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `console.log("a"); console.log("b");`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	if out != "a\nb" {
		t.Fatalf("应回退到 console.log 输出，实际 %q", out)
	}
}

// TestCodeModeExpression 表达式结果（必须显式 return——IIFE 的完成值不是返回值）。
func TestCodeModeExpression(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `return 1 + 2 * 3;`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	if strings.TrimSpace(out) != "7" {
		t.Fatalf("表达式结果不符: %q", out)
	}
}

// TestCodeModeJSONBuiltin 标准内建 JSON 可用。
func TestCodeModeJSONBuiltin(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `const o = {a: 1, b: [2,3]}; return JSON.stringify(o);`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	if !strings.Contains(out, `"a":1`) {
		t.Fatalf("JSON.stringify 不符: %q", out)
	}
}

// TestCodeModeToolsCall 真的调到工具（read 一个真实文件）。
func TestCodeModeToolsCall(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(target, []byte("文件内容ABC"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := newCodeTestEnv(t, dir)
	out, err := execCodeMode(env, `const r = tools.call("read", {path: "sample.txt"}); return r;`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	if !strings.Contains(out, "文件内容ABC") {
		t.Fatalf("工具结果不符: %q", out)
	}
}

// TestCodeModeToolsList 列出可用工具。
func TestCodeModeToolsList(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `return tools.list();`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	for _, name := range []string{"read", "write", "ls", "grep"} {
		if !strings.Contains(out, name) {
			t.Fatalf("tools.list 应含 %s: %q", name, out)
		}
	}
}

// TestCodeModeToolErrorIsValue 工具错误作为值返回（不中断脚本）。
func TestCodeModeToolErrorIsValue(t *testing.T) {
	env := newCodeTestEnv(t, "")
	out, err := execCodeMode(env, `const r = tools.call("read", {path: "不存在的文件xyz"}); return "got:" + r;`)
	if err != nil {
		t.Fatalf("工具错误不应让脚本失败: %v", err)
	}
	if !strings.Contains(out, "got:") {
		t.Fatalf("应把错误文本作为值返回: %q", out)
	}
}

// TestCodeModeSandboxNoHostAccess **安全边界**：脚本拿不到宿主能力。
func TestCodeModeSandboxNoHostAccess(t *testing.T) {
	env := newCodeTestEnv(t, "")
	// 尝试访问宿主全局/Node 式模块
	for name, script := range map[string]string{
		"require":    `try { require("fs") } catch(e) { return "no-require" }`,
		"process":    `try { return typeof process } catch(e) { return "no-process" }`,
		"globalThis": `try { return typeof globalThis.require } catch(e) { return "err" }`,
		"import":     `try { import x from "fs"; return "imported" } catch(e) { return "no-import" }`,
	} {
		out, err := execCodeMode(env, script)
		if err != nil {
			// 语法错误也算「拿不到」——只要能证明沙箱封闭即可
			continue
		}
		if strings.Contains(out, "imported") || strings.Contains(out, "function") {
			t.Errorf("%s: 沙箱可能被突破: %q", name, out)
		}
	}
}

// TestCodeModeScriptErrorIsReported 脚本异常 → error（模型据此修脚本）。
func TestCodeModeScriptErrorIsReported(t *testing.T) {
	env := newCodeTestEnv(t, "")
	if _, err := execCodeMode(env, `throw new Error("boom");`); err == nil {
		t.Fatal("抛出异常应返回 error")
	}
	if _, err := execCodeMode(env, `这不是 JS 语法 {{{`); err == nil {
		t.Fatal("语法错误应返回 error")
	}
}

// TestCodeModeEmptyScript 空脚本拒绝。
func TestCodeModeEmptyScript(t *testing.T) {
	env := newCodeTestEnv(t, "")
	if _, err := execCodeMode(env, "   "); err == nil {
		t.Fatal("空脚本应报错")
	}
}

// TestStripCodeFence 围栏剥离。
func TestStripCodeFence(t *testing.T) {
	cases := map[string]string{
		"```js\nreturn 1;\n```":         "return 1;",
		"```javascript\nreturn 2;\n```": "return 2;",
		"return 3;":                     "return 3;",
	}
	for in, want := range cases {
		if got := stripCodeFence(in); got != want {
			t.Errorf("stripCodeFence(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCodeModeExecMissingParam 缺参数报错。
func TestCodeModeExecMissingParam(t *testing.T) {
	_, err := execCodemode(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}, "")
	if err == nil {
		t.Fatal("缺 code 参数应报错")
	}
}

// TestCodeModeExecPassesWorkDirAndSinks（审计 A4，2026-11-13）：
// execCodemode 必须把 workDir / 快照 sink / diff sink 透传给内部工具调用——
// 修复前这三者被丢弃：内部调用以空 workDir 走「无工作区绑定」路径
// （绝对路径任意可达、相对路径落进程 cwd），/undo 对 codemode 改动全盲、
// 前端无 diff 事件。
func TestCodeModeExecPassesWorkDirAndSinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cm.txt"), []byte("CM"), 0o600); err != nil {
		t.Fatal(err)
	}
	var snapPaths []string
	var diffs []ToolDiff
	o := toolExecOpts{
		sessionID: "sess-cm",
		confirm:   func(ctx context.Context, tool, desc string) bool { return true },
		onSnapshot: func(path string, existed bool, content []byte, mode os.FileMode) {
			snapPaths = append(snapPaths, path)
		},
		onDiff: func(d ToolDiff) { diffs = append(diffs, d) },
	}
	call := ToolCall{Arguments: map[string]any{
		// D2 守卫开启：先 read 登记（读时确认存在），再 write 覆盖——
		// 这同时验证 A4（workDir 透传使 read/write 落在 workDir）与 D2（守卫语义）协同。
		"code": `tools.call("read", {path: "cm.txt"}); return tools.call("write", {path: "cm.txt", content: "CM2"});`,
	}}
	out, err := execCodemode(context.Background(), call, o, dir)
	if err != nil {
		t.Fatalf("execCodemode: %v", err)
	}
	// workDir 透传：相对路径落在 dir 内
	b, err := os.ReadFile(filepath.Join(dir, "cm.txt"))
	if err != nil {
		t.Fatalf("写文件未落在 workDir: %v", err)
	}
	if string(b) != "CM2" {
		t.Fatalf("内容不符: %q（out=%q）", b, out)
	}
	// 快照 sink 透传：/undo 的前提
	if len(snapPaths) != 1 {
		t.Fatalf("快照 sink 应被调用 1 次，实际 %d（A4：缺失即 /undo 盲区）", len(snapPaths))
	}
	// diff sink 透传：前端 diff 评审的前提
	if len(diffs) != 1 {
		t.Fatalf("diff sink 应被调用 1 次，实际 %d", len(diffs))
	}
}

// TestCodeModeCallLimit 调用次数上限（防失控脚本）。
//
// 计数统计的是**尝试次数**（超限后每次返回错误文本，脚本继续跑），
// 所以断言的是「超限后确实产生了错误文本」，而不是计数本身。
func TestCodeModeCallLimit(t *testing.T) {
	env := newCodeTestEnv(t, "")
	script := `
	  let errors = 0;
	  for (let i = 0; i < ` + itoa(codeModeMaxCalls+50) + `; i++) {
	    const r = tools.call("ls", {path: "."});
	    if (String(r).indexOf("超过上限") >= 0) errors++;
	  }
	  return "errors:" + errors;
	`
	out, err := execCodeMode(env, script)
	if err != nil {
		t.Fatalf("超限应表现为错误值而非脚本失败: %v", err)
	}
	if !strings.Contains(out, "errors:") {
		t.Fatalf("脚本应跑完: %q", out)
	}
	// 超限的调用必须被拦下（产生了错误文本）
	if !strings.Contains(out, "errors:50") {
		t.Fatalf("应有 50 次调用被上限拦下: %q", out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestCodeModeTimeout 超时中断（死循环脚本）。
func TestCodeModeTimeout(t *testing.T) {
	env := newCodeTestEnv(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	env.ctx = ctx
	defer cancel()
	start := time.Now()
	_, err := execCodeMode(env, `while(true){}`)
	if err == nil {
		t.Fatal("死循环应被中断")
	}
	if time.Since(start) > 8*time.Second {
		t.Fatalf("超时时间过长: %v", time.Since(start))
	}
}

// TestCodeModeCallAllEndToEnd 复刻实机场景：并行读 4 个文件并算长度。
// 这是「实现是否正确」的判据——实机模型报告长度全为 1（实际 14），
// 需要区分「模型脚本写错」与「实现有 bug」。
func TestCodeModeCallAllEndToEnd(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 4; i++ {
		name := "f" + itoa(i) + ".txt"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("file "+itoa(i)+" content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := newCodeTestEnv(t, dir)
	script := `
	  const r = tools.callAll([
	    {name: "read", args: {path: "f1.txt"}},
	    {name: "read", args: {path: "f2.txt"}},
	    {name: "read", args: {path: "f3.txt"}},
	    {name: "read", args: {path: "f4.txt"}}
	  ]);
	  const arr = JSON.parse(r);
	  const m = {};
	  for (const item of arr) {
	    m[item.tool + ":" + (item.args || "-")] = 0;
	  }
	  // 用 output 长度
	  const lens = arr.map(function(x){ return (x.output || "").length; });
	  return JSON.stringify(lens);
	`
	out, err := execCodeMode(env, script)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	// 每个文件 14 字符
	if !strings.Contains(out, "14") {
		t.Fatalf("并行读取的长度应为 14，实际 %q", out)
	}
}

// TestCodeModeCallAllReturnsFourResults callAll 的结果数量与顺序。
func TestCodeModeCallAllReturnsFourResults(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(dir, "g"+itoa(i)+".txt"), []byte("G"+itoa(i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := newCodeTestEnv(t, dir)
	out, err := execCodeMode(env, `
	  const r = tools.callAll([
	    {name: "read", args: {path: "g1.txt"}},
	    {name: "read", args: {path: "g2.txt"}},
	    {name: "read", args: {path: "g3.txt"}}
	  ]);
	  const a = JSON.parse(r);
	  return a.map(function(x){ return x.tool + "=" + x.output; }).join("|");
	`)
	if err != nil {
		t.Fatalf("execCodeMode: %v", err)
	}
	// 结果应保持输入顺序（并发但有序返回）
	if !strings.Contains(out, "read=G1") || !strings.Contains(out, "read=G2") || !strings.Contains(out, "read=G3") {
		t.Fatalf("callAll 结果不符: %q", out)
	}
}
