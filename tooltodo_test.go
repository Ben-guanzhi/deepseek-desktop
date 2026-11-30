package main

// 待办清单（schema v11 / GAP_PLAN A5）回归测试。
//
// 覆盖：
//   1. v10→v11 迁移：旧库（无 todos 表）打开后表被创建、版本推进、既有消息不丢
//   2. SetTodoList/GetTodoList 往返（整体覆盖语义：后写覆盖前写）
//   3. parseTodoItems 三种形态（对象数组 / 字符串数组 / 字符串）
//   4. 状态归一化（大小写、常见变体、非法值回退 pending）
//   5. execTodo 工具执行（无 store 时降级而非失败）
//   6. 清单不进消息投影、不计 token（表隔离）

import (
	"context"
	"path/filepath"
	"database/sql"
	"strings"
	"testing"
)

// TestSchemaMigrationV10ToV11 v10 库自动建 todos 表，既有数据不丢。
func TestSchemaMigrationV10ToV11(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "迁移前的消息", "", false)
	store.Close()

	dir, _ := appDir()
	dbPath := filepath.Join(dir, "sessions", "sessions.db")
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// 模拟 v10 库：删掉 todos 表 + 版本退回 10
	if _, err := db.Exec("DROP TABLE IF EXISTS todos"); err != nil {
		db.Close()
		t.Fatalf("DROP TABLE: %v", err)
	}
	if _, err := db.Exec("UPDATE schema_version SET version=10 WHERE version=?", currentSchemaVersion); err != nil {
		db.Close()
		t.Fatalf("降级版本号: %v", err)
	}
	db.Close()

	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()

	// todos 表应被 schema 常量重建
	if !tableExists(store2.db, "todos") {
		t.Fatal("v10→v11 迁移后应存在 todos 表")
	}
	// 既有消息不丢
	msgs, err := store2.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "迁移前的消息" {
		t.Fatalf("迁移后既有消息应保留: %+v", msgs)
	}
	// 版本推进到 11
	var ver int
	if err := store2.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatalf("version: %v", err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本应为 %d，实际 %d", currentSchemaVersion, ver)
	}
}

// tableExists 检查表是否存在（测试辅助）。
func tableExists(db *sql.DB, table string) bool {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n)
	return err == nil && n > 0
}

// TestTodoListRoundTrip 写入→读取往返，且整体覆盖。
func TestTodoListRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()

	// 无记录 → 空切片
	items, err := store.GetTodoList(sid)
	if err != nil {
		t.Fatalf("GetTodoList(empty): %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("新会话清单应为空: %+v", items)
	}

	first := []todoItem{
		{Text: "搭骨架", Status: "completed"},
		{Text: "写实现", Status: "in_progress"},
		{Text: "跑测试", Status: "pending"},
	}
	if err := store.SetTodoList(sid, first); err != nil {
		t.Fatalf("SetTodoList: %v", err)
	}
	got, err := store.GetTodoList(sid)
	if err != nil {
		t.Fatalf("GetTodoList: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应有 3 项，实际 %d: %+v", len(got), got)
	}
	if got[0].Text != "搭骨架" || got[0].Status != "completed" {
		t.Fatalf("首项不符: %+v", got[0])
	}
	if got[1].Status != "in_progress" || got[2].Status != "pending" {
		t.Fatalf("状态不符: %+v", got)
	}

	// 整体覆盖：第二次写 1 项 → 只剩 1 项
	second := []todoItem{{Text: "只剩这一项", Status: "pending"}}
	if err := store.SetTodoList(sid, second); err != nil {
		t.Fatalf("SetTodoList(2): %v", err)
	}
	got2, err := store.GetTodoList(sid)
	if err != nil {
		t.Fatalf("GetTodoList(2): %v", err)
	}
	if len(got2) != 1 || got2[0].Text != "只剩这一项" {
		t.Fatalf("整体覆盖语义失效: %+v", got2)
	}
}

// TestTodoListIsolatedFromMessages 清单不进消息投影、不影响 token 估算。
func TestTodoListIsolatedFromMessages(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "原消息", "", false)

	if err := store.SetTodoList(sid, []todoItem{{Text: "任务A", Status: "pending"}}); err != nil {
		t.Fatalf("SetTodoList: %v", err)
	}
	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "原消息" {
		t.Fatalf("清单不应出现在消息投影里: %+v", msgs)
	}
	// 原始条目也不应包含 todos 行
	raw, err := store.GetMessagesRaw(sid)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	if len(raw) != 1 {
		t.Fatalf("原始条目应只有 1 条: %+v", raw)
	}
}

