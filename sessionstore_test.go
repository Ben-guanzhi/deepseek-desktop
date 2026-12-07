package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func isolatedHome(tb testing.TB) {
	tb.Helper()
	tmp := tb.TempDir()
	tb.Setenv(homeEnv, tmp)
	tb.Setenv("XDG_CONFIG_HOME", tmp)
	tb.Setenv("APPDATA", tmp)
	tb.Setenv("USERPROFILE", tmp)
}

func TestSessionStore(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, err := store.CreateSession()
	if err != nil || id == "" {
		t.Fatalf("CreateSession: %v id=%q", err, id)
	}

	if err := store.AppendMessage(id, "user", "帮我写个快速排序", "", true); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := store.AppendMessage(id, "assistant", "好的，代码如下……", "", false); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}

	sessions, err := store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("期望 1 个会话，实际 %d", len(sessions))
	}
	if sessions[0].Title == "新对话" {
		t.Errorf("会话未被自动命名，标题=%q", sessions[0].Title)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("消息顺序/数量错误: %+v", msgs)
	}

	id2, _ := store.CreateSession()
	_ = store.AppendMessage(id2, "user", "另一话题", "", true)
	sessions, _ = store.ListSessions()
	if len(sessions) != 2 || sessions[0].ID != id2 {
		t.Errorf("列表排序或数量错误: %+v", sessions)
	}

	if err := store.DeleteSession(id); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	sessions, _ = store.ListSessions()
	if len(sessions) != 1 {
		t.Errorf("删除后期望 1 个会话，实际 %d", len(sessions))
	}
	msgs, err = store.GetMessages(id)
	if err != nil || len(msgs) != 0 {
		t.Errorf("已删会话的 GetMessages 应返回空，err=%v msg=%v", err, msgs)
	}
	_ = filepath.Join
}

func TestSessionPinAndRename(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	id, _ := store.CreateSession()
	time.Sleep(time.Millisecond)
	id2, _ := store.CreateSession()

	list, _ := store.ListSessions()
	if list[0].ID != id2 {
		t.Fatalf("默认排序应 id2 在前，实际 %s", list[0].ID)
	}

	if err := store.SetPinned(id, true); err != nil {
		t.Fatalf("SetPinned: %v", err)
	}
	list, _ = store.ListSessions()
	if list[0].ID != id || !list[0].Pinned {
		t.Fatalf("置顶后 id 应在最前且 Pinned=true，实际 %+v", list[0])
	}

	if err := store.RenameSession(id, "我的置顶会话"); err != nil {
		t.Fatalf("RenameSession: %v", err)
	}
	list, _ = store.ListSessions()
	if list[0].Title != "我的置顶会话" {
		t.Fatalf("重命名未同步到索引，标题=%q", list[0].Title)
	}

	list, _ = store.ListSessions()
	found := false
	for _, ses := range list {
		if ses.ID == id {
			found = true
			if ses.Title != "我的置顶会话" || !ses.Pinned {
				t.Fatalf("会话未正确持久化: %+v", ses)
			}
		}
	}
	if !found {
		t.Fatalf("会话 %s 未在列表中找到", id)
	}
}

func TestSearchMessages(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id1, _ := store.CreateSession()
	_ = store.AppendMessage(id1, "user", "help me write a quicksort algorithm", "", true)
	_ = store.AppendMessage(id1, "assistant", "here is the Go implementation of quicksort……", "", false)

	id2, _ := store.CreateSession()
	_ = store.AppendMessage(id2, "user", "how to train a deep learning model?", "", true)
	_ = store.AppendMessage(id2, "assistant", "training deep learning models needs data and compute……", "", false)

	results, err := store.SearchMessages("quicksort", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("期望 2 条结果，实际 %d", len(results))
	}
	for _, r := range results {
		if r.SessionID != id1 {
			t.Fatalf("搜索结果应来自会话 id1，实际 %s", r.SessionID)
		}
		if !strings.Contains(r.Content, "quicksort") {
			t.Fatalf("结果内容应包含搜索关键词: %s", r.Content)
		}
	}

	results, err = store.SearchMessages("deep learning", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("期望 2 条结果（两条消息都包含 deep learning），实际 %d", len(results))
	}
	for _, r := range results {
		if r.SessionID != id2 {
			t.Fatalf("搜索结果应来自会话 id2，实际 %s", r.SessionID)
		}
	}

	results, err = store.SearchMessages("nonexistentkeywordxyz", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("期望 0 条结果，实际 %d", len(results))
	}

	results, err = store.SearchMessages("", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if results != nil {
		t.Errorf("空查询应返回 nil，实际 %d 条", len(results))
	}
}

func TestCreateBackup(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "备份测试消息", "", true)

	destPath, err := store.CreateBackup()
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if destPath == "" {
		t.Fatal("CreateBackup 返回空路径")
	}
	if !strings.HasSuffix(destPath, ".db") {
		t.Errorf("备份文件应为 .db 后缀: %s", destPath)
	}
	info, err := os.Stat(destPath)
	if err != nil {
		t.Fatalf("备份文件不存在: %v", err)
	}
	if info.IsDir() {
		t.Error("备份路径不应是目录")
	}
	if info.Size() == 0 {
		t.Error("备份文件不应为空")
	}

	backupStore, err := NewSessionStoreFromPath(destPath)
	if err != nil {
		t.Fatalf("NewSessionStoreFromPath: %v", err)
	}
	defer backupStore.Close()
	sessions, err := backupStore.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions on backup: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("备份中期望 1 个会话，实际 %d", len(sessions))
	}
	msgs, err := backupStore.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages on backup: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "备份测试消息" {
		t.Errorf("备份消息内容错误: %+v", msgs)
	}
}

