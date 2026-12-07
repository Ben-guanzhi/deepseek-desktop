package main

// P0-1 回归测试：会话树（id/parent_id）与 append-only 的 context_edit。
//
// 验收对应 ROADMAP.md「阶段 P0 · P0-1」：
//   ① 编辑后原始内容不变、投影输出新内容
//   ② 删除后投影无该条、raw 仍有该条
//   ③ 同一目标多次编辑以最新为准
//   ④ 导出/导入保留 parent_id/entry_type/target_id/replacement
//   ⑤ v4→v5 迁移自动完成且旧数据 parent_id 线性串联

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTreeStore 建一个隔离的 store，供本文件测试复用。
func newTreeStore(t *testing.T) (*SessionStore, string) {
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
	return store, id
}

// TestContextEditAppendOnly 编辑是 append-only：raw 保留原文，投影显示新文。
func TestContextEditAppendOnly(t *testing.T) {
	store, id := newTreeStore(t)
	if err := store.AppendMessage(id, "user", "原始内容", "", true); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := store.EditMessage(id, 0, "修改后的内容"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}

	// 投影：新内容
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "修改后的内容" {
		t.Fatalf("投影应为新内容，实际 %+v", msgs)
	}

	// 原始历史：旧内容仍在，且追加了一条 context_edit
	raw, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(raw) != 2 {
		t.Fatalf("raw 应有 2 个条目（消息 + 改写），实际 %d", len(raw))
	}
	if raw[0].EntryType != EntryMessage || raw[0].Content != "原始内容" {
		t.Fatalf("原始行必须保持不变，实际 %+v", raw[0])
	}
	if raw[1].EntryType != EntryContextEdit {
		t.Fatalf("第二行应为 context_edit，实际 %q", raw[1].EntryType)
	}
	if raw[1].TargetID != raw[0].UID {
		t.Fatalf("改写目标应为消息 uid；target=%q want=%q", raw[1].TargetID, raw[0].UID)
	}
	if raw[1].Replacement == nil || *raw[1].Replacement != "修改后的内容" {
		t.Fatalf("改写内容不符: %+v", raw[1].Replacement)
	}
}