// TestParseTodoItems 三种参数形态。
func TestParseTodoItems(t *testing.T) {
	// 形态 1：对象数组
	items, err := parseTodoItems(map[string]any{
		"items": []any{
			map[string]any{"text": "A", "status": "DONE"},
			map[string]any{"text": "B", "status": "in-progress"},
		},
	})
	if err != nil {
		t.Fatalf("形态1: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("形态1 应有 2 项: %+v", items)
	}
	if items[0].Status != "completed" {
		t.Fatalf("DONE 应归一为 completed: %+v", items[0])
	}
	if items[1].Status != "in_progress" {
		t.Fatalf("in-progress 应归一为 in_progress: %+v", items[1])
	}

	// 形态 2：字符串数组（全部 pending）
	items2, err := parseTodoItems(map[string]any{
		"items": []any{"X", "Y"},
	})
	if err != nil {
		t.Fatalf("形态2: %v", err)
	}
	if len(items2) != 2 || items2[0].Status != "pending" || items2[1].Status != "pending" {
		t.Fatalf("形态2 不符: %+v", items2)
	}

	// 形态 3：JSON 字符串
	items3, err := parseTodoItems(map[string]any{
		"items": `[{"text":"Z","status":"wip"}]`,
	})
	if err != nil {
		t.Fatalf("形态3: %v", err)
	}
	if len(items3) != 1 || items3[0].Status != "in_progress" {
		t.Fatalf("形态3 不符: %+v", items3)
	}

	// 缺参数 → 报错
	if _, err := parseTodoItems(map[string]any{}); err == nil {
		t.Fatal("缺 items 应报错")
	}
	// 非数组 → 报错
	if _, err := parseTodoItems(map[string]any{"items": 42}); err == nil {
		t.Fatal("非数组应报错")
	}
	// 空条目被跳过
	items4, err := parseTodoItems(map[string]any{"items": []any{"", "  ", map[string]any{"text": ""}, "OK"}})
	if err != nil {
		t.Fatalf("空条目: %v", err)
	}
	if len(items4) != 1 || items4[0].Text != "OK" {
		t.Fatalf("空条目应被跳过: %+v", items4)
	}
}

// TestNormalizeTodoStatus 状态归一化表。
func TestNormalizeTodoStatus(t *testing.T) {
	cases := map[string]string{
		"pending": "pending", "TODO": "pending", "open": "pending", "": "pending",
		"in_progress": "in_progress", "doing": "in_progress", "WIP": "in_progress",
		"completed": "completed", "DONE": "completed", "finished": "completed",
		"cancelled": "cancelled", "skipped": "cancelled",
		"weird": "pending", // 未知回退 pending
	}
	for in, want := range cases {
		if got := normalizeTodoStatus(in); got != want {
			t.Errorf("normalizeTodoStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestExecTodoTool 工具执行：有 store 往返、无 store 降级。
func TestExecTodoTool(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()

	call := ToolCall{ID: "t1", Name: "todo", Arguments: map[string]any{
		"items": []any{
			map[string]any{"text": "第一步", "status": "in_progress"},
			map[string]any{"text": "第二步", "status": "pending"},
		},
	}}
	res, err := execTodo(context.Background(), call, sid, store)
	if err != nil {
		t.Fatalf("execTodo: %v", err)
	}
	if !strings.Contains(res, "待办清单已更新") || !strings.Contains(res, "第一步") || !strings.Contains(res, "第二步") {
		t.Fatalf("回显不符: %q", res)
	}
	// 已持久化
	got, _ := store.GetTodoList(sid)
	if len(got) != 2 {
		t.Fatalf("应持久化 2 项: %+v", got)
	}

	// 无 store：降级而非失败
	res2, err := execTodo(context.Background(), call, sid, nil)
	if err != nil {
		t.Fatalf("无 store 不应返回 error（degrade-not-block）: %v", err)
	}
	if !strings.Contains(res2, "无法持久化") {
		t.Fatalf("降级说明应告知未持久化: %q", res2)
	}

	// 清空
	res3, err := execTodo(context.Background(), ToolCall{ID: "t2", Name: "todo", Arguments: map[string]any{"items": []any{}}}, sid, store)
	if err != nil {
		t.Fatalf("清空: %v", err)
	}
	if !strings.Contains(res3, "已清空") {
		t.Fatalf("清空回显不符: %q", res3)
	}
	got3, _ := store.GetTodoList(sid)
	if len(got3) != 0 {
		t.Fatalf("清空后应为 0 项: %+v", got3)
	}
}