func TestAutoVacuumAndDatabaseSize(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	for i := 0; i < 50; i++ {
		_ = store.AppendMessage(id, "user", "测试消息 "+strings.Repeat("x", 200), "", false)
	}

	size, pages, err := store.DatabaseSize()
	if err != nil {
		t.Fatalf("DatabaseSize: %v", err)
	}
	if size <= 0 {
		t.Error("数据库大小应大于 0")
	}
	if pages <= 0 {
		t.Error("页数应大于 0")
	}

	// P0-1 起 DeleteMessage 是 append-only 的上下文改写（context_edit），
	// 不再物理删除：投影视图里消息消失，但原始条目与编辑条目都保留。
	for i := 0; i < 25; i++ {
		if err := store.DeleteMessage(id, 0); err != nil {
			t.Fatalf("DeleteMessage: %v", err)
		}
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 25 {
		t.Fatalf("投影视图应剩 25 条，实际 %d", len(msgs))
	}

	raw, err := store.GetMessagesRaw(id)
	if err != nil {
		t.Fatalf("GetMessagesRaw: %v", err)
	}
	// 50 条消息 + 25 条 context_edit = 75 个原始条目
	if len(raw) != 75 {
		t.Fatalf("原始条目应为 75（50 消息 + 25 上下文改写），实际 %d", len(raw))
	}
	edits := 0
	for _, e := range raw {
		if e.EntryType == EntryContextEdit {
			edits++
		}
	}
	if edits != 25 {
		t.Fatalf("context_edit 条目应为 25，实际 %d", edits)
	}

	// 显式 VACUUM 仍应正常工作（自动碎片回收路径不被破坏）。
	if err := store.VacuumDatabase(); err != nil {
		t.Fatalf("VacuumDatabase: %v", err)
	}
	if _, _, err := store.DatabaseSize(); err != nil {
		t.Fatalf("DatabaseSize after vacuum: %v", err)
	}
}

func TestWalStatus(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "WAL 状态测试", "", true)

	info, err := store.WalStatus()
	if err != nil {
		t.Fatalf("WalStatus: %v", err)
	}
	if info.Busy != 0 && info.Busy != 1 {
		t.Errorf("WalStatus busy 应为 0 或 1，实际 %d", info.Busy)
	}
	if info.LogFrames < 0 {
		t.Errorf("WalStatus logFrames 不应为负数，实际 %d", info.LogFrames)
	}
	if info.Checkpoint < 0 {
		t.Errorf("WalStatus checkpoint 不应为负数，实际 %d", info.Checkpoint)
	}
}

func TestListBackups(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "备份列表测试", "", true)

	_, err = store.CreateBackup()
	if err != nil {
		t.Fatalf("CreateBackup 1: %v", err)
	}
	_, err = store.CreateBackup()
	if err != nil {
		t.Fatalf("CreateBackup 2: %v", err)
	}

	backups, err := store.ListBackups()
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(backups) != 2 {
		t.Fatalf("期望 2 个备份，实际 %d", len(backups))
	}
	if backups[0].ModTime < backups[1].ModTime {
		t.Error("备份列表应按修改时间倒序排列")
	}
	for _, b := range backups {
		if b.Name == "" {
			t.Error("备份名称不应为空")
		}
		if b.Size <= 0 {
			t.Error("备份大小应大于 0")
		}
		if !strings.HasSuffix(b.Path, ".db") {
			t.Errorf("备份路径应为 .db 后缀: %s", b.Path)
		}
	}
}

func TestRestoreFromBackup(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "恢复测试消息", "", true)

	backupPath, err := store.CreateBackup()
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	_ = store.AppendMessage(id, "user", "恢复后应不可见的消息", "", false)

	if err := store.RestoreFromBackup(backupPath); err != nil {
		t.Fatalf("RestoreFromBackup: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages after restore: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "恢复测试消息" {
		t.Errorf("恢复后消息应只有 1 条且内容正确，实际 %d 条: %+v", len(msgs), msgs)
	}
}