// TestDeleteMessageOmitsFromContext 删除 = 追加 omission，投影消失但 raw 保留。
func TestDeleteMessageOmitsFromContext(t *testing.T) {
	store, id := newTreeStore(t)
	for _, c := range []string{"第一条", "第二条"} {
		if err := store.AppendMessage(id, "user", c, "", false); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	if err := store.DeleteMessage(id, 0); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "第二条" {
		t.Fatalf("投影应只剩第二条，实际 %+v", msgs)
	}

	raw, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(raw) != 3 {
		t.Fatalf("raw 应为 3（2 消息 + 1 omission），实际 %d", len(raw))
	}
	if raw[0].Content != "第一条" {
		t.Fatalf("被省略的消息原始内容必须保留，实际 %q", raw[0].Content)
	}
	omit := raw[2]
	if omit.EntryType != EntryContextEdit || omit.Replacement != nil {
		t.Fatalf("删除应记录为 replacement=NULL 的 context_edit，实际 %+v", omit)
	}

	// FTS 跟随投影：省略后不应被搜到。
	res, err := store.SearchMessages("第一条", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("已省略的消息不应出现在搜索结果，实际 %d 条", len(res))
	}
	// 未省略的仍可搜到。
	res, err = store.SearchMessages("第二条", 10, 0)
	if err != nil || len(res) != 1 {
		t.Fatalf("第二条应可搜到，实际 %d (err=%v)", len(res), err)
	}
}

// TestLatestContextEditWins 同一目标多次编辑，以最新一条为准。
func TestLatestContextEditWins(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "v0", "", true)
	if err := store.EditMessage(id, 0, "v1"); err != nil {
		t.Fatalf("EditMessage v1: %v", err)
	}
	if err := store.EditMessage(id, 0, "v2"); err != nil {
		t.Fatalf("EditMessage v2: %v", err)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "v2" {
		t.Fatalf("最新编辑应胜出，实际 %+v", msgs)
	}
	raw, _ := store.GetMessagesRaw(id)
	if len(raw) != 3 {
		t.Fatalf("raw 应为 3（原消息 + 2 次改写），实际 %d", len(raw))
	}
}

// TestDeleteThenEditIndexShift 删除后索引按投影位移：原第 2 条变成第 0 条。
func TestDeleteThenEditIndexShift(t *testing.T) {
	store, id := newTreeStore(t)
	for _, c := range []string{"A", "B", "C"} {
		_ = store.AppendMessage(id, "user", c, "", false)
	}
	if err := store.DeleteMessage(id, 0); err != nil { // 删 A
		t.Fatalf("DeleteMessage: %v", err)
	}
	if err := store.EditMessage(id, 0, "B-edited"); err != nil { // 现在第 0 条是 B
		t.Fatalf("EditMessage: %v", err)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("投影应为 2 条，实际 %d", len(msgs))
	}
	if msgs[0].Content != "B-edited" {
		t.Fatalf("第 0 条应为 B 的编辑结果，实际 %q", msgs[0].Content)
	}
	if msgs[1].Content != "C" {
		t.Fatalf("第 1 条应仍为 C，实际 %q", msgs[1].Content)
	}
	// 原始 A 未被误改
	raw, _ := store.GetMessagesRaw(id)
	if raw[0].Content != "A" || raw[1].Content != "B" {
		t.Fatalf("原始条目不应被改写: %q / %q", raw[0].Content, raw[1].Content)
	}
}

// TestExportImportPreservesTree 导出/导入必须保留树与改写关系。
func TestExportImportPreservesTree(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "保留我", "", true)
	_ = store.AppendMessage(id, "assistant", "要删掉的", "", false)
	// 编辑 user（投影 index 0）
	if err := store.EditMessage(id, 0, "改过的"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}
	// 删除 assistant（编辑不影响它在投影中的下标，仍是 index 1）
	if err := store.DeleteMessage(id, 1); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}

	before, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(before) != 1 || before[0].Content != "改过的" {
		t.Fatalf("前置条件不符（应只剩被编辑的 user）: %+v", before)
	}
	beforeRaw, _ := store.GetMessagesRaw(id)

	payload, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	// 导出物必须含 context_edit 条目（解析而非字符串匹配：导出是 MarshalIndent）。
	var exported []struct {
		Messages []exportedMessage `json:"messages"`
	}
	if err := json.Unmarshal(payload, &exported); err != nil {
		t.Fatalf("导出 JSON 解析失败: %v", err)
	}
	edits := 0
	for _, m := range exported[0].Messages {
		if m.EntryType == EntryContextEdit {
			edits++
		}
	}
	if edits != 2 {
		t.Fatalf("导出应含 2 条 context_edit（1 替换 + 1 省略），实际 %d", edits)
	}

	if err := store.ImportSessionsJSON(payload); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}

	after, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages after import: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("导入后投影条数变化: before=%d after=%d", len(before), len(after))
	}
	for i := range before {
		if after[i].Content != before[i].Content || after[i].Role != before[i].Role {
			t.Fatalf("第 %d 条投影不一致: before=%+v after=%+v", i, before[i], after[i])
		}
	}

	afterRaw, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw after import: %v", err)
	}
	if len(afterRaw) != len(beforeRaw) {
		t.Fatalf("导入后原始条目数变化: before=%d after=%d", len(beforeRaw), len(afterRaw))
	}
	// parent 链与 entry_type 保真（uid 由导出带入，应完全一致）
	for i := range beforeRaw {
		if afterRaw[i].EntryType != beforeRaw[i].EntryType {
			t.Fatalf("第 %d 条 entryType 变化: %q → %q", i, beforeRaw[i].EntryType, afterRaw[i].EntryType)
		}
		if afterRaw[i].UID != beforeRaw[i].UID {
			t.Fatalf("第 %d 条 uid 变化: %q → %q", i, beforeRaw[i].UID, afterRaw[i].UID)
		}
		if afterRaw[i].ParentID != beforeRaw[i].ParentID {
			t.Fatalf("第 %d 条 parent 变化: %q → %q", i, beforeRaw[i].ParentID, afterRaw[i].ParentID)
		}
	}
	// context_edit 的 target 必须仍指向同一会话内的消息
	if !hasValidEditTarget(afterRaw) {
		t.Fatalf("导入后 context_edit 的 target 解析失败")
	}
}

// hasValidEditTarget 校验每条 context_edit 的 target_id 都能在同会话内找到。
func hasValidEditTarget(entries []StoredEntry) bool {
	uids := make(map[string]bool, len(entries))
	for _, e := range entries {
		uids[e.UID] = true
	}
	for _, e := range entries {
		if e.EntryType == EntryContextEdit && !uids[e.TargetID] {
			return false
		}
	}
	return true
}

