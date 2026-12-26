package main

// 分支（P6 / Pi /tree + /fork）回归测试。
//
// 覆盖的核心语义：
//   1. active_leaf_uid 持久化，且随追加推进
//   2. 切到中间条目 = 切到对应分支（上下文只到该叶子）
//   3. 从中间叶子继续 → 产生真正的兄弟分支，原分支不受影响
//   4. /fork 复制活动分支到新会话
//   5. v9→v10 迁移补列

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// newBranchHarness 建一个 4 条消息的线性会话，返回 store / sessionID / 四个 uid。
func newBranchHarness(t *testing.T) (*SessionStore, string, []string) {
	t.Helper()
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	sid, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	var uids []string
	for _, m := range [][2]string{
		{"user", "第一问"},
		{"assistant", "第一答"},
		{"user", "第二问"},
		{"assistant", "第二答"},
	} {
		if err := store.AppendMessage(sid, m[0], m[1], "", false); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	entries, err := store.GetMessagesRaw(sid)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	for _, e := range entries {
		if e.EntryType == EntryMessage {
			uids = append(uids, e.UID)
		}
	}
	if len(uids) != 4 {
		t.Fatalf("夹具应有 4 条消息，实际 %d", len(uids))
	}
	return store, sid, uids
}

// TestActiveLeafAdvancesOnAppend 活动叶子随消息推进（分支成立的前提）。
func TestActiveLeafAdvancesOnAppend(t *testing.T) {
	store, sid, uids := newBranchHarness(t)
	leaf, err := activeLeafUID(store.db, sid)
	if err != nil {
		t.Fatalf("activeLeafUID: %v", err)
	}
	if leaf != uids[3] {
		t.Fatalf("4 条消息后活动叶子应为最后一条 %s，实际 %s", uids[3], leaf)
	}
}

// TestSetActiveLeafSwitchesBranch 切到中间条目后，投影只到该叶子。
func TestSetActiveLeafSwitchesBranch(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("切到第 2 条后投影应为 2 条，实际 %d", len(msgs))
	}

	// 持久化：新开会话读取仍应命中同一分支
	leaf, err := activeLeafUID(store.db, sid)
	if err != nil || leaf != uids[1] {
		t.Fatalf("活动叶子未持久化: %q err=%v", leaf, err)
	}
}

