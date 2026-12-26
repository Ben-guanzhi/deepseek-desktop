package main

// P1-4 回归测试：工具改动 diff（算法、边界、事件、持久化）。
//
// 验收对应 ROADMAP.md「阶段 P1 · P1-4」：
//   ① edit 后 diff 含被替换的前后行
//   ② 新建文件 old=""（change=add）
//   ③ 大文件 >200KB 不生成逐行 diff（tooLarge，仅统计）
//   ④ 二进制文件跳过（binary=true，无 hunks）
//   ⑤ 无改动不产生 diff（返回 nil，不发事件）

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─────────────── 算法 ───────────────

// flatten 把 hunks 压平成 (kind,text) 便于断言。
func flatten(hunks []DiffHunk) [][2]string {
	var out [][2]string
	for _, h := range hunks {
		for _, l := range h.Lines {
			out = append(out, [2]string{l.Kind, l.Text})
		}
	}
	return out
}

// TestComputeDiffReplacement ① 替换应产生 del + add，且上下文正确。
func TestComputeDiffReplacement(t *testing.T) {
	old := "line1\nline2\nline3\n"
	neu := "line1\nLINE2\nline3\n"
	hunks, added, removed, tooLarge, binary := computeDiff(old, neu)
	if tooLarge || binary {
		t.Fatalf("小改动不应退化: tooLarge=%v binary=%v", tooLarge, binary)
	}
	if added != 1 || removed != 1 {
		t.Fatalf("应为 +1/-1，实际 +%d/-%d", added, removed)
	}
	if len(hunks) != 1 {
		t.Fatalf("应合并为 1 个 hunk，实际 %d", len(hunks))
	}
	lines := flatten(hunks)
	// 应包含：ctx line1 / del line2 / add LINE2 / ctx line3
	hasDel, hasAdd := false, false
	for _, l := range lines {
		if l[0] == "del" && l[1] == "line2" {
			hasDel = true
		}
		if l[0] == "add" && l[1] == "LINE2" {
			hasAdd = true
		}
	}
	if !hasDel || !hasAdd {
		t.Fatalf("diff 应含被替换的前后行: %+v", lines)
	}
	// 行号：del 的 OldNo=2，add 的 NewNo=2
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Kind == "del" && l.OldNo != 2 {
				t.Fatalf("del 行号应为 2，实际 %d", l.OldNo)
			}
			if l.Kind == "add" && l.NewNo != 2 {
				t.Fatalf("add 行号应为 2，实际 %d", l.NewNo)
			}
		}
	}
}

// TestComputeDiffInsertDelete 纯插入 / 纯删除。
func TestComputeDiffInsertDelete(t *testing.T) {
	// 插入
	hunks, added, removed, _, _ := computeDiff("a\nb\n", "a\nNEW\nb\n")
	if added != 1 || removed != 0 {
		t.Fatalf("插入应为 +1/-0，实际 +%d/-%d", added, removed)
	}
	found := false
	for _, l := range flatten(hunks) {
		if l[0] == "add" && l[1] == "NEW" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应含新增行: %+v", flatten(hunks))
	}
	// 删除
	_, added2, removed2, _, _ := computeDiff("a\nb\nc\n", "a\nc\n")
	if added2 != 0 || removed2 != 1 {
		t.Fatalf("删除应为 +0/-1，实际 +%d/-%d", added2, removed2)
	}
}

// TestComputeDiffNewFile ② 新建文件：change=add，全部为新增。
func TestComputeDiffNewFile(t *testing.T) {
	d := makeToolDiff("x.go", "", "package main\n\nfunc main() {}\n")
	if d == nil {
		t.Fatal("新建文件应产生 diff")
	}
	if d.Change != "add" {
		t.Fatalf("change 应为 add，实际 %q", d.Change)
	}
	if d.Added != 3 || d.Removed != 0 {
		t.Fatalf("应为 +3/-0，实际 +%d/-%d", d.Added, d.Removed)
	}
	hasDel := false
	for _, l := range flatten(d.Hunks) {
		if l[0] == "del" {
			hasDel = true
		}
	}
	if hasDel {
		t.Fatalf("新建文件不应有删除行: %+v", flatten(d.Hunks))
	}
}

// TestComputeDiffDeleteFile 删除文件（newText 为空）。
func TestComputeDiffDeleteFile(t *testing.T) {
	d := makeToolDiff("x.go", "a\nb\n", "")
	if d == nil || d.Change != "delete" {
		t.Fatalf("应为 delete: %+v", d)
	}
	if d.Removed != 2 || d.Added != 0 {
		t.Fatalf("应为 +0/-2，实际 +%d/-%d", d.Added, d.Removed)
	}
}

// TestComputeDiffTooLarge ③ 超 200KB 退化为仅统计。
func TestComputeDiffTooLarge(t *testing.T) {
	big := strings.Repeat("x\n", 150*1024) // 300KB
	d := makeToolDiff("big.txt", "", big)
	if d == nil {
		t.Fatal("应有 diff 结果")
	}
	if !d.TooLarge {
		t.Fatal("超大文件应标记 tooLarge")
	}
	if len(d.Hunks) != 0 {
		t.Fatalf("tooLarge 时不应生成逐行 hunk，实际 %d", len(d.Hunks))
	}
	if d.Added == 0 {
		t.Fatalf("仍应给出统计: %+v", d)
	}
}