func TestExportSessionsJSON(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "导出测试消息", "", true)
	_ = store.AppendMessage(id, "assistant", "这是助手回复", "", false)

	jsonData, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	if len(jsonData) == 0 {
		t.Fatal("导出 JSON 不应为空")
	}

	var exported []struct {
		Session  Session         `json:"session"`
		Messages []StoredMessage `json:"messages"`
	}
	if err := json.Unmarshal(jsonData, &exported); err != nil {
		t.Fatalf("导出数据不是有效的 JSON: %v", err)
	}
	if len(exported) != 1 {
		t.Fatalf("期望导出 1 个会话，实际 %d", len(exported))
	}
	if exported[0].Session.ID != id {
		t.Fatalf("导出的会话 ID 应为 %s，实际 %s", id, exported[0].Session.ID)
	}
	if len(exported[0].Messages) != 2 {
		t.Fatalf("期望导出 2 条消息，实际 %d", len(exported[0].Messages))
	}
}

func TestSchemaVersion(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	var version int
	if err := store.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&version); err != nil {
		t.Fatalf("读取 schema 版本失败: %v", err)
	}
	if version != currentSchemaVersion {
		t.Fatalf("schema 版本应为 %d，实际 %d", currentSchemaVersion, version)
	}
}

func TestImportExportRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id1, _ := store.CreateSession()
	_ = store.AppendMessage(id1, "user", "导入导出测试消息 1", "", true)
	_ = store.AppendMessage(id1, "assistant", "这是助手回复 1", "", false)

	id2, _ := store.CreateSession()
	_ = store.AppendMessage(id2, "user", "另一个会话的消息", "", true)

	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	if len(exported) == 0 {
		t.Fatal("导出 JSON 不应为空")
	}

	_ = store.AppendMessage(id1, "user", "导入前应被替换的消息", "", false)

	if err := store.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}

	msgs1, err := store.GetMessages(id1)
	if err != nil {
		t.Fatalf("GetMessages id1: %v", err)
	}
	if len(msgs1) != 2 {
		t.Fatalf("导入后 id1 应有 2 条消息，实际 %d", len(msgs1))
	}
	if msgs1[0].Content != "导入导出测试消息 1" || msgs1[1].Content != "这是助手回复 1" {
		t.Errorf("导入后 id1 消息内容不匹配: %+v", msgs1)
	}

	msgs2, err := store.GetMessages(id2)
	if err != nil {
		t.Fatalf("GetMessages id2: %v", err)
	}
	if len(msgs2) != 1 {
		t.Fatalf("导入后 id2 应有 1 条消息，实际 %d", len(msgs2))
	}
	if msgs2[0].Content != "另一个会话的消息" {
		t.Errorf("导入后 id2 消息内容不匹配: %+v", msgs2)
	}

	sessions, err := store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("导入后应有 2 个会话，实际 %d", len(sessions))
	}
}

func TestImportInvalidJSON(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	if err := store.ImportSessionsJSON([]byte("not valid json")); err == nil {
		t.Error("导入无效 JSON 应返回错误")
	}
}

func TestExportSessionJSON(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "单会话导出测试消息", "", true)
	_ = store.AppendMessage(id, "assistant", "这是单会话导出的助手回复", "", false)

	jsonData, err := store.ExportSessionJSON(id)
	if err != nil {
		t.Fatalf("ExportSessionJSON: %v", err)
	}
	if len(jsonData) == 0 {
		t.Fatal("导出 JSON 不应为空")
	}

	var exported []struct {
		Session  Session         `json:"session"`
		Messages []StoredMessage `json:"messages"`
	}
	if err := json.Unmarshal(jsonData, &exported); err != nil {
		t.Fatalf("导出数据不是有效的 JSON: %v", err)
	}
	if len(exported) != 1 {
		t.Fatalf("期望导出 1 个会话，实际 %d", len(exported))
	}
	if exported[0].Session.ID != id {
		t.Fatalf("导出的会话 ID 应为 %s，实际 %s", id, exported[0].Session.ID)
	}
	if len(exported[0].Messages) != 2 {
		t.Fatalf("期望导出 2 条消息，实际 %d", len(exported[0].Messages))
	}
	if exported[0].Messages[0].Content != "单会话导出测试消息" {
		t.Errorf("第一条消息内容不匹配: %s", exported[0].Messages[0].Content)
	}
	if exported[0].Messages[1].Content != "这是单会话导出的助手回复" {
		t.Errorf("第二条消息内容不匹配: %s", exported[0].Messages[1].Content)
	}

	_, err = store.ExportSessionJSON("nonexistent-session-id")
	if err == nil {
		t.Error("导出不存在的会话应返回错误")
	}
}

