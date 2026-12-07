package main

// P2-2 回归测试：文件快照 + /undo /redo。
//
// 验收对应 ROADMAP.md「阶段 P2 · P2-2」：
//   ① edit 后 undo 逐字节还原（含 BOM/CRLF）
//   ② 新建文件回滚后被删除
//   ③ 超大文件跳过（不记录、回滚时不触碰），且不影响其它路径
//   ④ redo 恢复文件并复活被省略的消息
//   ⑤ 会话正在生成时拒绝回滚
//   ⑥ 回滚只动「边界之后」的路径

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newUndoHarness 建一个带若干消息的会话 + 返回 store/会话 ID。
// 每条 assistant 消息代表一个 turn（0,1,2...）。
func newUndoHarness(t *testing.T, assistants int) (*SessionStore, string) {
	t.Helper()
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < assistants; i++ {
		if err := store.AppendMessage(id, "user", "问题", "", false); err != nil {
			t.Fatalf("AppendMessage user: %v", err)
		}
		if err := store.AppendMessage(id, "assistant", "回答", "", false); err != nil {
			t.Fatalf("AppendMessage assistant: %v", err)
		}
	}
	return store, id
}

// captureFile 用给定 turn 记录 path 的当前状态（模拟工具改动前的捕获）。
func captureFile(t *testing.T, store *SessionStore, sessionID, root string, turn int, path string) {
	t.Helper()
	rec := NewSnapshotRecorder(store, sessionID, root, turn)
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("读文件: %v", err)
		}
		if err := rec.Capture(path, false, nil, 0); err != nil {
			t.Fatalf("Capture(not exist): %v", err)
		}
		return
	}
	if err := rec.Capture(path, true, data, fileModeOf(path)); err != nil {
		t.Fatalf("Capture: %v", err)
	}
}

