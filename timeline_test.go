package main

// P5-3 回归测试：撤销栈时间线（undoTimeline）。
//
// 验收对应 ROADMAP.md「阶段 P5 · P5-3 撤销栈可视化」：
//   ① 无快照/无 redo 的会话返回空时间线（不是错误）
//   ② snapshot 节点按时间升序编号，Turn/Keep/文件集/字节/摘要正确
//   ③ 一键回滚不变量：节点 Keep 传给 planUndo 恰能回滚该节点（不多不少）
//   ④ redo 节点 = 撤销栈上的可重做点（只读，附被复活消息数），redo 后离开时间线
//   ⑤ snapshot 与 redo 按 created_at 合并排序
//   ⑥ 长摘要按 rune 截断（中文不乱码）
//   ⑦ 节点数上限截断
//   ⑧ 空 redo 文件列表不产生节点（redo 记录本身可能无文件）

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// timelineOf 便捷调用。
func timelineOf(t *testing.T, store *SessionStore, sessionID string) []UndoTimelineNode {
	t.Helper()
	nodes, err := store.undoTimeline(sessionID)
	if err != nil {
		t.Fatalf("undoTimeline: %v", err)
	}
	return nodes
}

// TestUndoTimelineEmpty ① 空会话 → 空时间线。
func TestUndoTimelineEmpty(t *testing.T) {
	store, id := newUndoHarness(t, 0)
	nodes := timelineOf(t, store, id)
	if len(nodes) != 0 {
		t.Fatalf("空会话应无节点，实际 %d", len(nodes))
	}
}

// TestUndoTimelineSnapshotNodes ② snapshot 节点字段与排序。
func TestUndoTimelineSnapshotNodes(t *testing.T) {
	store, id := newUndoHarness(t, 2)
	dir := t.TempDir()
	p0 := filepath.Join(dir, "a.txt")
	p1 := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(p0, []byte("v0"), 0o644)
	_ = os.WriteFile(p1, []byte("v1"), 0o644)

	// turn 0 改动 a.txt；turn 1 改动 b.txt（两个独立记录器）
	captureFile(t, store, id, dir, 0, p0)
	captureFile(t, store, id, dir, 1, p1)

	nodes := timelineOf(t, store, id)
	if len(nodes) != 2 {
		t.Fatalf("应有两个 snapshot 节点，实际 %d", len(nodes))
	}
	for i, n := range nodes {
		if n.Kind != "snapshot" {
			t.Fatalf("节点 %d kind=%q，应为 snapshot", i, n.Kind)
		}
		if n.Seq != i+1 {
			t.Fatalf("节点 %d Seq=%d，应为 %d", i, n.Seq, i+1)
		}
		if n.Turn != i {
			t.Fatalf("节点 %d Turn=%d，应为 %d", i, n.Turn, i)
		}
		if !n.Rollbackable {
			t.Fatalf("节点 %d 应可回滚", i)
		}
	}
	// turn 0 对应可见消息下标 1（user 在下标 0）
	if nodes[0].Keep != 1 {
		t.Fatalf("turn0 Keep=%d，应为 1", nodes[0].Keep)
	}
	if nodes[1].Keep != 3 {
		t.Fatalf("turn1 Keep=%d，应为 3", nodes[1].Keep)
	}
	if nodes[0].FileCount != 1 || nodes[0].Files[0].Path != p0 || nodes[0].Files[0].Action != "restore" {
		t.Fatalf("节点0文件不符: %+v", nodes[0].Files)
	}
	if nodes[0].TotalBytes != 2 {
		t.Fatalf("节点0 TotalBytes=%d，应为 2", nodes[0].TotalBytes)
	}
	if nodes[0].Title != "问题" {
		t.Fatalf("节点0 Title=%q，应为该轮用户提问", nodes[0].Title)
	}
	if !strings.Contains(nodes[0].MessageSnippet, "回答") {
		t.Fatalf("节点0 摘要应含 assistant 回复，实际 %q", nodes[0].MessageSnippet)
	}
	if nodes[1].Files[0].Path != p1 {
		t.Fatalf("节点1 文件应是 b.txt: %+v", nodes[1].Files)
	}
}