// TestSchemaMigrationV4ToV5TreeBackfill v4 库升级后版本为 5，旧消息线性串联。
func TestSchemaMigrationV4ToV5TreeBackfill(t *testing.T) {
	isolatedHome(t)
	dir, err := appDir()
	if err != nil {
		t.Fatalf("appDir: %v", err)
	}
	dir = filepath.Join(dir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dbPath := filepath.Join(dir, "sessions.db")
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// 手工构造 v4 架构：有 attachments，但**没有** uid/parent_id/entry_type/target_id/replacement。
	v4Schema := `
CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '新对话', pinned INTEGER NOT NULL DEFAULT 0,
    workspace_id TEXT, archived INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE workspaces (id TEXT PRIMARY KEY, name TEXT NOT NULL, path TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL,
    content TEXT NOT NULL, reasoning TEXT, attachments TEXT, created_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE);
CREATE INDEX idx_messages_session ON messages(session_id, id);
CREATE VIRTUAL TABLE messages_fts USING fts5(content, session_id, role, tokenize='trigram');
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
CREATE TABLE app_config (key TEXT PRIMARY KEY, value TEXT NOT NULL);`
	for _, stmt := range strings.Split(v4Schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("v4 schema %q: %v", stmt, err)
		}
	}
	now := int64(1000)
	_, _ = db.Exec("INSERT INTO schema_version (version) VALUES (4)")
	_, _ = db.Exec("INSERT INTO workspaces (id,name,path,created_at,updated_at) VALUES (?,?,?,?,?)",
		defaultWorkspaceID, "默认工作区", "", now, now)
	_, _ = db.Exec("INSERT INTO sessions (id,title,pinned,workspace_id,archived,created_at,updated_at) VALUES ('s1','t',0,?,0,?,?)",
		defaultWorkspaceID, now, now)
	for i, c := range []string{"m1", "m2", "m3"} {
		_, _ = db.Exec("INSERT INTO messages (session_id, role, content, reasoning, created_at) VALUES ('s1','user',?,?,?)",
			c, "", now+int64(i))
	}
	_, _ = db.Exec("INSERT INTO messages_fts(rowid, content, session_id, role) SELECT id, content, session_id, role FROM messages")
	db.Close()

	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("migrated open: %v", err)
	}
	defer store.Close()

	var ver int
	if err := store.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本 = %d，期望 %d", ver, currentSchemaVersion)
	}

	entries, err := store.GetMessagesRaw("s1")
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("迁移后应有 3 条，实际 %d", len(entries))
	}
	// uid 必须补全，且 parent 线性串联成单链
	for i, e := range entries {
		if e.UID == "" {
			t.Fatalf("第 %d 条 uid 未回填", i)
		}
		if e.EntryType != EntryMessage {
			t.Fatalf("第 %d 条 entry_type 应为 message，实际 %q", i, e.EntryType)
		}
		wantParent := ""
		if i > 0 {
			wantParent = entries[i-1].UID
		}
		if e.ParentID != wantParent {
			t.Fatalf("第 %d 条 parent=%q，期望 %q", i, e.ParentID, wantParent)
		}
	}
	// 迁移后投影仍能正常构建
	msgs, err := store.GetMessages("s1")
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 3 || msgs[0].Content != "m1" || msgs[2].Content != "m3" {
		t.Fatalf("迁移后投影不符: %+v", msgs)
	}
	// 树字段索引存在（旧库升级路径不能报 no such column）
	if err := ensureEntryIndexes(store.db); err != nil {
		t.Fatalf("ensureEntryIndexes: %v", err)
	}
}

// TestBackfillIdempotent 重复回填不应改变已存在的 uid/parent。
func TestBackfillIdempotent(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "a", "", false)
	_ = store.AppendMessage(id, "assistant", "b", "", false)

	before, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := backfillEntryTree(store.db); err != nil {
			t.Fatalf("backfillEntryTree #%d: %v", i, err)
		}
	}
	after, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("条目数变化: %d → %d", len(before), len(after))
	}
	for i := range before {
		if after[i].UID != before[i].UID || after[i].ParentID != before[i].ParentID {
			t.Fatalf("第 %d 条树字段被回填改动: %+v → %+v", i, before[i], after[i])
		}
	}
}

// TestActiveBranchToleratesDanglingParent parent 指向不存在条目时按根处理，不报错。
func TestActiveBranchToleratesDanglingParent(t *testing.T) {
	entries := []StoredEntry{
		{ID: 1, UID: "u1", ParentID: "", EntryType: EntryMessage, Content: "a"},
		{ID: 2, UID: "u2", ParentID: "missing-uid", EntryType: EntryMessage, Content: "b"},
	}
	branch := activeBranch(entries, "u2")
	// 从 leaf=u2 回溯，parent 不存在 → 停在 u2，路径只有 1 条，不应 panic。
	if len(branch) != 1 || branch[0].UID != "u2" {
		t.Fatalf("悬空 parent 应安全截断，实际 %+v", branch)
	}
}

