package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// TestWorkspaceCRUD 验证工作区增删改查与计数。
func TestWorkspaceCRUD(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	// 初始应含默认工作区（自动创建）
	ws, err := store.ListWorkspaces()
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	if len(ws) == 0 {
		t.Fatal("初始应至少有一个工作区（默认）")
	}

	// 新建工作区并绑定目录
	id, err := store.CreateWorkspace("db", `D:\tools\db`)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	ws, _ = store.ListWorkspaces()
	if len(ws) != 2 {
		t.Fatalf("新建后期望 2 个工作区，实际 %d", len(ws))
	}
	found := false
	for _, w := range ws {
		if w.ID == id && w.Name == "db" && w.Path == `D:\tools\db` {
			found = true
		}
	}
	if !found {
		t.Fatalf("新建工作区未出现在列表: %+v", ws)
	}

	// 重命名
	if err := store.RenameWorkspace(id, "数据库工具"); err != nil {
		t.Fatalf("RenameWorkspace: %v", err)
	}
	ws, _ = store.ListWorkspaces()
	for _, w := range ws {
		if w.ID == id && w.Name != "数据库工具" {
			t.Fatalf("重命名失败: %+v", w)
		}
	}

	// 校验空名称拒绝
	if _, err := store.CreateWorkspace("  ", ""); err == nil {
		t.Fatal("空工作区名称应被拒绝")
	}
	if err := store.RenameWorkspace(id, "  "); err == nil {
		t.Fatal("重命名为空应被拒绝")
	}
}

// TestSessionInWorkspace 验证会话归属工作区 + 归档语义。
func TestSessionInWorkspace(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	wsID, err := store.CreateWorkspace("dev", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	// 默认工作区也应存在
	defID, err := store.CreateSession() // 默认工作区
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sid, err := store.CreateSessionInWorkspace(wsID)
	if err != nil {
		t.Fatalf("CreateSessionInWorkspace: %v", err)
	}
	if err := store.AppendMessage(sid, "user", "hello workspace", "", true); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	// 按工作区列出：dev 区仅 1 个会话
	sessions, err := store.ListSessionsByWorkspace(wsID, false)
	if err != nil {
		t.Fatalf("ListSessionsByWorkspace: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != sid {
		t.Fatalf("dev 工作区期望 1 个会话，实际 %+v", sessions)
	}
	// 默认工作区 1 个会话
	defSessions, _ := store.ListSessionsByWorkspace(defaultWorkspaceID, false)
	if len(defSessions) != 1 || defSessions[0].ID != defID {
		t.Fatalf("默认工作区期望 1 个会话，实际 %+v", defSessions)
	}

	// 归档后默认视图隐藏，归档视图可见
	if err := store.ArchiveSession(sid, true); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	active, _ := store.ListSessionsByWorkspace(wsID, false)
	if len(active) != 0 {
		t.Fatalf("归档后默认视图应隐藏，实际 %d", len(active))
	}
	all, _ := store.ListSessionsByWorkspace(wsID, true)
	if len(all) != 1 || !all[0].Archived {
		t.Fatalf("归档视图应含归档会话: %+v", all)
	}
	// 取消归档
	if err := store.ArchiveSession(sid, false); err != nil {
		t.Fatalf("ArchiveSession false: %v", err)
	}
	active, _ = store.ListSessionsByWorkspace(wsID, false)
	if len(active) != 1 {
		t.Fatalf("取消归档后应可见，实际 %d", len(active))
	}
}

// TestDeleteWorkspaceCascade 验证删除工作区级联删除其会话与消息。
func TestDeleteWorkspaceCascade(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()

	wsID, err := store.CreateWorkspace("temp", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	sid, err := store.CreateSessionInWorkspace(wsID)
	if err != nil {
		t.Fatalf("CreateSessionInWorkspace: %v", err)
	}
	if err := store.AppendMessage(sid, "user", "将被删除", "", true); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := store.DeleteWorkspace(wsID); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	// 工作区应消失，会话应消失
	ws, _ := store.ListWorkspaces()
	for _, w := range ws {
		if w.ID == wsID {
			t.Fatalf("工作区应被删除: %+v", w)
		}
	}
	if _, err := store.GetSession(sid); err == nil {
		t.Fatal("工作区删除后其会话应被级联删除")
	}
	// 删除最后一个工作区应被拒绝
	if err := store.DeleteWorkspace(defaultWorkspaceID); err == nil {
		t.Fatal("删除最后一个工作区应被拒绝")
	}
}

// TestMigrateV2ToV3 验证 v2 数据库（无工作区列）渐进迁移到 v3。
// 旧会话应被归入默认工作区，数据不丢失。
func TestMigrateV2ToV3(t *testing.T) {
	isolatedHome(t)
	// 手工构造一个 v2 库（sessions 无 workspace_id/archived，无 workspaces 表，schema_version=2）
	dbDir := filepath.Join(t.TempDir(), "deepseek-desktop", "sessions")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dbDir, "sessions.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	v2DDL := `
CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '新对话', pinned INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL, reasoning TEXT, created_at INTEGER NOT NULL);
CREATE VIRTUAL TABLE messages_fts USING fts5(content, session_id, role, tokenize='trigram');
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
CREATE TABLE app_config (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`
	if _, err := raw.Exec(v2DDL); err != nil {
		t.Fatalf("v2 DDL: %v", err)
	}
	if _, err := raw.Exec("INSERT INTO schema_version (version) VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	// 插入一条旧会话（无工作区）
	if _, err := raw.Exec(
		"INSERT INTO sessions (id, title, pinned, created_at, updated_at) VALUES ('legacy-1', '旧会话', 0, 1000, 1000)",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(
		"INSERT INTO messages (session_id, role, content, reasoning, created_at) VALUES ('legacy-1', 'user', '旧消息', '', 1000)",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(
		"INSERT INTO messages_fts(rowid, content, session_id, role) SELECT id, content, session_id, role FROM messages",
	); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	// 直接调用 migrateSchema(2) 验证列添加与数据归位（在独立连接上）。
	// 先建 workspaces 表（模拟 schema 常量已执行 CREATE TABLE IF NOT EXISTS）。
	verify, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Close()
	if _, err := verify.Exec("CREATE TABLE IF NOT EXISTS workspaces (id TEXT PRIMARY KEY, name TEXT NOT NULL, path TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	st := &SessionStore{db: verify}
	if err := st.migrateSchema(2); err != nil {
		t.Fatalf("migrateSchema(2): %v", err)
	}
	// 默认工作区存在
	var wsCount int
	if err := verify.QueryRow("SELECT COUNT(*) FROM workspaces WHERE id=?", defaultWorkspaceID).Scan(&wsCount); err != nil {
		t.Fatal(err)
	}
	if wsCount != 1 {
		t.Fatalf("默认工作区应存在，实际 %d", wsCount)
	}
	// 旧会话归位
	var wsID string
	if err := verify.QueryRow("SELECT workspace_id FROM sessions WHERE id='legacy-1'").Scan(&wsID); err != nil {
		t.Fatal(err)
	}
	if wsID != defaultWorkspaceID {
		t.Fatalf("旧会话应归入默认工作区，实际 %q", wsID)
	}
	// 消息仍在
	var msgCount int
	if err := verify.QueryRow("SELECT COUNT(*) FROM messages WHERE session_id='legacy-1'").Scan(&msgCount); err != nil {
		t.Fatal(err)
	}
	if msgCount != 1 {
		t.Fatalf("迁移后消息应保留，实际 %d", msgCount)
	}
}