// TestUndoTimelineKeepRollsBackExactly ③ 一键回滚不变量。
func TestUndoTimelineKeepRollsBackExactly(t *testing.T) {
	store, id := newUndoHarness(t, 3)
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "t0.txt"),
		filepath.Join(dir, "t1.txt"),
		filepath.Join(dir, "t2.txt"),
	}
	for i, p := range paths {
		_ = os.WriteFile(p, []byte("v"+string(rune('0'+i))), 0o644)
		captureFile(t, store, id, dir, i, p)
	}
	nodes := timelineOf(t, store, id)
	if len(nodes) != 3 {
		t.Fatalf("应有 3 个节点，实际 %d", len(nodes))
	}

	// 逐个验证：用节点的 Keep 调 planUndo，应恰好回滚到该节点（含其后）
	for _, n := range nodes {
		preview, snapIDs, err := store.planUndo(id, n.Keep)
		if err != nil {
			t.Fatalf("planUndo(%d): %v", n.Keep, err)
		}
		if len(snapIDs) == 0 {
			t.Fatalf("节点 turn=%d Keep=%d 应有可回滚快照", n.Turn, n.Keep)
		}
		// 回滚目标集合必须以本节点为最早 turn（不包含更早的节点）
		earliest := -1
		for _, id := range snapIDs {
			var turn int
			if err := store.db.QueryRow(`SELECT turn FROM snapshots WHERE id=?`, id).Scan(&turn); err != nil {
				t.Fatalf("查 turn: %v", err)
			}
			if earliest < 0 || turn < earliest {
				earliest = turn
			}
		}
		if earliest != n.Turn {
			t.Fatalf("节点 turn=%d 的回滚最早 turn=%d，应相等", n.Turn, earliest)
		}
		if preview == nil || len(preview.Files) == 0 {
			t.Fatalf("节点 turn=%d 预览不应为空", n.Turn)
		}
	}
}

// TestUndoTimelineRedoNode ④ redo 节点 = 撤销栈上的可重做点（只读 + 复活消息数）。
//
// 语义（2026-11-11 修订）：undo 消费快照、redo 消费 redo 记录，但 redo 会**重建快照行**
// （redoLastUndo 的快照重建）——因为 redo 之后的状态（模型改了文件）必须再次可回滚，
// 否则 undo→redo→再 undo 只回消息不回文件，undo/redo 就不是可重复的逆操作对。
// 因此 redo 后时间线不是空，而是一个「重建的 snapshot 节点」。
func TestUndoTimelineRedoNode(t *testing.T) {
	store, id := newUndoHarness(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "x.txt")
	_ = os.WriteFile(path, []byte("a"), 0o644)
	captureFile(t, store, id, dir, 0, path)
	_ = os.WriteFile(path, []byte("b"), 0o644)

	// undo 前：快照节点可回滚
	pre := timelineOf(t, store, id)
	if len(pre) != 1 || pre[0].Kind != "snapshot" || !pre[0].Rollbackable {
		t.Fatalf("undo 前应有一个可回滚 snapshot 节点: %+v", pre)
	}
	if pre[0].Keep != 1 {
		t.Fatalf("快照节点 Keep=%d，应为 1", pre[0].Keep)
	}

	// undo（丢弃 turn 0 的 assistant）→ 快照被消费，时间线只剩 redo 节点
	if _, err := store.undoTo(id, 1); err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	nodes := timelineOf(t, store, id)
	if len(nodes) != 1 {
		t.Fatalf("undo 后应只剩 1 个 redo 节点，实际 %d", len(nodes))
	}
	n := nodes[0]
	if n.Kind != "redo" {
		t.Fatalf("节点 kind=%q，应为 redo", n.Kind)
	}
	if n.Rollbackable {
		t.Fatal("redo 节点不可回滚")
	}
	if n.Keep != -1 || n.Turn != -1 {
		t.Fatalf("redo 节点 Turn/Keep 应为 -1: %d/%d", n.Turn, n.Keep)
	}
	if n.ReviveMessages != 1 {
		t.Fatalf("redo 节点应含复活消息数 1，实际 %d", n.ReviveMessages)
	}
	if n.FileCount != 1 {
		t.Fatalf("redo 节点应含 1 个文件，实际 %d", n.FileCount)
	}

	// redo → 消费 redo 记录，但**重建快照行** → 时间线回到一个可回滚的 snapshot 节点
	res, err := store.redoLastUndo(id)
	if err != nil {
		t.Fatalf("redoLastUndo: %v", err)
	}
	if res.RevivedMessages != 1 {
		t.Fatalf("应复活 1 条消息，实际 %d", res.RevivedMessages)
	}
	after := timelineOf(t, store, id)
	if len(after) != 1 {
		t.Fatalf("redo 后应有 1 个重建的 snapshot 节点，实际 %d", len(after))
	}
	sn := after[0]
	if sn.Kind != "snapshot" || !sn.Rollbackable {
		t.Fatalf("redo 后应为可回滚 snapshot 节点: %+v", sn)
	}
	if sn.FileCount != 1 {
		t.Fatalf("重建节点应含 1 个文件，实际 %d", sn.FileCount)
	}
}

// TestUndoTimelineSnapshotRemainsAfterPartialUndo 撤销栈只消费「边界之后」的快照。
func TestUndoTimelineSnapshotRemainsAfterPartialUndo(t *testing.T) {
	store, id := newUndoHarness(t, 3)
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		p := filepath.Join(dir, "f.txt")
		_ = os.WriteFile(p, []byte("v"), 0o644)
		captureFile(t, store, id, dir, i, p)
	}
	// 只回滚最后一个 turn（keep=5 → 丢弃第 3 条 assistant）
	if _, err := store.undoTo(id, 5); err != nil {
		t.Fatalf("undoTo: %v", err)
	}
	nodes := timelineOf(t, store, id)
	if len(nodes) != 3 {
		t.Fatalf("应剩 3 个节点（2 snapshot + 1 redo），实际 %d", len(nodes))
	}
	snaps := 0
	redos := 0
	for _, n := range nodes {
		switch n.Kind {
		case "snapshot":
			snaps++
		case "redo":
			redos++
		}
	}
	if snaps != 2 || redos != 1 {
		t.Fatalf("应 2 snapshot + 1 redo，实际 %d/%d", snaps, redos)
	}
	// 剩下的两个快照都仍可回滚
	for _, n := range nodes {
		if n.Kind == "snapshot" && !n.Rollbackable {
			t.Fatalf("未被消费的快照应可回滚: %+v", n)
		}
	}
}