// TestActiveBranchFromEarlierLeaf 从中间条目回溯，得到「根 → 该叶子」而非整条链。
// 这是分支（P6 /tree）的核心语义：切到任意叶子即切到对应分支。
func TestActiveBranchFromEarlierLeaf(t *testing.T) {
	entries := []StoredEntry{
		{ID: 1, UID: "u1", ParentID: "", EntryType: EntryMessage, Content: "a"},
		{ID: 2, UID: "u2", ParentID: "u1", EntryType: EntryMessage, Content: "b"},
		{ID: 3, UID: "u3", ParentID: "u2", EntryType: EntryMessage, Content: "c"},
	}
	branch := activeBranch(entries, "u2")
	if len(branch) != 2 || branch[0].UID != "u1" || branch[1].UID != "u2" {
		t.Fatalf("从 u2 回溯应得 [u1 u2]，实际 %+v", branch)
	}
	// 空叶子 → 回退到最后一条（历史行为）
	if got := activeBranch(entries, ""); len(got) != 3 {
		t.Fatalf("空叶子应回退到最后一条，实际 %d 条", len(got))
	}
	// 不存在的叶子 → 同样回退到最后一条，不 panic
	if got := activeBranch(entries, "nope"); len(got) != 3 {
		t.Fatalf("悬空叶子应回退到最后一条，实际 %d 条", len(got))
	}
}

// TestProjectContextIgnoresNonMessageEntries 非 message 条目不得进入模型上下文。
func TestProjectContextIgnoresNonMessageEntries(t *testing.T) {
	repl := "replaced"
	branch := []StoredEntry{
		{ID: 1, UID: "u1", EntryType: EntryMessage, Role: "user", Content: "orig"},
		{ID: 2, UID: "u2", EntryType: EntryCompaction, Content: "summary"},
		{ID: 3, UID: "u3", EntryType: EntryBranchSummary, Content: "branch"},
		{ID: 4, UID: "u4", EntryType: EntryContextEdit, TargetID: "u1", Replacement: &repl},
	}
	out := projectContext(branch)
	if len(out) != 1 {
		t.Fatalf("投影应只含 1 条消息，实际 %d", len(out))
	}
	if out[0].Content != "replaced" {
		t.Fatalf("投影内容应为替换值，实际 %q", out[0].Content)
	}
}

// TestEditConflictWithOmit 先省略后替换：最新编辑（替换）应重新让消息可见。
func TestEditConflictWithOmit(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "原始", "", true)
	_ = store.AppendMessage(id, "assistant", "回复", "", false)
	if err := store.DeleteMessage(id, 0); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}
	// 省略后投影第 0 条是助手消息，先恢复用户消息需要重新追加替换编辑。
	// 这里直接验证「最新编辑胜出」在 omit→replace 方向上的行为。
	raw, _ := store.GetMessagesRaw(id)
	var userUID string
	for _, e := range raw {
		if e.EntryType == EntryMessage && e.Content == "原始" {
			userUID = e.UID
		}
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	revived := "复活"
	if err := appendContextEdit(tx, id, userUID, &revived); err != nil {
		tx.Rollback()
		t.Fatalf("appendContextEdit: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("替换应让消息重新可见，期望 2 条，实际 %d", len(msgs))
	}
	if msgs[0].Content != "复活" {
		t.Fatalf("内容应为最新替换值，实际 %q", msgs[0].Content)
	}
}

// TestImportOldFormatWithoutTreeFields 旧版导出（无树字段）仍可导入并自动补链。
func TestImportOldFormatWithoutTreeFields(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	// 模拟 v4 时代的导出 JSON：只有 role/content/reasoning。
	payload := `[{"session":{"id":"legacy","title":"旧导出","workspaceId":"ws-default","pinned":false,"archived":false,"createdAt":1,"updatedAt":2},
		"messages":[{"role":"user","content":"老消息1"},{"role":"assistant","content":"老回复"}]}]`
	if err := store.ImportSessionsJSON([]byte(payload)); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}
	entries, err := store.GetMessagesRaw("legacy")
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("期望 2 条，实际 %d", len(entries))
	}
	for i, e := range entries {
		if e.UID == "" {
			t.Fatalf("第 %d 条 uid 未补全", i)
		}
		if i > 0 && e.ParentID != entries[i-1].UID {
			t.Fatalf("第 %d 条 parent 未线性补链: %q", i, e.ParentID)
		}
	}
	msgs, err := store.GetMessages("legacy")
	if err != nil || len(msgs) != 2 {
		t.Fatalf("导入后投影不符: %v %+v", err, msgs)
	}
}

