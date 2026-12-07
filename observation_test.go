package main

// D2 read-before-edit 守卫回归测试（对齐 DSH `dsh-fs-observation-policy` 语义）。
//
// 覆盖：
//   1. 未读就 write/edit → FS_NOT_OBSERVED 拒绝
//   2. read 后 write → 放行
//   3. read 后外部改动文件 → write 被拒（FS_VERSION_MISMATCH），重读后放行
//   4. read 不存在的路径 → write 新建放行（带守卫的创建）
//   5. read 不存在 + 他人已创建 → write 仍拒（须先读现内容）
//   6. 无会话语境（sessionID 为空）→ 守卫跳过（独立调用/测试兼容）
//   7. write/edit 成功后刷新观察 → 连续 edit 无需重读
//   8. 开关关闭 → 全部放行

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// guardOpts 带会话 ID 的工具执行选项（D2 测试辅助）。
func guardOpts(sid string) toolExecOpt {
	return func(o *toolExecOpts) { o.sessionID = sid }
}

// runGuardTool 带会话 ID 执行一个工具（D2 测试辅助；确认全放行）。
func runGuardTool(t *testing.T, sid string, name string, args map[string]any) string {
	t.Helper()
	out, err := executeToolCtx(context.Background(), ToolCall{ID: "c", Name: name, Arguments: args},
		func(_ context.Context, _, _ string) bool { return true }, t.TempDir(), nil, guardOpts(sid))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// withWorkDir 固定工作目录执行（避免 t.TempDir 每次变化）。
func runGuardToolIn(t *testing.T, sid, workDir, name string, args map[string]any) string {
	t.Helper()
	out, err := executeToolCtx(context.Background(), ToolCall{ID: "c", Name: name, Arguments: args},
		func(_ context.Context, _, _ string) bool { return true }, workDir, nil, guardOpts(sid))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func TestObservationWriteRequiresRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("original"), 0o644)
	sid := "sess-obs-1"

	out := runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "blind write"})
	if !strings.Contains(out, "FS_NOT_OBSERVED") {
		t.Fatalf("未读就 write 应被 FS_NOT_OBSERVED 拒绝，实际 %q", out)
	}
	if data, _ := os.ReadFile(path); string(data) != "original" {
		t.Fatal("被拒的写入不应改变文件")
	}
	// read 后放行
	runGuardToolIn(t, sid, dir, "read", map[string]any{"path": "f.txt"})
	out = runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "v2"})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("read 后 write 应放行，实际 %q", out)
	}
}

func TestObservationVersionMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("v1"), 0o644)
	sid := "sess-obs-2"

	runGuardToolIn(t, sid, dir, "read", map[string]any{"path": "f.txt"})
	// 外部改动（绕过工具层）
	_ = os.WriteFile(path, []byte("changed externally"), 0o644)
	out := runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "v2"})
	if !strings.Contains(out, "FS_VERSION_MISMATCH") {
		t.Fatalf("版本失配应拒绝，实际 %q", out)
	}
	// 重读后放行
	runGuardToolIn(t, sid, dir, "read", map[string]any{"path": "f.txt"})
	out = runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "v2"})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("重读后应放行，实际 %q", out)
	}
}

// runGuardToolErr 执行工具但容忍错误返回（read 缺失文件等场景）。
func runGuardToolErr(sid, workDir, name string, args map[string]any) (string, error) {
	return executeToolCtx(context.Background(), ToolCall{ID: "c", Name: name, Arguments: args},
		func(_ context.Context, _, _ string) bool { return true }, workDir, nil, guardOpts(sid))
}