// TestUndoTimelineMergesByTime ⑤ snapshot 与 redo 按 created_at 合并。
func TestUndoTimelineMergesByTime(t *testing.T) {
	store, id := newUndoHarness(t, 2)
	dir := t.TempDir()
	p0 := filepath.Join(dir, "a.txt")
	p1 := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(p0, []byte("v0"), 0o644)
	_ = os.WriteFile(p1, []byte("v1"), 0o644)
	captureFile(t, store, id, dir, 0, p0)
	captureFile(t, store, id, dir, 1, p1)

	// 手工插入一个 redo 记录，created_at 落在两个快照之间
	if _, err := store.db.Exec(
		`INSERT INTO redos (session_id, files_json, messages_json, created_at) VALUES (?, '[]', '[]', ?)`,
		id, time.Now().UnixMilli()+5,
	); err != nil {
		t.Fatalf("插 redo: %v", err)
	}
	// 把第二个快照的时间推到 redo 之后
	if _, err := store.db.Exec(`UPDATE snapshots SET created_at=? WHERE turn=1`, time.Now().UnixMilli()+10); err != nil {
		t.Fatalf("改快照时间: %v", err)
	}

	nodes := timelineOf(t, store, id)
	if len(nodes) != 3 {
		t.Fatalf("应 3 个节点，实际 %d", len(nodes))
	}
	if nodes[0].Kind != "snapshot" || nodes[1].Kind != "redo" || nodes[2].Kind != "snapshot" {
		t.Fatalf("排序不符: %s, %s, %s", nodes[0].Kind, nodes[1].Kind, nodes[2].Kind)
	}
}

// TestUndoTimelineTruncatesRunes ⑥ 长摘要按 rune 截断（中文不破坏）。
func TestUndoTimelineTruncatesRunes(t *testing.T) {
	store, id := newUndoHarness(t, 0)
	dir := t.TempDir()
	path := filepath.Join(dir, "z.txt")
	_ = os.WriteFile(path, []byte("data"), 0o644)
	if err := store.AppendMessage(id, "user", "问题", "", false); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("中", 400)
	if err := store.AppendMessage(id, "assistant", long, "", false); err != nil {
		t.Fatal(err)
	}
	captureFile(t, store, id, dir, 0, path)

	nodes := timelineOf(t, store, id)
	if len(nodes) != 1 {
		t.Fatalf("应 1 个节点，实际 %d", len(nodes))
	}
	got := nodes[0].MessageSnippet
	if len([]rune(got)) != undoTimelineSnippetRunes {
		t.Fatalf("摘要应截断到 %d rune，实际 %d", undoTimelineSnippetRunes, len([]rune(got)))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("截断应以 … 结尾，实际 %q", got)
	}
	// 截断不得产生半个汉字（UTF-8 无效序列）
	if !utf8.ValidString(got) {
		t.Fatal("截断结果不是合法 UTF-8")
	}
}

// TestUndoTimelineMaxNodes ⑦ 节点数上限。
func TestUndoTimelineMaxNodes(t *testing.T) {
	store, id := newUndoHarness(t, undoTimelineMaxNodes+5)
	dir := t.TempDir()
	for i := 0; i < undoTimelineMaxNodes+5; i++ {
		p := filepath.Join(dir, "f.txt")
		_ = os.WriteFile(p, []byte("v"), 0o644)
		captureFile(t, store, id, dir, i, p)
	}
	nodes := timelineOf(t, store, id)
	if len(nodes) != undoTimelineMaxNodes {
		t.Fatalf("节点应截断到 %d，实际 %d", undoTimelineMaxNodes, len(nodes))
	}
	if nodes[0].Seq != 1 || nodes[len(nodes)-1].Seq != undoTimelineMaxNodes {
		t.Fatalf("Seq 应连续: first=%d last=%d", nodes[0].Seq, nodes[len(nodes)-1].Seq)
	}
}

// TestUndoTimelineWailsBinding ChatService 绑定入口与 store 一致。
func TestUndoTimelineWailsBinding(t *testing.T) {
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
	dir := t.TempDir()
	p := filepath.Join(dir, "w.txt")
	_ = os.WriteFile(p, []byte("a"), 0o644)
	captureFile(t, store, id, dir, 0, p)

	nodes, err := cs.UndoTimeline(id)
	if err != nil {
		t.Fatalf("UndoTimeline: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Rollbackable {
		t.Fatalf("绑定入口应返回 1 个可回滚节点: %+v", nodes)
	}
}