func BenchmarkAppendMessage(b *testing.B) {
	isolatedHome(b)
	store, err := NewSessionStore()
	if err != nil {
		b.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.AppendMessage(id, "user", "基准测试消息", "", false); err != nil {
			b.Fatalf("AppendMessage: %v", err)
		}
	}
}

func BenchmarkSearchMessages(b *testing.B) {
	isolatedHome(b)
	store, err := NewSessionStore()
	if err != nil {
		b.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	for i := 0; i < 100; i++ {
		_ = store.AppendMessage(id, "user", "基准搜索测试消息 "+string(rune('a'+i%26)), "", false)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.SearchMessages("基准搜索", 10, 0); err != nil {
			b.Fatalf("SearchMessages: %v", err)
		}
	}
}

// BenchmarkGetMessages 测量读取会话全部消息（索引覆盖，O(log N) 定位 + 顺序扫）。
func BenchmarkGetMessages(b *testing.B) {
	isolatedHome(b)
	store, err := NewSessionStore()
	if err != nil {
		b.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	// 预填充 200 条消息（模拟典型会话长度）
	for i := 0; i < 200; i++ {
		if err := store.AppendMessage(id, "user", "消息 "+string(rune('a'+i%26)), "", false); err != nil {
			b.Fatalf("AppendMessage: %v", err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.GetMessages(id); err != nil {
			b.Fatalf("GetMessages: %v", err)
		}
	}
}

// BenchmarkListSessions 测量列出全部会话（排序由 SQLite 完成，走 B+ 索引或内存排序）。
func BenchmarkListSessions(b *testing.B) {
	isolatedHome(b)
	store, err := NewSessionStore()
	if err != nil {
		b.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	// 预填充 50 个会话
	for i := 0; i < 50; i++ {
		if _, err := store.CreateSession(); err != nil {
			b.Fatalf("CreateSession: %v", err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.ListSessions(); err != nil {
			b.Fatalf("ListSessions: %v", err)
		}
	}
}

// TestSearchMessagesChinese 验证中文子串搜索（对应 ch04 搜索能力）：
//   - >= 3 字符：FTS5 trigram 索引匹配
//   - < 3 字符（中文 2 字词）：LIKE 回退全扫
func TestSearchMessagesChinese(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "请解释一下深度思考的原理", "", true)
	_ = store.AppendMessage(id, "assistant", "深度思考是一种增强推理能力的模型。", "", false)

	// 中文子串（4 字符）：走 FTS trigram，两条消息均包含
	results, err := store.SearchMessages("深度思考", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(深度思考): %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("中文 >=3 字符搜索期望 2 条，实际 %d", len(results))
	}

	// 中文 2 字词：回退 LIKE（全扫），仅助手消息包含"模型"
	results, err = store.SearchMessages("模型", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(模型): %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("中文 2 字搜索期望 1 条，实际 %d", len(results))
	}

	// 无匹配（>=3 字符走 FTS）
	results, err = store.SearchMessages("不存在关键词xyz", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(不存在): %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("无匹配搜索期望 0 条，实际 %d", len(results))
	}

	// Count 与 Search 一致
	if count, err := store.SearchMessagesCount("深度思考"); err != nil || count != 2 {
		t.Fatalf("Count(深度思考)期望 2，实际 %d (err=%v)", count, err)
	}
	if count, err := store.SearchMessagesCount("模型"); err != nil || count != 1 {
		t.Fatalf("Count(模型)期望 1，实际 %d (err=%v)", count, err)
	}
}

// TestSearchSkipsProjectionMismatchAfterEdit（审计 B7，2026-11-16）：
// 跨分支编辑（context_edit）替换内容后，FTS 索引仍保留原始文本——搜索与计数
// 不得把「投影已不含查询词」的消息当作命中（与 LIKE 路径同源）。
// 修复前：FTS 路径只按 visible 过滤（索引不随 SetActiveLeaf 重同步），
// 会返回内容与关键词无关的命中、计数虚高。
func TestSearchSkipsProjectionMismatchAfterEdit(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(id, "user", "the secret-key-xyz is here", "", false); err != nil {
		t.Fatal(err)
	}

	// 跨分支编辑：替换该消息的投影内容（FTS 索引仍保留原始文本）
	raw, _ := store.GetMessagesRaw(id)
	var uid string
	for _, e := range raw {
		if e.EntryType == EntryMessage && strings.Contains(e.Content, "secret-key-xyz") {
			uid = e.UID
		}
	}
	if uid == "" {
		t.Fatal("未找到目标消息")
	}
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	replaced := "the content has been replaced with unrelated text"
	if err := appendContextEdit(tx, id, uid, &replaced); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// FTS 路径（>=3 字符）：投影复检应拒绝该消息
	res, err := store.SearchMessages("secret-key", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	for _, r := range res {
		if r.SessionID == id {
			t.Fatalf("投影不含查询词的消息不应命中: %+v", r)
		}
	}
	// 计数对齐（分页总数不虚高）
	n, err := store.SearchMessagesCount("secret-key")
	if err != nil {
		t.Fatalf("SearchMessagesCount: %v", err)
	}
	if n != 0 {
		t.Fatalf("计数应为 0，实际 %d", n)
	}
	// 投影后的新内容仍可被搜索到（正向路径不受影响）
	res, err = store.SearchMessages("unrelated", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages(new): %v", err)
	}
	found := false
	for _, r := range res {
		if r.SessionID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("替换后的内容应可被搜索命中")
	}
}

// TestSchemaMigrationV1ToV2 验证 v1（unicode61 FTS）→ v2（trigram FTS）渐进式迁移：
// 迁移后版本为 2、数据保留、中文子串搜索可用。
func TestSchemaMigrationV1ToV2(t *testing.T) {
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
	// 手工构造 v1 架构（unicode61 FTS + 版本 1）
	oldSchema := `
CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '新对话', pinned INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL, reasoning TEXT, created_at INTEGER NOT NULL, FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE);
CREATE INDEX idx_messages_session ON messages(session_id, id);
CREATE VIRTUAL TABLE messages_fts USING fts5(content, session_id, role, tokenize='unicode61');
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
CREATE TABLE app_config (key TEXT PRIMARY KEY, value TEXT NOT NULL);`
	for _, stmt := range strings.Split(oldSchema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("v1 schema %q: %v", stmt, err)
		}
	}
	_, _ = db.Exec("INSERT INTO schema_version (version) VALUES (1)")
	_, _ = db.Exec("INSERT INTO sessions (id, title, pinned, created_at, updated_at) VALUES ('s1', 't', 0, 1, 1)")
	_, _ = db.Exec("INSERT INTO messages (session_id, role, content, reasoning, created_at) VALUES ('s1', 'user', '深度思考的原理', '', 1)")
	_, _ = db.Exec("INSERT INTO messages_fts(rowid, content, session_id, role) SELECT id, content, session_id, role FROM messages")
	db.Close()

	// 用新代码打开 → 触发 v1→v2 迁移
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("migrated open: %v", err)
	}
	defer store.Close()

	// 迁移后版本应为 2
	var ver int
	if err := store.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&ver); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if ver != currentSchemaVersion {
		t.Fatalf("迁移后版本 = %d，期望 %d", ver, currentSchemaVersion)
	}

	// 迁移后数据保留
	msgs, err := store.GetMessages("s1")
	if err != nil {
		t.Fatalf("GetMessages after migrate: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "深度思考的原理" {
		t.Fatalf("迁移后消息保留异常: %+v", msgs)
	}

	// 迁移后中文子串搜索可用（trigram）
	results, err := store.SearchMessages("深度思考", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages after migrate: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("迁移后中文搜索期望 1 条，实际 %d", len(results))
	}
}

func TestConcurrentAppendMessage(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()

	const goroutines = 10
	const perGoroutine = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	errCh := make(chan error, goroutines)

	for g := 0; g < goroutines; g++ {
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				content := fmt.Sprintf("goroutine-%d msg-%d", gid, i)
				if err := store.AppendMessage(id, "user", content, "", false); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("并发 AppendMessage 失败: %v", err)
		}
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	expected := goroutines * perGoroutine
	if len(msgs) != expected {
		t.Fatalf("期望 %d 条消息，实际 %d 条（可能有消息丢失）", expected, len(msgs))
	}

	sessions, err := store.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("期望 1 个会话，实际 %d", len(sessions))
	}
}

func TestAutoBackupConfigPersistence(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	cfg := AutoBackupConfig{
		Enabled:       false,
		IntervalHours: 12,
		MaxBackups:    5,
	}
	store.SetAutoBackupConfig(cfg)

	got := store.GetAutoBackupConfig()
	if got.Enabled != false || got.IntervalHours != 12 || got.MaxBackups != 5 {
		t.Fatalf("内存配置不匹配: %+v", got)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore (重启): %v", err)
	}
	defer store2.Close()

	got2 := store2.GetAutoBackupConfig()
	if got2.Enabled != false {
		t.Fatalf("重启后 Enabled 应为 false，实际 %v", got2.Enabled)
	}
	if got2.IntervalHours != 12 {
		t.Fatalf("重启后 IntervalHours 应为 12，实际 %d", got2.IntervalHours)
	}
	if got2.MaxBackups != 5 {
		t.Fatalf("重启后 MaxBackups 应为 5，实际 %d", got2.MaxBackups)
	}

	cfg2 := AutoBackupConfig{
		Enabled:       true,
		IntervalHours: 48,
		MaxBackups:    20,
	}
	store2.SetAutoBackupConfig(cfg2)
	got3 := store2.GetAutoBackupConfig()
	if got3.Enabled != true || got3.IntervalHours != 48 || got3.MaxBackups != 20 {
		t.Fatalf("第二次修改后配置不匹配: %+v", got3)
	}
}

func TestEditMessage(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	id, _ := store.CreateSession()
	_ = store.AppendMessage(id, "user", "original message content", "", true)
	_ = store.AppendMessage(id, "assistant", "assistant reply content", "", false)

	if err := store.EditMessage(id, 0, "modified message content"); err != nil {
		t.Fatalf("EditMessage: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("期望 2 条消息，实际 %d", len(msgs))
	}
	if msgs[0].Content != "modified message content" {
		t.Errorf("第一条消息内容未正确更新: %s", msgs[0].Content)
	}
	if msgs[1].Content != "assistant reply content" {
		t.Errorf("第二条消息内容不应变化: %s", msgs[1].Content)
	}

	results, err := store.SearchMessages("modified", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("期望 1 条搜索结果，实际 %d", len(results))
	}
	if results[0].Content != "modified message content" {
		t.Errorf("搜索结果内容不匹配: %s", results[0].Content)
	}

	results, err = store.SearchMessages("original", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("期望 0 条搜索结果（旧内容），实际 %d", len(results))
	}

	if err := store.EditMessage(id, 999, "测试"); err == nil {
		t.Error("编辑越界索引应返回错误")
	}

	if err := store.EditMessage(id, 0, ""); err == nil {
		t.Error("编辑空内容应返回错误")
	}
}

func NewSessionStoreFromPath(dbPath string) (*SessionStore, error) {
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// 对齐生产连接池配置（ch02 进程池）：备份校验连接同样限制上限。
	configurePool(db)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		_ = db.Close()
		return nil, err
	}
	_, _ = db.Exec("PRAGMA busy_timeout=5000")
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	var integrity string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
		_ = db.Close()
		return nil, err
	}
	if integrity != "ok" {
		_ = db.Close()
		return nil, fmt.Errorf("备份数据库完整性检查失败: %s", integrity)
	}
	return &SessionStore{db: db, dir: filepath.Dir(dbPath)}, nil
}

// TestExportImportPreservesActiveLeaf 导出/导入必须保真**活动叶子**（P6 分支）。
// 否则导入后分支会话退回线性行为——活动叶子丢失是静默的数据降级。
func TestExportImportPreservesActiveLeaf(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	sid, _ := store.CreateSession()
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
	entries, _ := store.GetMessagesRaw(sid)
	for _, e := range entries {
		if e.EntryType == EntryMessage {
			uids = append(uids, e.UID)
		}
	}
	// 切到中间叶子（分支状态）
	if err := store.SetActiveLeaf(sid, uids[1]); err != nil {
		t.Fatalf("SetActiveLeaf: %v", err)
	}

	exported, err := store.ExportSessionsJSON()
	if err != nil {
		t.Fatalf("ExportSessionsJSON: %v", err)
	}
	// 导出 JSON 里应含 activeLeafUid
	if !strings.Contains(string(exported), "activeLeafUid") {
		t.Fatal("导出 JSON 缺少 activeLeafUid 字段")
	}

	// 导入到全新库
	store.Close()
	isolatedHome(t)
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore(2): %v", err)
	}
	defer store2.Close()
	if err := store2.ImportSessionsJSON(exported); err != nil {
		t.Fatalf("ImportSessionsJSON: %v", err)
	}

	// 活动叶子应恢复为切过的那个
	leaf, err := activeLeafUID(store2.db, sid)
	if err != nil {
		t.Fatalf("activeLeafUID: %v", err)
	}
	if leaf != uids[1] {
		t.Fatalf("导入后活动叶子应恢复为 %s，实际 %s", uids[1], leaf)
	}
	// 投影也应只剩 2 条（分支语义完整恢复）
	msgs, err := store2.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("导入后投影应剩 2 条，实际 %d", len(msgs))
	}
}

// TestSessionStoreAuditA2 审计 A2 的存储层回归（2026-11-13），以子测试组织：
// 逐连接 PRAGMA / 外键级联 / 旧 JSON 迁移（先提交后删除）/ 备份恢复的
// 校验与退路。
//
// 历史注记（2026-11-13 火绒误报事件）：本组测试最初版本的 A6/A8 实现**批量把
// 数据文件改名成新扩展名**（.json→.json.migrated、.db→.db.pre-restore-<ms>），
// 命中安全软件的勒索行为启发式（火绒 ADV:Ransom/Genalocker.A），行为监控
// 直接终止了测试二进制（表现为全量序列中相邻测试处的静默死亡）。
// 生产实现已改为 copy/remove 消除该模式（见 §8.3），本组测试随之回到
// 常规运行；`task audit` 仍可单独运行本组。
func TestSessionStoreAuditA2(t *testing.T) {
	t.Run("PragmasOnFreshConnections", testPragmasOnFreshConnections)
	t.Run("ForeignKeyCascadeOnSessionDelete", testForeignKeyCascadeOnSessionDelete)
	t.Run("MigrateLegacyJSONRemovesAfterCommit", testMigrateLegacyJSONRemovesAfterCommit)
	t.Run("MigrateLegacyJSONDuplicateIDKeepsSource", testMigrateLegacyJSONDuplicateIDKeepsSource)
	t.Run("RestoreFromBackupRejectsInvalidBackup", testRestoreFromBackupRejectsInvalidBackup)
	t.Run("RestoreFromBackupKeepsRollbackCopy", testRestoreFromBackupKeepsRollbackCopy)
}

// testPragmasOnFreshConnections（审计 A2）：
// PRAGMA 必须逐连接生效。此前的 db.Exec("PRAGMA ...") 只打在池中的一条连接上，
// 其余连接带着驱动默认值运行——foreign_keys 因此静默失效。
// 实现：用同一 DSN **独立打开 4 个数据库句柄**——每个句柄的第一条连接就是
// 「池中一条全新的连接」，逐一断言。这正是要验证的性质（DSN 决定每条新连接
// 的 PRAGMA），且不构造「同时持有整个池」的压力形态。
func testPragmasOnFreshConnections(t *testing.T) {
	isolatedHome(t)
	dir := appDirOrFatal(t)
	dbPath := filepath.Join(dir, "sessions", "sessions.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		func() {
			// 每轮独立打开：第一条连接 = 池中的一条全新连接
			db, err := sql.Open("sqlite", sqliteDSN(dbPath))
			if err != nil {
				t.Fatalf("打开 %d: %v", i, err)
			}
			defer db.Close()
			configurePool(db)
			if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
				t.Fatalf("journal_mode %d: %v", i, err)
			}
			checks := []struct {
				pragma string
				want   string
			}{
				{"PRAGMA foreign_keys", "1"},
				{"PRAGMA synchronous", "1"}, // NORMAL
				{"PRAGMA cache_size", "-16000"},
				{"PRAGMA wal_autocheckpoint", "1000"},
				{"PRAGMA temp_store", "2"}, // MEMORY
			}
			for _, ck := range checks {
				var got string
				if err := db.QueryRow(ck.pragma).Scan(&got); err != nil {
					t.Fatalf("查询 %s (第 %d 次打开): %v", ck.pragma, i, err)
				}
				if got != ck.want {
					t.Errorf("第 %d 次打开的 %s = %q，应为 %q（PRAGMA 未逐连接生效）", i, ck.pragma, got, ck.want)
				}
			}
		}()
	}
}

