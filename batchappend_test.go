package main

// batchappend_test.go —— `BatchAppendMessage` 的回归测试。
//
// 背景：这个方法此前**完全没有测试**，而 ANALYSIS §4「已知偏差」第 4 条把它描述成
// 「INSERT 不含 attachments 列，若将来启用需补齐」，读起来像个潜在缺陷。
// 实测与源码都表明它其实**不是缺陷**：
//
//   - 标准路径（AppendMessageFull）对空附件写的是 **NULL**（见 1746 行注释
//     「空的 attachments/diffs/usage 会被存为 NULL」），读取端对 NULL 就是
//     `Attachments == nil`；
//   - `BatchAppendMessage` 的签名是 `[][4]string`，**根本没有附件入参**，
//     因此恒写 NULL —— 与标准路径的「无附件」表示完全一致。
//
// 也就是说：它的能力边界是「不支持附件」，而不是「会静默丢附件」。
// 本测试把这条结论变成可执行的事实，避免下次读文档的人再误判。
//
// 若将来真要用它写带附件的消息，正确做法是扩展签名（而不是往 INSERT 里补列，
// 因为那时并没有附件数据可写）。

import (
	"testing"
)

func TestBatchAppendMessageRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}

	batch := [][4]string{
		{"user", "第一条", "", "true"},
		{"assistant", "第二条", "思考中", "false"},
		{"user", "第三条", "", "false"},
	}
	if err := store.BatchAppendMessage(id, batch); err != nil {
		t.Fatalf("BatchAppendMessage: %v", err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("应有 3 条消息，得到 %d", len(msgs))
	}
	for i, want := range []string{"user", "assistant", "user"} {
		if msgs[i].Role != want {
			t.Fatalf("第 %d 条 role=%q，期望 %q", i, msgs[i].Role, want)
		}
	}
	if msgs[1].Content != "第二条" || msgs[1].Reasoning != "思考中" {
		t.Fatalf("内容/推理未正确落盘: %+v", msgs[1])
	}
}

// TestBatchAppendMessageAttachmentsStayNil 钉住「批量写入 = 无附件」这一契约。
func TestBatchAppendMessageAttachmentsStayNil(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}

	if err := store.BatchAppendMessage(id, [][4]string{{"user", "带附件吗", "", "false"}}); err != nil {
		t.Fatal(err)
	}
	// 同时用标准路径写一条「显式无附件」的消息做对照。
	if err := store.AppendMessageWithAttachments(id, "assistant", "对照", "", nil, false); err != nil {
		t.Fatal(err)
	}

	msgs, err := store.GetMessages(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("应有 2 条消息，得到 %d", len(msgs))
	}
	// 关键断言：两条路径读回的附件都是 nil —— 表示方式一致，没有「NULL vs []」的分裂。
	for i, m := range msgs {
		if m.Attachments != nil {
			t.Fatalf("第 %d 条消息附件应为 nil（无附件），得到 %+v", i, m.Attachments)
		}
	}
}

// TestBatchAppendMessageAutoTitle 验证批量写入也遵守「首条 + autoTitle 才自动命名」。
func TestBatchAppendMessageAutoTitle(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	// 首条 autoTitle=false：不应命名。
	if err := store.BatchAppendMessage(id, [][4]string{{"user", "不该成为标题", "", "false"}}); err != nil {
		t.Fatal(err)
	}
	if title := sessionTitle(t, store, id); title == "不该成为标题" {
		t.Fatal("autoTitle=false 时不应自动命名")
	}

	id2, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BatchAppendMessage(id2, [][4]string{{"user", "应该成为标题", "", "true"}}); err != nil {
		t.Fatal(err)
	}
	if title := sessionTitle(t, store, id2); title != "应该成为标题" {
		t.Fatalf("autoTitle=true 时应命名为「应该成为标题」，得到 %q", title)
	}
}

// sessionTitle 读取会话标题（测试辅助）。
func sessionTitle(t *testing.T, store *SessionStore, id string) string {
	t.Helper()
	var title string
	if err := store.db.QueryRow("SELECT title FROM sessions WHERE id=?", id).Scan(&title); err != nil {
		t.Fatalf("读取标题失败: %v", err)
	}
	return title
}