// TestAppendFromMiddleLeafCreatesBranch 从中间叶子继续 → 产生兄弟分支。
func TestAppendFromMiddleLeafCreatesBranch(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	if err := store.AppendMessage(sid, "assistant", "分支上的新回答", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// 新会话视图应包含「根→第2条 + 新回答」= 3 条
	msgs, _ := store.GetMessages(sid)
	if len(msgs) != 3 {
		t.Fatalf("分支续写后投影应为 3 条，实际 %d", len(msgs))
	}
	if msgs[len(msgs)-1].Content != "分支上的新回答" {
		t.Fatalf("最后一条应为分支上的新回答，实际 %q", msgs[len(msgs)-1].Content)
	}

	// 原始历史仍是 5 条（append-only，一条不删）
	raw, _ := store.GetMessagesRaw(sid)
	if len(raw) != 5 {
		t.Fatalf("原始历史应为 5 条，实际 %d", len(raw))
	}

	// 切回原叶子，原分支恢复（第 3、4 条回来了）
	if err := store.SetActiveLeaf(sid, uids[3]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	msgs, _ = store.GetMessages(sid)
	if len(msgs) != 4 {
		t.Fatalf("切回原叶子后应恢复 4 条，实际 %d", len(msgs))
	}
}

// TestBranchTreeStructure 树结构：标出活动叶子、活动路径与子节点数。
func TestBranchTreeStructure(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	nodes, err := store.BranchTree(sid)
	if err != nil {
		t.Fatalf("BranchTree: %v", err)
	}
	if len(nodes) != 4 {
		t.Fatalf("树应有 4 个节点，实际 %d", len(nodes))
	}
	var active int
	for _, n := range nodes {
		if n.IsActiveLeaf {
			active++
		}
		if !n.OnActiveBranch {
			t.Fatalf("线性会话下所有节点都应在活动分支上: %+v", n)
		}
	}
	if active != 1 {
		t.Fatalf("应恰有 1 个活动叶子，实际 %d", active)
	}

	// 分支后：出现分叉节点（children > 1），且只有活动分支上的节点 OnActiveBranch
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	if err := store.AppendMessage(sid, "assistant", "另一条分支", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	nodes, err = store.BranchTree(sid)
	if err != nil {
		t.Fatalf("BranchTree: %v", err)
	}
	forked := false
	for _, n := range nodes {
		if n.Children > 1 {
			forked = true
		}
	}
	if !forked {
		t.Fatalf("分支后应出现 children>1 的节点: %+v", nodes)
	}
	// 活动分支上的节点数 = 3（第一问/第一答/新回答）
	var onPath int
	for _, n := range nodes {
		if n.OnActiveBranch {
			onPath++
		}
	}
	if onPath != 3 {
		t.Fatalf("活动分支应有 3 个节点，实际 %d", onPath)
	}
}

// TestForkSessionCopiesActiveBranch /fork 复制活动分支到新会话。
//
// 语义与 Pi 一致：fork 自**指定叶子**复制「根 → 该叶子」，
// 该叶子之后的其他分支（兄弟节点）不带过去。
func TestForkSessionCopiesActiveBranch(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	// 在第 2 条处分叉并续写（产生一个子分支）
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	if err := store.AppendMessage(sid, "assistant", "分叉续写", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// fork 自 uids[1]：只带「根 → uids[1]」= 2 条
	newID, err := store.ForkSession(sid, uids[1], "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	msgs, err := store.GetMessages(newID)
	if err != nil {
		t.Fatalf("GetMessages(fork): %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("fork 应只含「根→指定叶子」2 条，实际 %d", len(msgs))
	}

	// fork 自**当前活动叶子**（分叉续写）：带 3 条
	newID2, err := store.ForkSession(sid, uids[1], "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	_ = newID2
	// 取最新活动叶子（分叉续写）
	leafNow, err := activeLeafUID(store.db, sid)
	if err != nil || leafNow == "" {
		t.Fatalf("activeLeafUID: %v", err)
	}
	newID3, err := store.ForkSession(sid, leafNow, "")
	if err != nil {
		t.Fatalf("ForkSession(latest): %v", err)
	}
	msgs3, _ := store.GetMessages(newID3)
	if len(msgs3) != 3 {
		t.Fatalf("fork 自最新叶子应含 3 条，实际 %d", len(msgs3))
	}
	if msgs3[2].Content != "分叉续写" {
		t.Fatalf("末尾应为「分叉续写」，实际 %q", msgs3[2].Content)
	}

	// 新会话的条目是**新 uid**（后续编辑互不干扰）
	raw, _ := store.GetMessagesRaw(newID3)
	for _, e := range raw {
		for _, old := range uids {
			if e.UID == old {
				t.Fatalf("fork 不应复用原 uid %s", old)
			}
		}
	}
	// 标题带 (fork) 后缀
	var title string
	if err := store.db.QueryRow("SELECT title FROM sessions WHERE id=?", newID3).Scan(&title); err != nil {
		t.Fatalf("QueryRow: %v", err)
	}
	if !strings.Contains(title, "(fork)") {
		t.Fatalf("fork 标题应带 (fork)，实际 %q", title)
	}
}

// TestSetActiveLeafRejectsForeignUID 非本会话条目不得设为叶子。
func TestSetActiveLeafRejectsForeignUID(t *testing.T) {
	store, sid, _ := newBranchHarness(t)
	other, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendMessage(other, "user", "别的会话", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	entries, _ := store.GetMessagesRaw(other)
	if err := store.SetActiveLeaf(sid, entries[0].UID); err == nil {
		t.Fatal("跨会话 uid 应被拒绝")
	}
}

// TestSetActiveLeafEmptyResetsToLatest 空 uid = 回到最后一条。
func TestSetActiveLeafEmptyResetsToLatest(t *testing.T) {
	store, sid, uids := newBranchHarness(t)
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	if err := store.SetActiveLeaf(sid, ""); err != nil {
		t.Fatalf("SetActiveLeaf(''): %v", err)
	}
	leaf, _ := activeLeafUID(store.db, sid)
	if leaf != uids[3] {
		t.Fatalf("清空后应回退到最后一条 %s，实际 %s", uids[3], leaf)
	}
}

// TestSchemaMigrationV9ToV10 v9 库自动补 active_leaf_uid 列，数据不丢。
// 做法：建正常库 → 写数据 → 手工 DROP 列并把版本退回 9 → 重新打开，
// 校验迁移补列、版本推进、且既有消息一条不丢。
func TestSchemaMigrationV9ToV10(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendMessage(sid, "user", "迁移前的消息", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	store.Close()

	dir, err := appDir()
	if err != nil {
		t.Fatalf("appDir: %v", err)
	}
	dbPath := filepath.Join(dir, "sessions", "sessions.db")
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, _ = db.Exec("DROP TRIGGER IF EXISTS trg_sessions_meta_revision")
	if _, err := db.Exec("ALTER TABLE sessions DROP COLUMN active_leaf_uid"); err != nil {
		db.Close()
		t.Fatalf("DROP COLUMN: %v", err)
	}
	if _, err := db.Exec("UPDATE schema_version SET version=9 WHERE version=?", currentSchemaVersion); err != nil {
		db.Close()
		t.Fatalf("降级版本号: %v", err)
	}
	db.Close()

	// 重新打开 → 触发 v9→v10 迁移
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	if !columnExists(store2.db, "sessions", "active_leaf_uid") {
		t.Fatal("v9→v10 迁移应补 active_leaf_uid 列")
	}
	var ver int
	if err := store2.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatalf("Scan version: %v", err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本应为 %d，实际 %d", currentSchemaVersion, ver)
	}
	msgs, err := store2.GetMessages(sid)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("迁移后消息不应丢失，实际 %d 条 err=%v", len(msgs), err)
	}
}

// TestCloneSessionCopiesActiveBranch /clone 复制**当前活动分支**（root → 当前叶子）。
func TestCloneSessionCopiesActiveBranch(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	// 先切到中间叶子，再克隆 → 复制的应该是「根 → 该叶子」，不是整条链
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	newID, err := store.CloneSession(sid, "")
	if err != nil {
		t.Fatalf("CloneSession: %v", err)
	}
	msgs, err := store.GetMessages(newID)
	if err != nil {
		t.Fatalf("GetMessages(clone): %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("克隆应含活动分支 2 条，实际 %d", len(msgs))
	}
	// 新会话的条目应是新 uid（后续编辑互不干扰）
	raw, _ := store.GetMessagesRaw(newID)
	for _, e := range raw {
		for _, old := range uids {
			if e.UID == old {
				t.Fatal("克隆不应复用原 uid")
			}
		}
	}
}

// TestBranchSummaryOnlyVisibleOnAnnotatedBranch
// 分支说明只注入**被标注节点所在的活动分支**，不串到兄弟分支。
func TestBranchSummaryOnlyVisibleOnAnnotatedBranch(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	// 在 uids[3]（原分支末端）上挂一条说明
	if err := store.AppendBranchSummary(sid, uids[3], "原分支：讨论 Raft 与 Paxos 的区别"); err != nil {
		t.Fatalf("AppendBranchSummary: %v", err)
	}

	// 活动分支 = 原分支 → 应注入
	view, err := store.contextView(sid)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	if len(view.BranchSummaries) != 1 {
		t.Fatalf("原分支应看到 1 条说明，实际 %d", len(view.BranchSummaries))
	}
	msgs := view.contextMessages()
	found := false
	for _, m := range msgs {
		if m.Role == "system" && strings.Contains(m.Content, "Raft") {
			found = true
		}
	}
	if !found {
		t.Fatal("说明应作为 system 消息进入上下文")
	}

	// 分叉出兄弟分支后切过去 → 不该看到原分支的说明
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}
	if err := store.AppendMessage(sid, "assistant", "兄弟分支的内容", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	view2, err := store.contextView(sid)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	for _, s := range view2.BranchSummaries {
		if strings.Contains(s.Content, "Raft") {
			t.Fatal("兄弟分支不应看到原分支的说明（分支相对语义被破坏）")
		}
	}
}

// TestAppendBranchSummaryRejectsForeignNode 不属于本会话的节点挂不上摘要。
func TestAppendBranchSummaryRejectsForeignNode(t *testing.T) {
	store, sid, _ := newBranchHarness(t)
	other, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendMessage(other, "user", "别的会话", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	entries, _ := store.GetMessagesRaw(other)
	if err := store.AppendBranchSummary(sid, entries[0].UID, "x"); err == nil {
		t.Fatal("跨会话节点应被拒绝")
	}
	if err := store.AppendBranchSummary(sid, "", ""); err == nil {
		t.Fatal("空内容应被拒绝")
	}
}

// TestBuildBranchSummaryPrompt 提示里含分支内容且要求简短说明。
func TestBuildBranchSummaryPrompt(t *testing.T) {
	branch := []StoredEntry{
		{UID: "a", EntryType: EntryMessage, Role: "user", Content: "第一问"},
		{UID: "b", EntryType: EntryMessage, Role: "assistant", Content: "第一答"},
	}
	p := buildBranchSummaryPrompt(branch)
	if !strings.Contains(p, "第一问") || !strings.Contains(p, "第一答") {
		t.Fatal("提示应包含分支内容")
	}
	for _, want := range []string{"目标", "关键动作", "当前状态"} {
		if !strings.Contains(p, want) {
			t.Fatalf("提示应要求列出 %s", want)
		}
	}
}

// TestCloneTitleSuffix /clone 与 /fork 的标题后缀可区分（侧栏一眼识别来源）。
func TestCloneTitleSuffix(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	if _, err := store.CloneSession(sid, ""); err != nil {
		t.Fatalf("CloneSession: %v", err)
	}
	var cloneTitle string
	// clone 是新建的第二个会话（第一个是 harness 的源会话）
	if err := store.db.QueryRow(
		"SELECT title FROM sessions WHERE id != ? AND title LIKE '%(clone)%' LIMIT 1", sid,
	).Scan(&cloneTitle); err != nil {
		t.Fatalf("找不到 (clone) 会话: %v", err)
	}
	if _, err := store.ForkSession(sid, uids[1], ""); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	var forkTitle string
	if err := store.db.QueryRow(
		"SELECT title FROM sessions WHERE id != ? AND title LIKE '%(fork)%' LIMIT 1", sid,
	).Scan(&forkTitle); err != nil {
		t.Fatalf("找不到 (fork) 会话: %v", err)
	}
	if !strings.HasSuffix(cloneTitle, "(clone)") {
		t.Fatalf("clone 标题应以 (clone) 结尾: %q", cloneTitle)
	}
	if !strings.HasSuffix(forkTitle, "(fork)") {
		t.Fatalf("fork 标题应以 (fork) 结尾: %q", forkTitle)
	}
}

// TestBranchSummaryCountedInMeter 分支说明计入 composer 的 token 计量。
//
// contextMessages() 会把 branch_summary 作为 system 消息发给模型——
// 计量若不算它，composer 显示的占用偏低、压缩阈值判断偏晚（实测漏算）。
func TestBranchSummaryCountedInMeter(t *testing.T) {
	store, sid, uids := newBranchHarness(t)

	before := entriesTokenEstimate(mustEntries(t, store, sid))
	if err := store.AppendBranchSummary(sid, uids[3], "这是一条足够长的分支说明，用于让 token 估算产生可见差异。"); err != nil {
		t.Fatalf("AppendBranchSummary: %v", err)
	}
	after := entriesTokenEstimate(mustEntries(t, store, sid))
	if after <= before {
		t.Fatalf("branch_summary 应计入计量: before=%d after=%d", before, after)
	}
}

// mustEntries 读会话全部条目（测试辅助）。
func mustEntries(t *testing.T, store *SessionStore, sid string) []StoredEntry {
	t.Helper()
	entries, err := store.GetMessagesRaw(sid)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	return entries
}
