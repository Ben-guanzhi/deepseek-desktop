package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestToolDefinition 工具定义应含 Pi 风格工具集：read/write/edit/bash/powershell/ls/grep/find。
func TestToolDefinition(t *testing.T) {
	defs := ToolDefinition()
	names := make(map[string]bool, len(defs))
	for _, d := range defs {
		if fn, ok := d["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok {
				names[n] = true
			}
		}
	}
	// P1-2 起增加 powershell（Windows-only 产品的必备项）
	for _, want := range []string{"read", "write", "edit", "bash", "powershell", "ls", "grep", "find"} {
		if !names[want] {
			t.Fatalf("工具定义缺少 %q（实际 %v）", want, names)
		}
	}
	for _, n := range []string{"read", "write", "edit", "bash", "ls", "grep", "find"} {
		if !names[n] {
			t.Fatalf("缺少工具 %s", n)
		}
	}
}

// TestExecuteToolReadFile 确认后读取文件（绝对路径不受 workDir 影响）。
func TestExecuteToolReadFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(f, []byte("hello tool"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "read_file", Arguments: map[string]any{"path": f}}, alwaysConfirm, "")
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if out != "hello tool" {
		t.Fatalf("内容不符: %q", out)
	}
}

// TestExecuteToolReadFileRelative 相对路径基于 workDir 解析（工作区访问本地文件）。
func TestExecuteToolReadFileRelative(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("in workspace"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "read_file", Arguments: map[string]any{"path": "b.txt"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("read_file(relative): %v", err)
	}
	if out != "in workspace" {
		t.Fatalf("内容不符: %q", out)
	}
}

// TestExecuteToolListDir 列出目录。
func TestExecuteToolListDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "x.txt"), []byte("x"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "list_dir", Arguments: map[string]any{"path": dir}}, alwaysConfirm, "")
	if err != nil {
		t.Fatalf("list_dir: %v", err)
	}
	if !strContains(out, "x.txt") || !strContains(out, "sub/") {
		t.Fatalf("列表不符: %q", out)
	}
}

// TestExecuteToolListDirDefault 无 path 参数时默认 workDir（工作区根目录）。
func TestExecuteToolListDirDefault(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ws.txt"), []byte("x"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "list_dir", Arguments: map[string]any{}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("list_dir(default): %v", err)
	}
	if !strContains(out, "ws.txt") {
		t.Fatalf("默认应列 workDir 内容: %q", out)
	}
}

// TestExecuteToolDenied 用户拒绝时不执行。
func TestExecuteToolDenied(t *testing.T) {
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "run_command", Arguments: map[string]any{"command": "echo hi"}}, denyConfirm, "")
	if err != nil {
		t.Fatalf("denied: %v", err)
	}
	if !strContains(out, "拒绝") {
		t.Fatalf("拒绝应返回说明: %q", out)
	}
}

// TestExecuteToolRunCommand 确认后执行命令（workDir 为工作目录）。
func TestExecuteToolRunCommand(t *testing.T) {
	dir := t.TempDir()
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "run_command", Arguments: map[string]any{"command": "echo tool-ok"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("run_command: %v", err)
	}
	if !strContains(out, "tool-ok") {
		t.Fatalf("输出不符: %q", out)
	}
}

// TestExecuteToolRunCommandWorkDir 命令在 workDir 目录下执行（能访问工作区文件）。
func TestExecuteToolRunCommandWorkDir(t *testing.T) {
	dir := t.TempDir()
	// Windows: `cd` 输出当前目录；Unix: `pwd` 输出当前目录。
	probe := "cd"
	if !isWindows() {
		probe = "pwd"
	}
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "run_command", Arguments: map[string]any{"command": probe}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("run_command(workdir): %v", err)
	}
	if !strContains(out, dir) {
		t.Fatalf("命令应在 workDir 下执行，输出 %q 不含 %q", out, dir)
	}
}

// TestExecuteToolWriteFileRelative 相对路径基于 workDir 解析（工作区内写文件）。
func TestExecuteToolWriteFileRelative(t *testing.T) {
	dir := t.TempDir()
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "write_file", Arguments: map[string]any{"path": "sub/notes.md", "content": "# hi"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("write_file(relative): %v", err)
	}
	if !strContains(out, "已写入") {
		t.Fatalf("应返回写入确认: %q", out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "sub", "notes.md"))
	if string(data) != "# hi" {
		t.Fatalf("文件内容不符: %q", string(data))
	}
}

