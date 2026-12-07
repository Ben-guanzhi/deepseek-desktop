package main

import (
	"strings"
	"testing"
)

// TestSchemaMigrationV15ToV16（D1）：v15 库打开后 session_goals 表被创建、版本推进、既有数据不丢。
func TestSchemaMigrationV15ToV16(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore() // 建当前版本库
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "迁移前消息", "", false)
	if err := store.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}

	// 模拟 v15 库：直接改文件——重开一次句柄删表 + 版本退回，再真正关闭
	store1, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen 1: %v", err)
	}
	if _, err := store1.db.Exec("DROP TABLE IF EXISTS session_goals"); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.db.Exec("UPDATE schema_version SET version=15"); err != nil {
		t.Fatal(err)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen 2: %v", err)
	}
	defer store2.Close()
	if !tableExists(store2.db, "session_goals") {
		t.Fatal("v15→v16 迁移后应存在 session_goals 表")
	}
	msgs, _ := store2.GetMessages(sid)
	if len(msgs) != 1 || msgs[0].Content != "迁移前消息" {
		t.Fatalf("迁移后既有数据应保留，实际 %+v", msgs)
	}
}

// TestExportImportGoalAndDeliverables（审计 G1，2026-11-17）：
// goal 与 deliverables 必须随会话导出/导入保真——修复前这两个 schema v16
// 状态不在导出面，迁移即丢（与 P36「新增会话级状态必须同步导出/导入」同一教训）。
func TestExportImportGoalAndDeliverables(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(sid, "user", "迁移内容", "", false); err != nil {
		t.Fatal(err)
	}
	// 建目标（推进两轮）+ 交付物
	if _, err := store.CreateGoal(sid, "g-export", "把迁移做完", 12); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GoalAdvanceRound(sid); err != nil {
		t.Fatal(err)
	}
	src, err := store.GoalAdvanceRound(sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetDeliverables(sid, []Deliverable{
		{Path: "D:/out/report.md", Description: "报告"},
	}); err != nil {
		t.Fatal(err)
	}

	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	// 导出 JSON 应含 goal 与 deliverables 字段
	if !strings.Contains(string(exported), `"goalId": "g-export"`) {
		t.Fatal("导出应包含目标")
	}
	if !strings.Contains(string(exported), "report.md") {
		t.Fatal("导出应包含交付物")
	}

	// 导入到全新库（隔离环境重置）
	store.Close()
	isolatedHome(t)
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	if err := store2.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}

	// goal 保真：objective/rounds/maxRounds/revision（armed 不恢复——进程本地）
	g, err := store2.GetGoal(sid)
	if err != nil {
		t.Fatalf("GetGoal: %v", err)
	}
	if g == nil {
		t.Fatal("导入后应有目标")
	}
	if g.Objective != "把迁移做完" || g.RoundsDone != src.RoundsDone || g.MaxRounds != 12 || g.Revision != src.Revision {
		t.Fatalf("导入后目标不符（应保真）:\n got %+v\n want %+v", g, src)
	}
	// deliverables 保真
	items, err := store2.GetDeliverables(sid)
	if err != nil {
		t.Fatalf("GetDeliverables: %v", err)
	}
	if len(items) != 1 || items[0].Path != "D:/out/report.md" || items[0].Description != "报告" {
		t.Fatalf("导入后交付物不符: %+v", items)
	}
	// 消息保真（既有断言）
	msgs, _ := store2.GetMessages(sid)
	if len(msgs) != 1 || msgs[0].Content != "迁移内容" {
		t.Fatalf("导入后消息不符: %+v", msgs)
	}
}

// TestForkCopiesDeliverablesNotGoal（审计 P1，2026-11-19）：
// fork/clone 的复制语义——deliverables（已交付的事实）复制，
// goal（原会话的完成目标）不复制（fork 是另一条工作线，不隐式背负自动续跑目标）。
func TestForkCopiesDeliverablesNotGoal(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(sid, "user", "原始消息", "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGoal(sid, "g-src", "原会话目标", 10); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDeliverables(sid, []Deliverable{{Path: "D:/out/a.md", Description: "交付甲"}}); err != nil {
		t.Fatal(err)
	}

	raw, _ := store.GetMessagesRaw(sid)
	if len(raw) == 0 {
		t.Fatal("前置：应有消息")
	}
	newID, err := store.ForkSession(sid, raw[len(raw)-1].UID, "")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}

	// deliverables 应复制
	items, err := store.GetDeliverables(newID)
	if err != nil {
		t.Fatalf("GetDeliverables(new): %v", err)
	}
	if len(items) != 1 || items[0].Path != "D:/out/a.md" {
		t.Fatalf("fork 应复制交付物，实际 %+v", items)
	}
	// goal 不应复制
	g, err := store.GetGoal(newID)
	if err != nil {
		t.Fatalf("GetGoal(new): %v", err)
	}
	if g != nil {
		t.Fatalf("fork 不应复制目标（新会话不隐式背负自动续跑），实际 %+v", g)
	}
	// 原会话的两者不受影响
	gSrc, _ := store.GetGoal(sid)
	if gSrc == nil || gSrc.GoalID != "g-src" {
		t.Fatal("原会话目标不受 fork 影响")
	}
}