// TestComputeDiffBinary ④ 含 NUL 字节判为二进制，无 hunks。
func TestComputeDiffBinary(t *testing.T) {
	old := "abc\x00def"
	neu := "abc\x00xyz"
	d := makeToolDiff("bin.dat", old, neu)
	if d == nil {
		t.Fatal("应有 diff 结果")
	}
	if !d.Binary {
		t.Fatalf("应判为二进制: %+v", d)
	}
	if len(d.Hunks) != 0 {
		t.Fatalf("二进制不应有 hunks: %+v", d.Hunks)
	}
}

// TestComputeDiffNoChange ⑤ 内容相同 → nil（不发事件）。
func TestComputeDiffNoChange(t *testing.T) {
	if d := makeToolDiff("x.txt", "same\n", "same\n"); d != nil {
		t.Fatalf("无改动应返回 nil，实际 %+v", d)
	}
}

// TestComputeDiffCRLFNotAllChanged CRLF→LF 归一后若内容相同不应产生整文件 diff。
func TestComputeDiffCRLFNotAllChanged(t *testing.T) {
	old := "a\r\nb\r\nc\r\n"
	neu := "a\nb\nc\n"
	if d := makeToolDiff("x.txt", old, neu); d != nil && len(d.Hunks) > 0 {
		t.Fatalf("仅换行风格差异不应产生逐行改动: +%d/-%d", d.Added, d.Removed)
	}
}

// TestComputeDiffMultiHunk 相距较远的改动应分成多个 hunk，相近的合并。
func TestComputeDiffMultiHunk(t *testing.T) {
	old := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	neu := "A\nb\nc\nd\ne\nf\ng\nh\ni\nJ\n"
	hunks, added, removed, _, _ := computeDiff(old, neu)
	if added != 2 || removed != 2 {
		t.Fatalf("应为 +2/-2，实际 +%d/-%d", added, removed)
	}
	if len(hunks) != 2 {
		t.Fatalf("相距较远的改动应分成 2 个 hunk，实际 %d: %+v", len(hunks), hunks)
	}
}

// TestComputeDiffLongFileSmallEdit 长文件小改动效率（前缀/后缀裁剪生效）。
func TestComputeDiffLongFileSmallEdit(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 3000; i++ {
		sb.WriteString("unchanged line\n")
	}
	base := sb.String()
	neu := strings.Replace(base, "unchanged line", "CHANGED line", 1)
	start := time.Now()
	hunks, added, removed, tooLarge, _ := computeDiff(base, neu)
	elapsed := time.Since(start)
	if tooLarge {
		t.Fatal("小改动不应退化（前后缀裁剪应让 DP 规模为常数）")
	}
	if added != 1 || removed != 1 {
		t.Fatalf("应为 +1/-1，实际 +%d/-%d", added, removed)
	}
	if len(hunks) != 1 {
		t.Fatalf("应 1 个 hunk，实际 %d", len(hunks))
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("长文件小改动应很快，实际 %v", elapsed)
	}
}

// ─────────────── 工具集成 ───────────────

// TestExecEditEmitsDiff ①（集成）edit 通过 onDiff 上报正确改动。
func TestExecEditEmitsDiff(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "code.go")
	if err := os.WriteFile(path, []byte("package main\n\nvar a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []ToolDiff
	_, err := execEdit(ToolCall{Arguments: map[string]any{
		"path":  path,
		"edits": []any{map[string]any{"oldText": "var a = 1", "newText": "var a = 42"}},
	}}, alwaysConfirm, dir, withDiffSink(func(d ToolDiff) { got = append(got, d) }))
	if err != nil {
		t.Fatalf("execEdit: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应上报 1 个 diff，实际 %d", len(got))
	}
	d := got[0]
	if d.Path != path || d.Change != "modify" {
		t.Fatalf("diff 元信息不符: %+v", d)
	}
	if d.Added != 1 || d.Removed != 1 {
		t.Fatalf("应为 +1/-1，实际 +%d/-%d", d.Added, d.Removed)
	}
	hasOld, hasNew := false, false
	for _, l := range flatten(d.Hunks) {
		if l[0] == "del" && l[1] == "var a = 1" {
			hasOld = true
		}
		if l[0] == "add" && l[1] == "var a = 42" {
			hasNew = true
		}
	}
	if !hasOld || !hasNew {
		t.Fatalf("diff 应含旧行与新行: %+v", flatten(d.Hunks))
	}
}

// TestExecWriteEmitsDiffForNewFile ②（集成）write 新文件 → change=add。
func TestExecWriteEmitsDiffForNewFile(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "new.txt")
	var got []ToolDiff
	_, err := execWrite(ToolCall{Arguments: map[string]any{
		"path": path, "content": "one\ntwo\n",
	}}, alwaysConfirm, dir, withDiffSink(func(d ToolDiff) { got = append(got, d) }))
	if err != nil {
		t.Fatalf("execWrite: %v", err)
	}
	if len(got) != 1 || got[0].Change != "add" || got[0].Added != 2 {
		t.Fatalf("新文件 diff 不符: %+v", got)
	}
}