// TestExecuteToolWriteFileCreatesParentDirs 写入新文件时自动创建父目录。
func TestExecuteToolWriteFileCreatesParentDirs(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a", "b", "new.go")
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "write_file", Arguments: map[string]any{"path": f, "content": "package main\n"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("write_file(mkdirs): %v", err)
	}
	if !strContains(out, "已写入") {
		t.Fatalf("应返回写入确认: %q", out)
	}
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatalf("文件应已创建: %v", err)
	}
	if string(data) != "package main\n" {
		t.Fatalf("文件内容不符: %q", string(data))
	}
}

// TestExecuteToolWriteFileEditFirstMatch 只替换首次匹配（不替换全部）。
func TestExecuteToolWriteFileEditFirstMatch(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "dup.txt")
	_ = os.WriteFile(f, []byte("var a = 1\nvar a = 1\n"), 0o600)
	_, err := ExecuteTool(ToolCall{ID: "1", Name: "write_file", Arguments: map[string]any{"path": f, "old_string": "var a = 1", "new_string": "var a = 99"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("edit first: %v", err)
	}
	data, _ := os.ReadFile(f)
	want := "var a = 99\nvar a = 1\n"
	if string(data) != want {
		t.Fatalf("应只替换首次匹配:\n got %q\nwant %q", string(data), want)
	}
}

// TestExecuteToolUnknown 未知工具报错。
func TestExecuteToolUnknown(t *testing.T) {
	if _, err := ExecuteTool(ToolCall{ID: "1", Name: "nope"}, alwaysConfirm, ""); err == nil {
		t.Fatal("未知工具应报错")
	}
}

// TestResolveToolPath 路径解析规则 + 工作区 containment（见 ANALYSIS.md §2 D1）。
func TestResolveToolPath(t *testing.T) {
	wd := `C:\ws`
	cases := []struct{ workDir, in, want string }{
		{"", "", ""},
		{wd, "", wd},
		{wd, "a.txt", wd + `\a.txt`},
		// 绝对路径落在工作区内：允许
		{wd, wd + `\sub\x.txt`, wd + `\sub\x.txt`},
		{"", "rel/y", "rel/y"},
		// 越界：相对 `..` 逃逸 / 区外绝对路径 → 拒绝（返回空串）
		{wd, `..\..\secret.txt`, ""},
		{wd, `C:\abs\x`, ""},
	}
	for _, c := range cases {
		if got := resolveToolPath(c.workDir, c.in); got != c.want {
			t.Fatalf("resolveToolPath(%q,%q)=%q 期望 %q", c.workDir, c.in, got, c.want)
		}
	}
}

// TestParseToolCalls 流式 tool_calls 跨分片累积并解析参数。
func TestParseToolCalls(t *testing.T) {
	acc := map[int]*ToolCall{}
	// 分片 1：index 0，name + 部分 arguments（用程序化构造避免手写 JSON 转义错误）
	frag1, _ := json.Marshal(map[string]any{
		"index": 0, "id": "call_1", "type": "function",
		"function": map[string]any{"name": "read_file", "arguments": `{"path":`},
	})
	ParseToolCalls([]json.RawMessage{json.RawMessage(frag1)}, acc)
	// 分片 2：index 0，继续 arguments
	frag2, _ := json.Marshal(map[string]any{
		"index":    0,
		"function": map[string]any{"arguments": `"C:\\a.txt"}`},
	})
	ParseToolCalls([]json.RawMessage{json.RawMessage(frag2)}, acc)
	if len(acc) != 1 {
		t.Fatalf("期望 1 个 tool call，实际 %d", len(acc))
	}
	tc := acc[0]
	if tc.ID != "call_1" || tc.Name != "read_file" {
		t.Fatalf("tool call 头不符: %+v", tc)
	}
	tc.Finalize()
	if tc.Arguments["path"] != `C:\a.txt` {
		t.Fatalf("参数解析不符: %+v", tc.Arguments)
	}
}

// TestTruncateOutput 超长输出截断（含截断标记的 UTF-8 长度开销）。
// P1-3：上限改为可配置（默认 51200 字节，命令行输出压到 1/3 ≈ 17066）。
func TestTruncateOutput(t *testing.T) {
	resetToolOutputLimits()
	t.Cleanup(resetToolOutputLimits)

	long := strings.Repeat("a", 60000)
	out := truncateOutput(long)
	_, maxBytes := currentToolOutputLimits()
	limit := maxBytes / 3
	if limit < 4096 {
		limit = 4096
	}
	if len(out) > limit+64 {
		t.Fatalf("应截断到 ~%d（含标记），实际 %d", limit, len(out))
	}
	if !strContains(out, "输出截断") {
		t.Fatal("应含截断标记")
	}
	// 未超上限时不截断
	short := strings.Repeat("b", 100)
	if got := truncateOutput(short); got != short {
		t.Fatalf("短输出不应截断")
	}
}

// TestExecuteToolEditMulti 一次多处精确替换（Pi edit）。
func TestExecuteToolEditMulti(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "src.go")
	_ = os.WriteFile(f, []byte("const a = 1\nconst b = 2\n"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "edit", Arguments: map[string]any{
		"path": f,
		"edits": []any{
			map[string]any{"oldText": "const a = 1", "newText": "const a = 100"},
			map[string]any{"oldText": "const b = 2", "newText": "const b = 200"},
		},
	}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("edit multi: %v", err)
	}
	if !strContains(out, "Successfully replaced 2 block") {
		t.Fatalf("应报告替换 2 处: %q", out)
	}
	data, _ := os.ReadFile(f)
	if string(data) != "const a = 100\nconst b = 200\n" {
		t.Fatalf("替换结果不符: %q", string(data))
	}
}

// TestExecuteToolEditNotUnique oldText 在文件中不唯一应报错且不写盘。
func TestExecuteToolEditNotUnique(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "dup.go")
	_ = os.WriteFile(f, []byte("x := 1\nx := 1\n"), 0o600)
	_, err := ExecuteTool(ToolCall{ID: "1", Name: "edit", Arguments: map[string]any{
		"path":  f,
		"edits": []any{map[string]any{"oldText": "x := 1", "newText": "x := 2"}},
	}}, alwaysConfirm, dir)
	if err == nil {
		t.Fatal("oldText 不唯一应报错")
	}
	if !strContains(err.Error(), "matches") {
		t.Fatalf("错误应说明多处匹配: %v", err)
	}
	data, _ := os.ReadFile(f)
	if string(data) != "x := 1\nx := 1\n" {
		t.Fatalf("不唯一时不应写盘: %q", string(data))
	}
}

