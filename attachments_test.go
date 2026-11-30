package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// TestBuildReqMessagesPlain 无附件 → content 为纯文本字符串。
func TestBuildReqMessagesPlain(t *testing.T) {
	msgs, err := buildReqMessages([]ChatMessage{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(msgs))
	}
	var content string
	if err := json.Unmarshal(msgs[0].Content, &content); err != nil {
		t.Fatalf("无附件 content 应为字符串: %v", err)
	}
	if content != "hi" {
		t.Fatalf("content 不符: %q", content)
	}
}

// TestBuildReqMessagesMultimodal 有附件 → content 为多模态数组。
func TestBuildReqMessagesMultimodal(t *testing.T) {
	msgs, err := buildReqMessages([]ChatMessage{{
		Role:    "user",
		Content: "看图",
		Attachments: []MessageAttachment{
			{Type: "image", Name: "a.png", Mime: "image/png", Data: "data:image/png;base64,AAAA"},
			{Type: "file", Name: "note.txt", Mime: "text/plain", Data: "hello"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var parts []map[string]any
	if err := json.Unmarshal(msgs[0].Content, &parts); err != nil {
		t.Fatalf("有附件 content 应为数组: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("期望 3 个 part，实际 %d", len(parts))
	}
	if parts[0]["type"] != "text" || parts[0]["text"] != "看图" {
		t.Fatalf("文本 part 不符: %+v", parts[0])
	}
	img, _ := parts[1]["image_url"].(map[string]any)
	if parts[1]["type"] != "image_url" || img["url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("图片 part 不符: %+v", parts[1])
	}
	if parts[2]["type"] != "text" || parts[2]["text"] != "【附件 note.txt】\nhello" {
		t.Fatalf("文件 part 不符: %+v", parts[2])
	}
}

// TestNewChatRequestMultimodal 请求体经 buildReqMessages 后 wire 格式正确。
func TestNewChatRequestMultimodal(t *testing.T) {
	req, err := newChatRequest(context.Background(), "http://127.0.0.1:8326/v1", "key",
		"deepseek-account/deepseek-flash",
		[]ChatMessage{{Role: "user", Content: "看图",
			Attachments: []MessageAttachment{{Type: "image", Name: "x.png", Mime: "image/png", Data: "data:image/png;base64,QQ=="}}}},
		"high")
	if err != nil {
		t.Fatal(err)
	}
	var sr struct {
		Model    string `json:"model"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(mustReadAll(t, req), &sr); err != nil {
		t.Fatal(err)
	}
	if sr.Model != "deepseek-account/deepseek-flash" {
		t.Fatalf("模型不符: %q", sr.Model)
	}
	var parts []map[string]any
	if err := json.Unmarshal(sr.Messages[0].Content, &parts); err != nil {
		t.Fatalf("content 应为数组: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("期望 2 parts，实际 %d", len(parts))
	}
}

// TestAppendMessageWithAttachments 持久化带附件消息并回读。
func TestAppendMessageWithAttachments(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	atts := []MessageAttachment{{Type: "image", Name: "a.png", Mime: "image/png", Data: "data:image/png;base64,AAAA"}}
	if err := store.AppendMessageWithAttachments(sid, "user", "看图", "", atts, true); err != nil {
		t.Fatalf("AppendMessageWithAttachments: %v", err)
	}
	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(msgs))
	}
	if len(msgs[0].Attachments) != 1 || msgs[0].Attachments[0].Name != "a.png" {
		t.Fatalf("附件回读不符: %+v", msgs[0].Attachments)
	}
}

// TestMigrateV3ToV4 验证 v3 库（messages 无 attachments 列）渐进迁移到 v4。
func TestMigrateV3ToV4(t *testing.T) {
	isolatedHome(t)
	// 构造 v3 库：sessions 含 workspace 列，messages 无 attachments，版本=3
	store, err := NewSessionStore() // 先建 v4 库
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	// 直接对 store 的 db 无法访问（已关闭）；用 SQL 降级模拟：打开同路径，删掉 attachments 列不可行。
	// 改为在独立临时库构造 v3 DDL 并迁移。
	tmp := t.TempDir()
	dbPath := tmp + "/v3.db"
	raw, err := openTestDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	v3DDL := `
CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '新对话', pinned INTEGER NOT NULL DEFAULT 0, workspace_id TEXT, archived INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE workspaces (id TEXT PRIMARY KEY, name TEXT NOT NULL, path TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT NOT NULL, reasoning TEXT, created_at INTEGER NOT NULL);
CREATE VIRTUAL TABLE messages_fts USING fts5(content, session_id, role, tokenize='trigram');
CREATE TABLE schema_version (version INTEGER PRIMARY KEY);
CREATE TABLE app_config (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`
	if _, err := raw.Exec(v3DDL); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO schema_version (version) VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	st := &SessionStore{db: raw}
	if err := st.migrateSchema(3); err != nil {
		t.Fatalf("migrateSchema(3): %v", err)
	}
	if !columnExists(raw, "messages", "attachments") {
		t.Fatal("迁移后 messages 应有 attachments 列")
	}
}

// mustReadAll 读取请求体全部内容（测试辅助）。
func mustReadAll(t *testing.T, req *http.Request) []byte {
	t.Helper()
	b, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// openTestDB 打开一个临时 SQLite 库（测试辅助）。
func openTestDB(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path)
}