// appDirOrFatal 测试辅助：取应用数据目录（隔离环境）。
func appDirOrFatal(t *testing.T) string {
	t.Helper()
	dir, err := appDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// testForeignKeyCascadeOnSessionDelete（审计 A2 的端到端证据）：
// messages/snapshots/redos/todos 的清理依赖 ON DELETE CASCADE。
// 绕过 DeleteSession 的手动 FTS 清理、直接 DELETE sessions，级联必须生效——
// 若外键在当前连接上失效（A2 修复前的默认路径），会静默留下孤儿行。
func testForeignKeyCascadeOnSessionDelete(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	sid, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.AppendMessage(sid, "user", "hello", "", false); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if _, err := store.db.Exec(`INSERT INTO todos (session_id, items_json, updated_at) VALUES (?, '[]', 0)`, sid); err != nil {
		t.Fatalf("INSERT todos: %v", err)
	}

	if _, err := store.db.Exec(`DELETE FROM sessions WHERE id = ?`, sid); err != nil {
		t.Fatalf("DELETE sessions: %v", err)
	}
	for _, tbl := range []string{"messages", "todos", "snapshots", "redos"} {
		var n int
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE session_id = ?", tbl)
		if err := store.db.QueryRow(q, sid).Scan(&n); err != nil {
			t.Fatalf("数孤儿行（%s）: %v", tbl, err)
		}
		if n != 0 {
			t.Errorf("外键级联失效：%s 残留 %d 条孤儿行", tbl, n)
		}
	}
}

// writeLegacyJSON 写一个旧版会话 JSON 文件（迁移测试辅助）。
func writeLegacyJSON(tb testing.TB, dir, id, content string) {
	tb.Helper()
	doc := map[string]any{
		"session": map[string]any{"id": id, "title": "旧-" + id, "createdAt": 1000, "updatedAt": 2000},
		"messages": []map[string]any{
			{"role": "user", "content": content},
		},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		tb.Fatal(err)
	}
}

// legacySessionsDir 返回隔离环境下的旧版会话 JSON 目录（迁移测试辅助）。
func legacySessionsDir(tb testing.TB) string {
	tb.Helper()
	home, err := appDir()
	if err != nil {
		tb.Fatal(err)
	}
	return filepath.Join(home, "sessions")
}

// testMigrateLegacyJSONRemovesAfterCommit（审计 A6）：
// 迁移成功后源文件必须「commit 之后再删除」——绝不在提交前动源文件；
// 删除（而非改名成新扩展名）同时避免触发安全软件的勒索行为启发式
// （火绒 ADV:Ransom/Genalocker.A 实测误报，见 ANALYSIS_LENS §8.3）。
func testMigrateLegacyJSONRemovesAfterCommit(t *testing.T) {
	isolatedHome(t)
	dir := legacySessionsDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLegacyJSON(t, dir, "legacy-1", "你好旧版")
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	msgs, err := store.GetMessages("legacy-1")
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "你好旧版" {
		t.Fatalf("迁移后应有 1 条消息「你好旧版」，实际 %+v", msgs)
	}
	if _, err := os.Stat(filepath.Join(dir, "legacy-1.json")); !os.IsNotExist(err) {
		t.Fatal("commit 成功后源文件应已删除（A6：先提交后删除）")
	}
	// 每文件事务内的 FTS 同步应生效
	hits, err := store.SearchMessages("你好旧版", 10, 0)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("迁移后的消息应可被全文搜索命中")
	}
}

