package main

// V 组通用兜底导入测试（数组/包装/JSONL/字段别名/tool 折叠/失败形态）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenericImportArray(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 数组形态：{role, content}（含 sender 别名 + tool 折叠 + 秒级时间戳）
	path := filepath.Join(t.TempDir(), "arr.json")
	_ = os.WriteFile(path, []byte(`[
		{"role":"user","content":"数组形态的问题","timestamp":1700000000},
		{"sender":"bot","text":"数组形态的回答"},
		{"role":"tool","content":"工具输出内容"},
		{"role":"assistant","content":"收尾"}
	]`), 0o644)

	previews, err := store.GenericImportPreviewFile(path)
	if err != nil {
		t.Fatalf("PreviewFile: %v", err)
	}
	if len(previews) != 1 || previews[0].MessageCount != 4 {
		t.Fatalf("应 1 会话 4 消息: %+v", previews)
	}
	res := store.GenericImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("应导入 1: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 4 {
		t.Fatalf("导入后 4 条，实际 %d", len(msgs))
	}
	// sender 别名 → assistant；tool → user 前缀折叠
	if msgs[1].Role != "assistant" || msgs[1].Content != "数组形态的回答" {
		t.Fatalf("sender 别名归一不符: %+v", msgs[1])
	}
	if msgs[2].Role != "user" || !strings.HasPrefix(msgs[2].Content, "[工具结果]") {
		t.Fatalf("tool 折叠不符: %+v", msgs[2])
	}
}

func TestGenericImportWrappedConversations(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// {conversations:[{title, messages:[...]}]}——两个子会话
	path := filepath.Join(t.TempDir(), "wrapped.json")
	_ = os.WriteFile(path, []byte(`{"conversations":[
		{"title":"第一个","messages":[{"role":"user","content":"Q1"},{"role":"assistant","content":"A1"}]},
		{"title":"第二个","messages":[{"role":"user","content":"Q2"},{"role":"assistant","content":"A2"}]}
	]}`), 0o644)

	previews, err := store.GenericImportPreviewFile(path)
	if err != nil {
		t.Fatalf("PreviewFile: %v", err)
	}
	if len(previews) != 2 {
		t.Fatalf("应 2 个会话，实际 %d", len(previews))
	}
	res := store.GenericImportExecute([]string{path})
	if res.Imported != 2 {
		t.Fatalf("应导入 2: %+v", res)
	}
	// 标题保真
	ses1, _ := store.GetSession(res.NewIDs[0])
	if ses1 == nil || ses1.Title != "第一个" {
		t.Fatalf("标题应保真: %+v", ses1)
	}
}

func TestGenericImportJSONL(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// JSONL：每行一个 {role, content}，含坏行
	path := filepath.Join(t.TempDir(), "log.jsonl")
	_ = os.WriteFile(path, []byte(
		"{\"role\":\"user\",\"content\":\"jsonl 第一问\"}\n"+
			"这不是JSON\n"+
			"{\"role\":\"assistant\",\"content\":\"jsonl 回答\"}\n"), 0o644)
	res := store.GenericImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("JSONL 应导入: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 2 {
		t.Fatalf("坏行外应 2 条，实际 %d", len(msgs))
	}
}

func TestGenericImportFailureForms(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 非 JSON
	bad := filepath.Join(t.TempDir(), "bad.txt")
	_ = os.WriteFile(bad, []byte("纯文本不是 JSON"), 0o644)
	if _, err := store.GenericImportPreviewFile(bad); err == nil {
		t.Fatal("非 JSON 应报错")
	}
	// 空数组
	empty := filepath.Join(t.TempDir(), "empty.json")
	_ = os.WriteFile(empty, []byte("[]"), 0o644)
	if _, err := store.GenericImportPreviewFile(empty); err == nil {
		t.Fatal("空数组（无 role/content）应报错")
	}
	// 未识别包装
	unknown := filepath.Join(t.TempDir(), "unknown.json")
	_ = os.WriteFile(unknown, []byte(`{"foo":"bar"}`), 0o644)
	if _, err := store.GenericImportPreviewFile(unknown); err == nil {
		t.Fatal("未识别形态应报错")
	}
}

// TestGenericImportReasoningAndTruncation（审计 W1，2026-11-21）：
// 通用兜底补齐两处跨源一致性缺口——对象 content 的 thinking_chain → Reasoning、
// tool 结果 8000 字截断（与 DSH/ChatGPT 一致）。
func TestGenericImportReasoningAndTruncation(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// thinking_chain 对象形态 + 超长 tool 结果
	longTool := strings.Repeat("X", 9000)
	path := filepath.Join(t.TempDir(), "reason.json")
	_ = os.WriteFile(path, []byte(`[
		{"role":"user","content":"问"},
		{"role":"assistant","content":{"thinking_chain":"推理链内容","final_answer":"最终回答"}},
		{"role":"tool","content":"`+longTool+`"}
	]`), 0o644)

	res := store.GenericImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("应导入 1: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 3 {
		t.Fatalf("应 3 条，实际 %d", len(msgs))
	}
	// thinking_chain → Reasoning（此前被丢弃）
	if msgs[1].Reasoning != "推理链内容" || msgs[1].Content != "最终回答" {
		t.Fatalf("thinking_chain 应进 Reasoning: %+v", msgs[1])
	}
	// tool 结果 8000 截断（此前无截断）
	if len(msgs[2].Content) > 8100 || !strings.Contains(msgs[2].Content, "导入时截断") {
		t.Fatalf("tool 结果应 8000 截断: len=%d", len(msgs[2].Content))
	}
}