// TestExecuteToolEditNotFound oldText 未找到应报错。
func TestExecuteToolEditNotFound(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.go")
	_ = os.WriteFile(f, []byte("hello\n"), 0o600)
	_, err := ExecuteTool(ToolCall{ID: "1", Name: "edit", Arguments: map[string]any{
		"path":  f,
		"edits": []any{map[string]any{"oldText": "nope", "newText": "x"}},
	}}, alwaysConfirm, dir)
	if err == nil {
		t.Fatal("oldText 未找到应报错")
	}
}

// TestExecuteToolEditOverlap 重叠编辑应报错。
func TestExecuteToolEditOverlap(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(f, []byte("abcdef\n"), 0o600)
	_, err := ExecuteTool(ToolCall{ID: "1", Name: "edit", Arguments: map[string]any{
		"path": f,
		"edits": []any{
			map[string]any{"oldText": "abc", "newText": "X"},
			map[string]any{"oldText": "bcd", "newText": "Y"},
		},
	}}, alwaysConfirm, dir)
	if err == nil {
		t.Fatal("重叠编辑应报错")
	}
}

// TestExecuteToolEditCRLF 保留 CRLF 换行风格。
func TestExecuteToolEditCRLF(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "win.txt")
	_ = os.WriteFile(f, []byte("a\r\nb\r\nc\r\n"), 0o600)
	_, err := ExecuteTool(ToolCall{ID: "1", Name: "edit", Arguments: map[string]any{
		"path":  f,
		"edits": []any{map[string]any{"oldText": "b", "newText": "B"}},
	}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("edit crlf: %v", err)
	}
	data, _ := os.ReadFile(f)
	if string(data) != "a\r\nB\r\nc\r\n" {
		t.Fatalf("应保留 CRLF: %q", string(data))
	}
}