// TestUndoRestoresBytes ① 逐字节还原（含 BOM 与 CRLF）。
func TestUndoRestoresBytes(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "code.go")
	// BOM + CRLF：这两个最容易在「按行还原」的实现里被破坏
	original := "\ufeffpackage main\r\n\r\nvar a = 1\r\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, path)

	// 模拟工具改动
	if err := os.WriteFile(path, []byte("package main\r\nvar a = 2\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := store.undoTo(id, 1) // 丢弃第 0 个 assistant（turn 0）
	if err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if len(res.Failed) > 0 {
		t.Fatalf("不应有失败: %+v", res.Failed)
	}
	if len(res.RestoredFiles) != 1 || res.RestoredFiles[0] != path {
		t.Fatalf("应还原 1 个文件，实际 %+v", res.RestoredFiles)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("必须逐字节还原（BOM/CRLF）:\n want=%q\n  got=%q", original, got)
	}
}

// TestUndoRemovesCreated ② 改动前不存在的文件，回滚后应被删除。
func TestUndoRemovesCreated(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "new.txt")
	captureFile(t, store, id, dir, 0, path) // 记录「不存在」

	if err := os.WriteFile(path, []byte("created by tool"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := store.undoTo(id, 1)
	if err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if len(res.DeletedFiles) != 1 {
		t.Fatalf("应删除 1 个文件，实际 %+v", res.DeletedFiles)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("新建文件应被回滚删除: err=%v", err)
	}
}

// TestUndoSkipsTooLarge ③ 超大文件不记录，回滚时不动它，也不影响其它文件。
func TestUndoSkipsTooLarge(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	big := filepath.Join(dir, "big.bin")

	if err := os.WriteFile(small, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3 MiB > maxSnapshotBytes(2 MiB)
	huge := strings.Repeat("x", 3<<20)
	if err := os.WriteFile(big, []byte(huge), 0o644); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, small)
	captureFile(t, store, id, dir, 0, big) // 应被跳过

	// 审计 C8：跳过事件必须进入会话级记录，undo 预览显式列出
	skipped := store.skippedOverlimitFor(id)
	if len(skipped) != 1 || skipped[0] != filepath.Clean(big) {
		t.Fatalf("超限文件应被记录到跳过清单，实际 %v", skipped)
	}

	// 两个文件都被改动
	if err := os.WriteFile(small, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, []byte(huge+"changed"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 审计 C8：undo **之前**的预览必须显式列出超限未回滚文件
	//（undoTo 会消费快照行，预览断言须在 undo 前）
	pv, err := store.undoPreviewTo(id, 1)
	if err != nil {
		t.Fatalf("undoPreviewTo: %v", err)
	}
	found := false
	for _, p := range pv.SkippedOverlimit {
		if p == filepath.Clean(big) {
			found = true
		}
	}
	if !found {
		t.Fatalf("undo 预览应显式列出超限未回滚文件，实际 %v", pv.SkippedOverlimit)
	}

	res, err := store.undoTo(id, 1)
	if err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	// 只还原 small
	if len(res.RestoredFiles) != 1 || res.RestoredFiles[0] != small {
		t.Fatalf("只应还原 small，实际 %+v", res.RestoredFiles)
	}
	if data, _ := os.ReadFile(small); string(data) != "v1" {
		t.Fatalf("small 应还原为 v1，实际 %q", data)
	}
	// big 不应被触碰
	if data, _ := os.ReadFile(big); string(data) != huge+"changed" {
		t.Fatalf("超大文件不应被回滚（跳过记录），实际长度 %d", len(data))
	}
	// settle 清理：清空后预览不再列出
	store.clearSkippedOverlimit(id)
	if pv2, _ := store.undoPreviewTo(id, 1); len(pv2.SkippedOverlimit) != 0 {
		t.Fatalf("clearSkippedOverlimit 后预览不应再列出，实际 %v", pv2.SkippedOverlimit)
	}
}

// TestUndoOnlyBoundaryPaths ⑥ 只回滚「边界之后」的路径。
func TestUndoOnlyBoundaryPaths(t *testing.T) {
	store, id := newUndoHarness(t, 2) // turn 0 与 turn 1
	dir := t.TempDir()
	turn0File := filepath.Join(dir, "t0.txt")
	turn1File := filepath.Join(dir, "t1.txt")

	for _, p := range []string{turn0File, turn1File} {
		if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	captureFile(t, store, id, dir, 0, turn0File)
	captureFile(t, store, id, dir, 1, turn1File)

	for _, p := range []string{turn0File, turn1File} {
		if err := os.WriteFile(p, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 消息顺序：user, a0, user, a1。keep=2 → 丢弃 a1（turn 1）
	pv, err := store.undoPreviewTo(id, 2)
	if err != nil {
		t.Fatalf("undoPreviewTo: %v", err)
	}
	if len(pv.Files) != 1 || pv.Files[0].Path != turn1File {
		t.Fatalf("预览应只含 turn1 的文件，实际 %+v", pv.Files)
	}

	res, err := store.undoTo(id, 2)
	if err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if len(res.RestoredFiles) != 1 || res.RestoredFiles[0] != turn1File {
		t.Fatalf("只应还原 turn1 文件，实际 %+v", res.RestoredFiles)
	}
	if data, _ := os.ReadFile(turn1File); string(data) != "old" {
		t.Fatalf("turn1 文件应还原，实际 %q", data)
	}
	// turn0 的文件属于更早的轮次，不应被触碰
	if data, _ := os.ReadFile(turn0File); string(data) != "new" {
		t.Fatalf("turn0 文件不应被回滚，实际 %q", data)
	}
}

// TestUndoTrimsMessages 回滚同时把对话裁到边界（append-only 省略）。
func TestUndoTrimsMessages(t *testing.T) {
	store, id := newUndoHarness(t, 2) // 4 条消息
	res, err := store.undoTo(id, 2)
	if err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if res.RemovedMessages != 2 {
		t.Fatalf("应移除 2 条消息，实际 %d", res.RemovedMessages)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("投影应剩 2 条，实际 %d", len(msgs))
	}
	// 原始历史仍保留（append-only）
	raw, _ := store.GetMessagesRaw(id)
	if len(raw) < 4 {
		t.Fatalf("原始条目不应被物理删除，实际 %d", len(raw))
	}
}

// TestRedoRestoresFilesAndMessages ④ redo 还原文件并复活被省略的消息。
func TestRedoRestoresFilesAndMessages(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, path)
	changed := "changed-by-tool"
	if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := store.undoTo(id, 1); err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "orig" {
		t.Fatalf("undo 后应为 orig，实际 %q", data)
	}
	if msgs, _ := store.GetMessages(id); len(msgs) != 1 {
		t.Fatalf("undo 后投影应为 1 条，实际 %d", len(msgs))
	}

	redo, err := store.redoLastUndo(id)
	if err != nil {
		t.Fatalf("redoLastUndo: %v", err)
	}
	if len(redo.RestoredFiles) != 1 {
		t.Fatalf("redo 应还原 1 个文件，实际 %+v", redo.RestoredFiles)
	}
	if data, _ := os.ReadFile(path); string(data) != changed {
		t.Fatalf("redo 后应回到改动后内容，实际 %q", data)
	}
	if redo.RevivedMessages != 1 {
		t.Fatalf("redo 应复活 1 条消息，实际 %d", redo.RevivedMessages)
	}
	if msgs, _ := store.GetMessages(id); len(msgs) != 2 {
		t.Fatalf("redo 后投影应恢复为 2 条，实际 %d", len(msgs))
	}
}

// TestRedoNoopWhenNothingToRedo 无 redo 记录时是空操作而非错误。
func TestRedoNoopWhenNothingToRedo(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	res, err := store.redoLastUndo(id)
	if err != nil {
		t.Fatalf("应返回空结果而非错误: %v", err)
	}
	if len(res.RestoredFiles) != 0 || res.RevivedMessages != 0 {
		t.Fatalf("应为空操作: %+v", res)
	}
}

// TestRedoRoundTripsNonUTF8BytesAndMode（审计 B3，2026-11-16）：
// redo 前像必须无损保留原始字节——修复前经 string + json.Marshal，
// 非 UTF-8 文件（此处 GBK 中文 + 非法 UTF-8 序列 0x80/0xFF）的非法字节被
// 替换为 U+FFFD，redo 恢复即永久乱码（undo 走 BLOB 无损、redo 有损的
// 口径分裂）。同时 redo 恢复应保留原始权限位（修复前硬编码 0644）。
func TestRedoRoundTripsNonUTF8BytesAndMode(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "gbk.dat")
	// GBK 编码的「快照」二字 + 非法 UTF-8 序列（0x80 单独出现、0xFF）
	original := []byte{'S', 'n', 'a', 'p', 0xC7, 0xE9, 0xB4, 0xC5, 0x80, 0xFF}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, path)

	changed := []byte("changed by tool")
	if err := os.WriteFile(path, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	// Windows 上 Perm() 恒为 0666（无 Unix 位），断言「模式往返一致」而非具体值
	wantRedoMode := fileModeOf(path)

	// ① undo：逐字节还原 + 权限回原值（BLOB 路径，已有覆盖）
	if _, err := store.undoTo(id, 1); err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, original) {
		t.Fatalf("undo 后应逐字节还原，实际 %x", data)
	}

	// ② redo：回到改动后内容——证明 redo 前像未被 string+JSON 破坏；
	//    权限应为 redo 记录里保存的原始位（修复前硬编码 0644）
	if _, err := store.redoLastUndo(id); err != nil {
		t.Fatalf("redoLastUndo: %v", err)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, changed) {
		t.Fatalf("redo 后应为改动内容（前像无损），实际 %x", data)
	}
	if mode := fileModeOf(path); mode != wantRedoMode {
		t.Fatalf("redo 后权限应保留原始位（B3），期望 %o 实际 %o", wantRedoMode, mode)
	}

	// ③ 再 undo：回到 original，仍逐字节无损 + 原权限
	if _, err := store.undoTo(id, 1); err != nil {
		t.Fatalf("undoTo#2: %v", err)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, original) {
		t.Fatalf("undo#2 后仍应逐字节还原，实际 %x", data)
	}
	if mode := fileModeOf(path); mode != wantRedoMode {
		t.Fatalf("undo#2 后权限应保留，期望 %o 实际 %o", wantRedoMode, mode)
	}
}

// TestUndoRedoUndoCycle undo→redo→再 undo 的完整环：
// redo 后必须能再次 undo，且文件**再次**被还原（不能因为快照行在第一次 undo 时
// 被消费就丢掉文件回滚能力——那样 undo/redo 就不是真正的逆操作对了）。
// 2026-11-11 实机验证时发现该环断裂（redo 后时间线 0 节点、再 undo 只回消息不回文件），
// 本测试钉住该语义，修复见 redoLastUndo 的快照重建。
func TestUndoRedoUndoCycle(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, path)
	changed := "changed-by-tool"
	if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}

	// ① undo：文件回 orig
	if _, err := store.undoTo(id, 1); err != nil {
		t.Fatalf("undoTo#1: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "orig" {
		t.Fatalf("undo#1 后应为 orig，实际 %q", data)
	}

	// ② redo：文件回 changed
	if _, err := store.redoLastUndo(id); err != nil {
		t.Fatalf("redoLastUndo: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != changed {
		t.Fatalf("redo 后应为 changed，实际 %q", data)
	}

	// ③ 再 undo：文件必须**再次**回到 orig（逆操作对的可重复性）
	res, err := store.undoTo(id, 1)
	if err != nil {
		t.Fatalf("undoTo#2: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "orig" {
		t.Fatalf("undo#2 后应为 orig（redo 必须重建可回滚状态），实际 %q；result=%+v", data, res)
	}

	// ④ 再 redo：仍应工作（环可继续）
	if _, err := store.redoLastUndo(id); err != nil {
		t.Fatalf("redoLastUndo#2: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != changed {
		t.Fatalf("redo#2 后应为 changed，实际 %q", data)
	}
}

// TestUndoSnapshotConsumedOnce 二次 undo 不应重复还原同一批（快照已消费）。
func TestUndoSnapshotConsumedOnce(t *testing.T) {
	store, id := newUndoHarness(t, 2)
	dir := t.TempDir()
	p0 := filepath.Join(dir, "a.txt")
	p1 := filepath.Join(dir, "b.txt")
	for _, p := range []string{p0, p1} {
		_ = os.WriteFile(p, []byte("old"), 0o644)
	}
	captureFile(t, store, id, dir, 0, p0)
	captureFile(t, store, id, dir, 1, p1)
	_ = os.WriteFile(p0, []byte("new0"), 0o644)
	_ = os.WriteFile(p1, []byte("new1"), 0o644)

	// 第一次：回到 keep=2 → 只还原 p1
	if _, err := store.undoTo(id, 2); err != nil {
		t.Fatalf("undoTo #1: %v", err)
	}
	// 第二次：回到 keep=0 → 只应还原 p0（p1 的快照已被消费）
	if _, err := store.undoTo(id, 0); err != nil {
		t.Fatalf("undoTo #2: %v", err)
	}
	if data, _ := os.ReadFile(p0); string(data) != "old" {
		t.Fatalf("p0 应被第二次 undo 还原，实际 %q", data)
	}
}

// TestUndoRejectedWhileStreaming ⑤ 生成中拒绝回滚。
func TestUndoRejectedWhileStreaming(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "hi", "", true)

	// 模拟正在生成（P4：按会话登记运行）
	runCtx, cancel := context.WithCancel(context.Background())
	if err := cs.runs.Begin(runCtx, id, cancel); err != nil {
		t.Fatalf("runs.Begin: %v", err)
	}
	if _, err := cs.UndoTo(id, 0); err == nil {
		t.Fatal("生成中应拒绝回滚")
	}
	if _, err := cs.RedoLastUndo(id); err == nil {
		t.Fatal("生成中应拒绝重做")
	}
	// 其它会话并行生成不影响本会话回滚（P4 的分会话语义）
	other := "other-session"
	otherCtx, otherCancel := context.WithCancel(context.Background())
	if err := cs.runs.Begin(otherCtx, other, otherCancel); err != nil {
		t.Fatalf("runs.Begin(other): %v", err)
	}
	cancel()
	cs.runs.End(id)

	// 本会话已停止 → 可回滚（即使 other 仍在跑）
	if _, err := cs.UndoTo(id, 0); err != nil {
		t.Fatalf("本会话停止后应可回滚（不受其它会话影响）: %v", err)
	}
	otherCancel()
	cs.runs.End(other)
}

// TestUndoBlocksBeginDuringRollback（审计 F1，2026-11-17）：
// 回滚临界区内 Begin 必须被拒绝——修复前 UndoTo 的 IsRunning 检查与回滚执行
// 之间，streamChat 的 Begin 可以插入（用户同时点「发送」与「回滚」），回滚会
// 与工具执行竞争。WithSessionSuspended 使检查与执行原子，双向互斥。
func TestUndoBlocksBeginDuringRollback(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "hi", "", true)

	// 在回滚临界区内并发尝试 Begin——必须被拒绝
	var beginErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		runCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		beginErr = cs.runs.Begin(runCtx, id, cancel)
	}()
	// 主 goroutine 立即进入回滚临界区（与 Begin 竞争）
	err = cs.runs.WithSessionSuspended(id, func() error {
		<-done // 等 Begin 尝试完成（此时它在临界区外或已被拒）
		return nil
	})
	if err != nil {
		t.Fatalf("WithSessionSuspended: %v", err)
	}
	<-done
	if beginErr == nil {
		t.Fatal("回滚临界区内 Begin 应被拒绝（F1：检查与执行原子化）")
	}
	// 临界区结束后 Begin 恢复可用
	runCtx2, cancel2 := context.WithCancel(context.Background())
	if err := cs.runs.Begin(runCtx2, id, cancel2); err != nil {
		t.Fatalf("临界区结束后 Begin 应可用: %v", err)
	}
	cs.runs.End(id)
}

// TestSnapshotIgnoresVendorDirs node_modules/.git 等目录不记录。
func TestSnapshotIgnoresVendorDirs(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	ignored := filepath.Join(dir, "node_modules", "pkg", "index.js")
	if err := os.MkdirAll(filepath.Dir(ignored), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ignored, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := NewSnapshotRecorder(store, id, dir, 0)
	if err := rec.Capture(ignored, true, []byte("v1"), 0o644); err != nil {
		t.Fatalf("Capture: %v", err)
	}
	// 未创建任何快照行（惰性 + 忽略）
	has, err := store.hasUndo(id)
	if err != nil {
		t.Fatalf("hasUndo: %v", err)
	}
	if has {
		t.Fatal("node_modules 内的文件不应被记录")
	}
}

// TestSnapshotOncePerTurn 同一 turn 内同一路径只记第一次前像。
func TestSnapshotOncePerTurn(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("v0"), 0o644)
	rec := NewSnapshotRecorder(store, id, dir, 0)

	// 第一次捕获 v0，第二次捕获 v1（应被忽略）
	if err := rec.Capture(path, true, []byte("v0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rec.Capture(path, true, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(path, []byte("final"), 0o644)

	if _, err := store.undoTo(id, 0); err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "v0" {
		t.Fatalf("应还原到**最早**前像 v0，实际 %q", data)
	}
}

// TestRestoreFileRejectsRelativePath 回滚路径必须是绝对路径（防越界写入）。
func TestRestoreFileRejectsRelativePath(t *testing.T) {
	if err := restoreFile("relative/path.txt", true, []byte("x"), 0o644); err == nil {
		t.Fatal("相对路径应被拒绝")
	}
}

// TestUndoStatus 状态查询反映可撤销/可重做。
func TestUndoStatus(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "hi", "", true)
	_ = store.AppendMessage(id, "assistant", "yo", "", false)

	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	_ = os.WriteFile(path, []byte("a"), 0o644)
	captureFile(t, store, id, dir, 0, path)
	_ = os.WriteFile(path, []byte("b"), 0o644)

	st, err := cs.UndoStatus(id)
	if err != nil {
		t.Fatalf("UndoStatus: %v", err)
	}
	if !st.CanUndo || st.CanRedo {
		t.Fatalf("应 canUndo=true canRedo=false，实际 %+v", st)
	}
	if _, err := cs.UndoTo(id, 1); err != nil {
		t.Fatalf("UndoTo: %v", err)
	}
	st2, err := cs.UndoStatus(id)
	if err != nil {
		t.Fatalf("UndoStatus after: %v", err)
	}
	if !st2.CanRedo {
		t.Fatalf("undo 后应 canRedo=true，实际 %+v", st2)
	}
}

// 确保 context 包被使用（UndoTo 走 ctx 注入路径）。
var _ = context.Background