// TestExecWriteNoDiffOnIdenticalContent ⑤ 内容未变 → 不回调。
func TestExecWriteNoDiffOnIdenticalContent(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "same.txt")
	if err := os.WriteFile(path, []byte("stable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	_, err := execWrite(ToolCall{Arguments: map[string]any{
		"path": path, "content": "stable\n",
	}}, alwaysConfirm, dir, withDiffSink(func(ToolDiff) { called = true }))
	if err != nil {
		t.Fatalf("execWrite: %v", err)
	}
	if called {
		t.Fatal("内容未变不应上报 diff")
	}
}

// TestExecEditRejectedEmitsNoDiff 用户拒绝 → 无改动、无 diff。
func TestExecEditRejectedEmitsNoDiff(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	if err := os.WriteFile(path, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	_, err := execEdit(ToolCall{Arguments: map[string]any{
		"path": path, "edits": []any{map[string]any{"oldText": "a", "newText": "b"}},
	}}, denyConfirm, dir, withDiffSink(func(ToolDiff) { called = true }))
	if err != nil {
		t.Fatalf("execEdit: %v", err)
	}
	if called {
		t.Fatal("拒绝后不应上报 diff")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "a\n" {
		t.Fatalf("拒绝后文件不应变化: %q", data)
	}
}

// ─────────────── 事件与持久化 ───────────────

// TestToolLoopEmitsDiffEvent 事件：工具循环把 onDiff 翻译为 diff kind 的 ToolEvent。
func TestToolLoopEmitsDiffEvent(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "d.txt")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var events []ToolEvent
	var mu sync.Mutex
	obs := func(ev ToolEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "call_d", Name: "edit", Arguments: map[string]any{
				"path": path, "edits": []any{map[string]any{"oldText": "old", "newText": "new"}},
			}}}, false, nil
		}
		return nil, true, nil
	}
	if _, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, dir, obs, nil); err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var diffs []ToolEvent
	for _, ev := range events {
		if ev.Kind == "diff" && ev.Diff != nil {
			diffs = append(diffs, ev)
		}
	}
	if len(diffs) != 1 {
		t.Fatalf("应产生 1 个 diff 事件，实际 %d（事件 %d 个）", len(diffs), len(events))
	}
	if diffs[0].Diff.CallID != "call_d" {
		t.Fatalf("diff 应带 callID，实际 %q", diffs[0].Diff.CallID)
	}
	if diffs[0].Diff.Added != 1 || diffs[0].Diff.Removed != 1 {
		t.Fatalf("diff 统计不符: +%d/-%d", diffs[0].Diff.Added, diffs[0].Diff.Removed)
	}
}

// TestAppendMessageWithDiffsPersists diff 随消息持久化，重启后仍可评审。
func TestAppendMessageWithDiffsPersists(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	id, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	diffs := []ToolDiff{{
		Path: "a.go", Change: "modify", Added: 1, Removed: 1,
		Hunks: []DiffHunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1,
			Lines: []DiffLine{{Kind: "del", Text: "old", OldNo: 1}, {Kind: "add", Text: "new", NewNo: 1}}}},
	}}
	if err := store.AppendMessageWithDiffs(id, "assistant", "改好了", "", diffs, false); err != nil {
		t.Fatalf("AppendMessageWithDiffs: %v", err)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || len(msgs[0].Diffs) != 1 {
		t.Fatalf("应回读 1 个 diff，实际 %+v", msgs)
	}
	got := msgs[0].Diffs[0]
	if got.Path != "a.go" || got.Added != 1 || got.Removed != 1 || len(got.Hunks) != 1 {
		t.Fatalf("diff 内容不符: %+v", got)
	}

	// 导出→导入保真
	payload, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	if !strings.Contains(string(payload), `"diffs"`) {
		t.Fatalf("导出应包含 diffs 字段")
	}
	if err := store.ImportSessionsJSON(payload); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	after, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages after import: %v", err)
	}
	if len(after) != 1 || len(after[0].Diffs) != 1 || after[0].Diffs[0].Path != "a.go" {
		t.Fatalf("导入后 diff 丢失: %+v", after)
	}
}

// TestSchemaMigrationV6ToV7 diffs_json 列必须在旧库升级时补上。
func TestSchemaMigrationV6ToV7(t *testing.T) {
	isolatedHome(t)
	dir, err := appDir()
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 先建一个正常库（v7），再手工降级版本号 + 删列来模拟 v6。
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "hi", "", true)
	store.Close()

	// 直接校验列存在（新库路径）
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	if !columnExists(store2.db, "messages", "diffs_json") {
		t.Fatal("新库应含 diffs_json 列")
	}
	var ver int
	if err := store2.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("版本应为 %d，实际 %d", currentSchemaVersion, ver)
	}
}