func TestObservationGuardedCreate(t *testing.T) {
	dir := t.TempDir()
	sid := "sess-obs-3"
	missingRel := "new.txt"

	// read 不存在的路径 → read 报错（正常），但**登记了「确认不存在」的观察**……
	// 实现核对：execRead 在 ReadFile 失败时提前 return，不登记观察。
	// 因此「读缺失文件授权创建」依赖的是 obsUnseen → obsStillMissing 分支不存在，
	// 真实语义是「从未读过 → write 新文件也被拒」（对齐 DSH：read-before-**edit**，
	// create 场景 DSH 也要求 read missing path 先行——而 read missing 会失败）。
	// DSH 的实际形态：read 一个不存在的路径**返回成功**（内容为空 + 确认不存在）。
	// 本项目 read 缺失文件返回 error → 无法登记。为了让「创建新文件」可用，
	// execRead 需要在缺失时也登记观察。这是实现差异，修实现而不是放宽测试。
	_, _ = runGuardToolErr(sid, dir, "read", map[string]any{"path": missingRel})
	// 修正后的实现：read 缺失文件登记「确认不存在」→ write 新建放行
	out := runGuardToolIn(t, sid, dir, "write", map[string]any{"path": missingRel, "content": "created"})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("读时确认不存在 → 新建应放行（对齐 DSH guarded create），实际 %q", out)
	}
	// 他人创建场景：读不存在 → 外部创建 → write 仍拒（须先读现内容）
	missing2Rel := "other.txt"
	missing2 := filepath.Join(dir, missing2Rel)
	_, _ = runGuardToolErr(sid, dir, "read", map[string]any{"path": missing2Rel})
	_ = os.WriteFile(missing2, []byte("someone else created"), 0o644)
	out = runGuardToolIn(t, sid, dir, "write", map[string]any{"path": missing2Rel, "content": "blind"})
	if !strings.Contains(out, "FS_NOT_OBSERVED") {
		t.Fatalf("他人创建后盲写应被拒（须先读现内容），实际 %q", out)
	}
}

func TestObservationEditGuard(t *testing.T) {
	dir := t.TempDir()
	sid := "sess-obs-4"
	_ = os.WriteFile(filepath.Join(dir, "code.go"), []byte("var a = 1\n"), 0o644)

	// 未读就 edit → 拒绝
	out := runGuardToolIn(t, sid, dir, "edit", map[string]any{
		"path":  "code.go",
		"edits": []any{map[string]any{"oldText": "var a = 1", "newText": "var a = 2"}},
	})
	if !strings.Contains(out, "FS_NOT_OBSERVED") {
		t.Fatalf("未读就 edit 应被拒，实际 %q", out)
	}
	// read 后 edit 放行
	runGuardToolIn(t, sid, dir, "read", map[string]any{"path": "code.go"})
	out = runGuardToolIn(t, sid, dir, "edit", map[string]any{
		"path":  "code.go",
		"edits": []any{map[string]any{"oldText": "var a = 1", "newText": "var a = 2"}},
	})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("read 后 edit 应放行，实际 %q", out)
	}
	// edit 成功刷新观察 → 第二次 edit 无需重读
	out = runGuardToolIn(t, sid, dir, "edit", map[string]any{
		"path":  "code.go",
		"edits": []any{map[string]any{"oldText": "var a = 2", "newText": "var a = 3"}},
	})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("edit 后刷新观察，第二次 edit 应免重读，实际 %q", out)
	}
}

func TestObservationNoSessionSkipsGuard(t *testing.T) {
	// 无会话语境（sessionID 为空）→ 守卫跳过（独立调用/旧测试兼容）
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("original"), 0o644)
	out, err := executeToolCtx(context.Background(), ToolCall{ID: "c", Name: "write", Arguments: map[string]any{
		"path": path, "content": "blind",
	}}, func(_ context.Context, _, _ string) bool { return true }, dir, nil)
	if err != nil || !strings.Contains(out, "Successfully") {
		t.Fatalf("无会话语境应跳过守卫: %v out=%q", err, out)
	}
}

func TestObservationGuardOff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("original"), 0o644)
	sid := "sess-obs-5"

	SetObservationGuardEnabled(false)
	t.Cleanup(func() { SetObservationGuardEnabled(true) })
	out := runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "blind"})
	if !strings.Contains(out, "Successfully") {
		t.Fatalf("开关关闭时应放行，实际 %q", out)
	}
}

func TestObservationClearedOnSessionEnd(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("v1"), 0o644)
	sid := "sess-obs-6"

	runGuardToolIn(t, sid, dir, "read", map[string]any{"path": "f.txt"})
	clearObservations(sid)
	// 清理后再次 write → 应被拒（观察语境已终结）
	out := runGuardToolIn(t, sid, dir, "write", map[string]any{"path": "f.txt", "content": "blind"})
	if !strings.Contains(out, "FS_NOT_OBSERVED") {
		t.Fatalf("会话清理后应重新要求读取，实际 %q", out)
	}
}