// TestTrimMessagesUsesProjection 重新生成的裁剪按投影计数，且不丢已做的编辑。
func TestTrimMessagesUsesProjection(t *testing.T) {
	store, id := newTreeStore(t)
	for _, c := range []string{"m0", "m1", "m2", "m3"} {
		_ = store.AppendMessage(id, "user", c, "", false)
	}
	// 编辑 m0 与 m2：表中多出 2 行 context_edit
	if err := store.EditMessage(id, 0, "m0-edited"); err != nil {
		t.Fatalf("EditMessage 0: %v", err)
	}
	if err := store.EditMessage(id, 2, "m2-edited"); err != nil {
		t.Fatalf("EditMessage 2: %v", err)
	}
	// 保留前 3 条投影（m0-edited, m1, m2-edited），m3 从上下文省略
	if err := store.TrimMessages(id, 3); err != nil {
		t.Fatalf("TrimMessages: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("裁剪后投影应为 3 条，实际 %d: %+v", len(msgs), msgs)
	}
	want := []string{"m0-edited", "m1", "m2-edited"}
	for i, w := range want {
		if msgs[i].Content != w {
			t.Fatalf("第 %d 条应为 %q，实际 %q（裁剪丢了编辑？）", i, w, msgs[i].Content)
		}
	}

	// append-only：原始条目全部保留，新增 1 条针对 m3 的 omission
	raw, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	var sawM3 bool
	var lastIsOmitOfM3 bool
	edits := 0
	for i, e := range raw {
		if e.EntryType == EntryContextEdit {
			edits++
			if i == len(raw)-1 && e.Replacement == nil {
				// 最后一条应是针对 m3 的 omission
				for _, m := range raw {
					if m.UID == e.TargetID && m.Content == "m3" {
						lastIsOmitOfM3 = true
					}
				}
			}
		}
		if e.EntryType == EntryMessage && e.Content == "m3" {
			sawM3 = true
		}
	}
	if !sawM3 {
		t.Fatalf("append-only：被裁掉的 m3 原始行必须保留（供 undo）")
	}
	if edits != 3 {
		t.Fatalf("应有 3 条 context_edit（2 次编辑 + 1 次裁剪省略），实际 %d", edits)
	}
	if !lastIsOmitOfM3 {
		t.Fatalf("裁剪应追加一条针对 m3 的 omission")
	}
	// 再次裁剪到 3 应是幂等空操作（已省略的不再重复追加）
	before, _ := store.GetMessagesRaw(id)
	if err := store.TrimMessages(id, 3); err != nil {
		t.Fatalf("TrimMessages 二次: %v", err)
	}
	after, _ := store.GetMessagesRaw(id)
	if len(after) != len(before) {
		t.Fatalf("重复裁剪到同一数量不应新增条目: %d → %d", len(before), len(after))
	}
}

// TestTrimMessagesToZero 裁到 0 条应清空投影且不报错。
func TestTrimMessagesToZero(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "a", "", false)
	_ = store.AppendMessage(id, "assistant", "b", "", false)
	if err := store.TrimMessages(id, 0); err != nil {
		t.Fatalf("TrimMessages(0): %v", err)
	}
	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("裁到 0 后投影应为空，实际 %+v", msgs)
	}
}

// TestExportJSONShapeStable 导出结构应稳定包含树字段，便于外部工具消费。
func TestExportJSONShapeStable(t *testing.T) {
	store, id := newTreeStore(t)
	_ = store.AppendMessage(id, "user", "x", "", true)
	if err := store.EditMessage(id, 0, "y"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}
	payload, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	var parsed []struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("导出 JSON 解析失败: %v", err)
	}
	if len(parsed) != 1 || len(parsed[0].Messages) != 2 {
		t.Fatalf("导出条目数不符: %+v", parsed)
	}
	msg := parsed[0].Messages[0]
	for _, key := range []string{"uid", "entryType", "role", "content"} {
		if _, ok := msg[key]; !ok {
			t.Fatalf("导出条目缺少字段 %q: %+v", key, msg)
		}
	}
	edit := parsed[0].Messages[1]
	if edit["entryType"] != EntryContextEdit {
		t.Fatalf("第二条应为 context_edit: %+v", edit)
	}
	if edit["targetId"] != msg["uid"] {
		t.Fatalf("改写 target 不匹配: target=%v uid=%v", edit["targetId"], msg["uid"])
	}
}
