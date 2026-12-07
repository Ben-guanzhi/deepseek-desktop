package main

// U 组 Claude / DeepSeek 导入测试。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeImportNewFormat(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Claude 新导出：chat_messages + sender + parent_message_uuid（ISO8601 时间）
	conv := map[string]any{
		"uuid":       "conv-claude-1",
		"name":       "Claude 合成会话",
		"created_at": "2025-01-01T10:00:00.000Z",
		"updated_at": "2025-01-01T10:05:00.000Z",
		"chat_messages": []any{
			map[string]any{
				"uuid": "m1", "sender": "human", "text": "解释一下尾递归",
				"parent_message_uuid": "00000000-0000-4000-8000-000000000000",
				"created_at":          "2025-01-01T10:00:00.000Z",
			},
			map[string]any{
				"uuid": "m2", "sender": "assistant", "text": "尾递归是……",
				"parent_message_uuid": "m1",
				"created_at":          "2025-01-01T10:00:30.000Z",
				"model":               "claude-sonnet-4",
			},
			map[string]any{
				"uuid": "m3", "sender": "human", "text": "举个例子",
				"parent_message_uuid": "m2",
				"created_at":          "2025-01-01T10:01:00.000Z",
			},
			map[string]any{
				"uuid": "m4", "sender": "assistant", "text": "例：累加器形态的阶乘",
				"parent_message_uuid": "m3",
				"created_at":          "2025-01-01T10:01:30.000Z",
				"model":               "claude-sonnet-4",
			},
		},
	}
	path := filepath.Join(t.TempDir(), "claude.json")
	data, _ := json.Marshal(conv)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	previews, err := store.ClaudeImportPreviewFile(path)
	if err != nil {
		t.Fatalf("PreviewFile: %v", err)
	}
	if len(previews) != 1 || previews[0].MessageCount != 4 {
		t.Fatalf("应 1 会话 4 消息: %+v", previews)
	}
	if previews[0].Model != "claude-sonnet-4" {
		t.Fatalf("模型应取 assistant 的 model 字段: %+v", previews[0])
	}

	res := store.ClaudeImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("应导入 1: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 4 {
		t.Fatalf("导入后 4 条，实际 %d", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[0].Content != "解释一下尾递归" {
		t.Fatalf("首条不符: %+v", msgs[0])
	}
	// ISO8601 时间保真（10:00:00Z → 毫秒）
	ses, _ := store.GetSession(res.NewIDs[0])
	if ses == nil || ses.CreatedAt == 0 {
		t.Fatalf("createdAt 应回写: %+v", ses)
	}
}

func TestClaudeImportLegacyLinear(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 旧导出：messages[{role, content}] 线性
	conv := map[string]any{
		"name": "旧线性会话",
		"messages": []any{
			map[string]any{"role": "human", "content": "你好"},
			map[string]any{"role": "assistant", "content": "你好！"},
		},
	}
	path := filepath.Join(t.TempDir(), "legacy.json")
	data, _ := json.Marshal(conv)
	_ = os.WriteFile(path, data, 0o644)
	res := store.ClaudeImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("旧形态应导入: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 2 || msgs[0].Content != "你好" {
		t.Fatalf("旧形态消息不符: %+v", msgs)
	}
}

func TestDeepseekImportExporterForm(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// exporter 形态：messages[].content = {thinking_chain, final_answer}
	conv := map[string]any{
		"metadata": map[string]any{
			"title": "DeepSeek 合成会话", "model": "deepseek-chat", "conversation_id": "ds-1",
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "什么是默克尔树", "timestamp": 1700000000},
			map[string]any{
				"role":      "assistant",
				"content":   map[string]any{"thinking_chain": "先定义结构", "final_answer": "默克尔树是一种哈希树"},
				"timestamp": 1700000030,
			},
		},
	}
	path := filepath.Join(t.TempDir(), "deepseek.json")
	data, _ := json.Marshal(conv)
	_ = os.WriteFile(path, data, 0o644)

	previews, err := store.DeepseekImportPreviewFile(path)
	if err != nil {
		t.Fatalf("PreviewFile: %v", err)
	}
	if len(previews) != 1 || previews[0].MessageCount != 2 {
		t.Fatalf("应 1 会话 2 消息: %+v", previews)
	}
	if previews[0].Model != "deepseek-chat" {
		t.Fatalf("模型应来自 metadata: %+v", previews[0])
	}

	res := store.DeepseekImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("应导入 1: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 2 {
		t.Fatalf("导入后 2 条，实际 %d", len(msgs))
	}
	if msgs[1].Reasoning != "先定义结构" || msgs[1].Content != "默克尔树是一种哈希树" {
		t.Fatalf("thinking_chain 应进 Reasoning、final_answer 进正文: %+v", msgs[1])
	}
}

func TestDeepseekImportChatMappingForm(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// chat 形态：mapping + fragments（REQUEST/RESPONSE）+ first-child 主线
	conv := map[string]any{
		"id": "ds-chat-1", "title": "Chat 形态会话",
		"inserted_at": 1700000000000, "updated_at": 1700000100000,
		"mapping": map[string]any{
			"root": map[string]any{"parent": nil, "children": []string{"n1"}},
			"n1": map[string]any{
				"parent": "root", "children": []string{"n2"},
				"message": map[string]any{
					"fragments": []any{map[string]any{"type": "REQUEST", "content": "第一个问题"}},
				},
			},
			"n2": map[string]any{
				"parent": "n1", "children": []string{},
				"message": map[string]any{
					"model":     "deepseek-reasoner",
					"fragments": []any{map[string]any{"type": "RESPONSE", "content": "第一个回答"}},
				},
			},
		},
	}
	path := filepath.Join(t.TempDir(), "chat.json")
	data, _ := json.Marshal(conv)
	_ = os.WriteFile(path, data, 0o644)

	res := store.DeepseekImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("chat 形态应导入: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 2 || msgs[0].Role != "user" || msgs[1].Role != "assistant" {
		t.Fatalf("fragments REQUEST/RESPONSE 角色不符: %+v", msgs)
	}
}