// testMigrateLegacyJSONDuplicateIDKeepsSource（审计 A6）：
// 单文件迁移失败（会话 ID 重复）不得丢源文件、不得阻断其它文件。
func testMigrateLegacyJSONDuplicateIDKeepsSource(t *testing.T) {
	isolatedHome(t)
	dir := legacySessionsDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLegacyJSON(t, dir, "a", "来自A") // 与 b 同 ID：后者迁移必失败
	// b.json 与 a.json 同会话 ID：手动写一份不同内容的同 ID 文件
	doc := map[string]any{
		"session":  map[string]any{"id": "a", "title": "旧-b", "createdAt": 1000, "updatedAt": 2000},
		"messages": []map[string]any{{"role": "user", "content": "来自B"}},
	}
	data, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, "b.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewSessionStore() // 必须成功，不能因单文件失败起不来
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	// a.json 先迁入（ReadDir 字典序）→ commit 后删除；b.json 因主键冲突跳过且源文件保留
	if _, err := os.Stat(filepath.Join(dir, "a.json")); !os.IsNotExist(err) {
		t.Fatal("a.json 迁移成功后应已删除（A6：先提交后删除）")
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); err != nil {
		t.Fatal("b.json 迁移失败后源文件必须保留（A6：绝不删除未入库的数据）")
	}
	msgs, err := store.GetMessages("a")
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "来自A" {
		t.Fatalf("应只迁入 a.json 的消息，实际 %+v", msgs)
	}
}