// TestExecuteToolReadOffsetLimit 分段读取。
func TestExecuteToolReadOffsetLimit(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "lines.txt")
	_ = os.WriteFile(f, []byte("a\nb\nc\nd\n"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "read", Arguments: map[string]any{"path": f, "offset": 2, "limit": 2}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("read offset/limit: %v", err)
	}
	if !strContains(out, "b\nc") || strContains(out, "a") {
		t.Fatalf("分段读取不符: %q", out)
	}
	if !strContains(out, "offset=4") {
		t.Fatalf("应提示续读 offset=4: %q", out)
	}
}

// TestExecuteToolWritePi write 整写并自动建父目录。
func TestExecuteToolWritePi(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "x", "y", "new.go")
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "write", Arguments: map[string]any{"path": f, "content": "package main\n"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strContains(out, "Successfully wrote") {
		t.Fatalf("write 应返回成功: %q", out)
	}
	data, _ := os.ReadFile(f)
	if string(data) != "package main\n" {
		t.Fatalf("内容不符: %q", string(data))
	}
}

// TestExecuteToolLsSorted ls 排序与目录后缀。
func TestExecuteToolLsSorted(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "zdir"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "B.txt"), []byte("x"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "ls", Arguments: map[string]any{"path": dir}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	idxA := indexOf(out, "a.txt")
	idxB := indexOf(out, "B.txt")
	idxZ := indexOf(out, "zdir/")
	if idxA < 0 || idxB < 0 || idxZ < 0 {
		t.Fatalf("ls 输出缺条目: %q", out)
	}
	if !(idxA < idxB && idxB < idxZ) {
		t.Fatalf("ls 应按不区分大小写排序（a < B < zdir）: %q", out)
	}
}

// TestExecuteToolGrep grep 内容搜索。
func TestExecuteToolGrep(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\nbye\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("Hello again\n"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "grep", Arguments: map[string]any{"pattern": "hello", "path": dir, "ignoreCase": true}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strContains(out, "a.txt:1") || !strContains(out, "b.txt:1") {
		t.Fatalf("grep 应命中两文件: %q", out)
	}
}

// TestExecuteToolGrepGlob grep 的 glob 过滤。
func TestExecuteToolGrepGlob(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("target\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("target\n"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "grep", Arguments: map[string]any{"pattern": "target", "path": dir, "glob": "*.go"}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("grep glob: %v", err)
	}
	if !strContains(out, "a.go") || strContains(out, "b.txt") {
		t.Fatalf("grep glob 只应命中 .go: %q", out)
	}
}

// TestExecuteToolFind find 按 glob 查找（含 ** 递归）。
func TestExecuteToolFind(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "sub", "c.go"), []byte("x"), 0o600)
	out, err := ExecuteTool(ToolCall{ID: "1", Name: "find", Arguments: map[string]any{"pattern": "**/*.go", "path": dir}}, alwaysConfirm, dir)
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if !strContains(out, "a.go") || !strContains(out, "sub/c.go") || strContains(out, "b.txt") {
		t.Fatalf("find **/*.go 结果不符: %q", out)
	}
}

// TestGlobMatch glob 匹配语义。
func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"*.go", "a.go", true},
		{"*.go", "a.txt", false},
		{"src/**/*.ts", "src/a.ts", true},
		{"src/**/*.ts", "src/x/y/a.ts", true},
		{"src/**/*.ts", "lib/a.ts", false},
		{"**/*.json", "package.json", true},
		{"**/*.json", "a/b/c.json", true},
	}
	for _, c := range cases {
		if got := globMatch(c.pat, filepath.ToSlash(c.name)); got != c.want {
			t.Fatalf("globMatch(%q,%q)=%v 期望 %v", c.pat, c.name, got, c.want)
		}
	}
}

// indexOf 返回子串首次位置（找不到 -1）。
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func strContains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