// testRestoreFromBackupRejectsInvalidBackup（审计 A8）：
// 恢复一个非 SQLite 文件必须被校验拦下，且当前数据库分毫未动、不留半恢复状态。
func testRestoreFromBackupRejectsInvalidBackup(t *testing.T) {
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
	if err := store.AppendMessage(sid, "user", "当前数据", "", false); err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(store.dir, "backups", "junk.db")
	if err := os.MkdirAll(filepath.Dir(junk), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(junk, []byte("this is definitely not a sqlite database file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreFromBackup(junk); err == nil {
		t.Fatal("垃圾文件必须被 quick_check 校验拒绝")
	}
	// 当前库不受影响：可继续读写
	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "当前数据" {
		t.Fatalf("校验失败后当前库必须分毫未动，实际 %+v", msgs)
	}
	if err := store.AppendMessage(sid, "assistant", "仍可写", "", false); err != nil {
		t.Fatalf("校验失败后数据库应仍可写: %v", err)
	}
}

// testRestoreFromBackupKeepsRollbackCopy（审计 A8）：
// 恢复覆盖当前库前，必须把当前库改名保留为 .pre-restore-<ms> 副本。
func testRestoreFromBackupKeepsRollbackCopy(t *testing.T) {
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
	if err := store.AppendMessage(sid, "user", "备份前", "", false); err != nil {
		t.Fatal(err)
	}
	bp, err := store.CreateBackup()
	if err != nil || bp == "" {
		t.Fatalf("CreateBackup: %v %q", err, bp)
	}
	if err := store.AppendMessage(sid, "user", "备份后", "", false); err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreFromBackup(bp); err != nil {
		t.Fatalf("RestoreFromBackup: %v", err)
	}
	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Content != "备份前" {
		t.Fatalf("恢复后应回到备份点，实际 %+v", msgs)
	}
	matches, err := filepath.Glob(filepath.Join(store.dir, "sessions.db.pre-restore-*"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("应保留恢复前的数据库副本（A8 退路），matches=%v err=%v", matches, err)
	}
}
