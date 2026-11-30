package main

// T 组 ChatGPT 导入测试：合成 conversations.json（含分支/regenerate/工具调用/
// thoughts/系统注入/图像占位）→ 线性主线提取 → 落库。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeChatgptFixture 生成合成 conversations.json。
func writeChatgptFixture(t *testing.T, dir string) string {
	t.Helper()
	// 树形态：
	// root ── u1 ── a1(text) ── a2(tool-call: bash) ── t1(tool result) ── a3(final)
	//                └── a1b（regenerate 落选——不在主线）
	// u2 ── a4（thoughts + final）挂在 a3 后
	// 伪 assistant（model_set_context）跳过
	m := map[string]any{
		"root": map[string]any{"id": "root", "parent": nil, "children": []string{"u1"}, "message": nil},
		"u1":   nodeMsg("u1", "root", []string{"a1", "a1b"}, "user", "text", "帮我查一下磁盘占用", 1700000100),
		"a1":   nodeMsg("a1", "u1", []string{"a1b", "a2"}, "assistant", "text", "好的，我用命令查一下", 1700000105),
		"a1b":  nodeMsg("a1b", "a1", []string{}, "assistant", "text", "（落选的分支回答）", 1700000106),
		"a2":   nodeMsg("a2", "a1", []string{"t1"}, "assistant", "text", "运行 df -h", 1700000110),
		"t1":   nodeMsg("t1", "a2", []string{"a3"}, "tool", "text", "Filesystem  Size ...\n/dev/sda1  80G  60G  20G  75%", 1700000111),
		"a3":   nodeMsg("a3", "t1", []string{"u2"}, "assistant", "text", "磁盘占用 75%，主要是 X 目录", 1700000115),
		"u2":   nodeMsg("u2", "a3", []string{"a4"}, "user", "text", "详细说说 X 目录", 1700000120),
		"a4":   nodeMsg("a4", "u2", []string{}, "assistant", "thoughts", "最终回答", 1700000125),
	}
	// a2 加工具调用形态（recipient=bash + parts[0]=命令 JSON）
	m["a2"] = map[string]any{
		"id": "a2", "parent": "a1", "children": []string{"t1"},
		"message": map[string]any{
			"id": "a2", "author": map[string]any{"role": "assistant"},
			"create_time": 1700000110.0,
			"content":     map[string]any{"content_type": "text", "parts": []any{`{"command":["df","-h"]}`}},
			"recipient":   "bash",
			"metadata":    map[string]any{"model_slug": "gpt-4o"},
		},
	}
	// a4 加 thoughts（思考摘要）+ text parts
	m["a4"] = map[string]any{
		"id": "a4", "parent": "u2", "children": []string{},
		"message": map[string]any{
			"id": "a4", "author": map[string]any{"role": "assistant"},
			"create_time": 1700000125.0,
			"content": map[string]any{
				"content_type": "thoughts",
				"thoughts": []any{
					map[string]any{"summary": "分析 X", "content": "X 目录是大文件所在"},
				},
				"parts": []any{"X 目录占 50G，主要是模型缓存"},
			},
			"recipient": "all",
			"end_turn":  true,
			"metadata":  map[string]any{"model_slug": "gpt-4o"},
		},
	}
	// 伪 assistant 系统注入（应跳过）
	m["sys1"] = map[string]any{
		"id": "sys1", "parent": "u1", "children": []string{},
		"message": map[string]any{
			"id": "sys1", "author": map[string]any{"role": "assistant"},
			"create_time": 1700000101.0,
			"content":     map[string]any{"content_type": "text", "parts": []any{"model_set_context: {hidden}"}},
			"recipient":   "all",
		},
	}

	conv := map[string]any{
		"title":           "磁盘占用分析",
		"create_time":     1700000100.0,
		"update_time":     1700000125.0,
		"conversation_id": "conv-abc",
		"current_node":    "a4",
		"mapping":         m,
	}
	data, _ := json.MarshalIndent([]any{conv}, "", " ")
	path := filepath.Join(dir, "conversations.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// nodeMsg 简单文本节点构造。
func nodeMsg(id, parent string, children []string, role, ct, text string, createTime int64) map[string]any {
	parts := []any{}
	if ct == "text" || ct == "thoughts" {
		parts = []any{text}
	}
	return map[string]any{
		"id": id, "parent": parent, "children": children,
		"message": map[string]any{
			"id": id, "author": map[string]any{"role": role},
			"create_time": float64(createTime),
			"content":     map[string]any{"content_type": ct, "parts": parts},
			"recipient":   "all",
		},
	}
}

func TestChatgptImportSynthetic(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	path := writeChatgptFixture(t, t.TempDir())

	// 预览（绑定层）
	previews, err := store.ChatgptImportPreviewFile(path)
	if err != nil {
		t.Fatalf("PreviewFile: %v", err)
	}
	if len(previews) != 1 {
		t.Fatalf("应解析出 1 个会话，实际 %d", len(previews))
	}
	pv := previews[0]
	if pv.Title != "磁盘占用分析" || pv.Model != "gpt-4o" {
		t.Fatalf("标题/模型不符: %+v", pv)
	}
	// 主线：u1 → a1 → a2(工具) → t1(结果) → a3 → u2 → a4
	// 折叠后：user / assistant / [工具调用] / [工具结果] / assistant / user / assistant(thoughts) = 7 条
	if pv.MessageCount != 7 {
		t.Fatalf("主线折叠后应 7 条，实际 %d（error=%q）", pv.MessageCount, pv.Error)
	}
	if pv.Error != "" {
		t.Fatalf("预览不应报错: %s", pv.Error)
	}

	// 导入（绑定层）
	res := store.ChatgptImportExecute([]string{path})
	if res.Imported != 1 {
		t.Fatalf("应导入 1: %+v", res)
	}
	msgs, _ := store.GetMessages(res.NewIDs[0])
	if len(msgs) != 7 {
		t.Fatalf("导入后 7 条，实际 %d", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[0].Content != "帮我查一下磁盘占用" {
		t.Fatalf("首条不符: %+v", msgs[0])
	}
	if !strings.Contains(msgs[2].Content, "[工具调用] bash(command=[df -h])") {
		t.Fatalf("工具调用摘要不符: %q", msgs[2].Content)
	}
	if !strings.HasPrefix(msgs[3].Content, "[工具结果] Filesystem") {
		t.Fatalf("工具结果不符: %q", msgs[3].Content)
	}
	// regenerate 落选分支（a1b）不应出现
	for _, m := range msgs {
		if strings.Contains(m.Content, "落选的分支回答") {
			t.Fatal("落选分支不应进入主线")
		}
	}
	// 系统注入（sys1）不应出现
	for _, m := range msgs {
		if strings.Contains(m.Content, "model_set_context") {
			t.Fatal("系统注入不应导入")
		}
	}
	// thoughts → Reasoning
	if msgs[6].Reasoning != "X 目录是大文件所在" {
		t.Fatalf("thoughts 应进 Reasoning: %+v", msgs[6])
	}
	// 时间保真（conv create_time = 1700000100s → 1700000100000ms）
	ses, _ := store.GetSession(res.NewIDs[0])
	if ses == nil || ses.CreatedAt != int64(1700000100000) {
		t.Fatalf("createdAt 应保真: %+v", ses)
	}
}

func TestChatgptImportEmptyConversation(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 只有 mapping 无消息的会话 → 空会话跳过
	conv := map[string]any{
		"title": "empty", "conversation_id": "c1", "current_node": "",
		"mapping": map[string]any{"root": map[string]any{"id": "root", "parent": nil, "children": []string{}}},
	}
	data, _ := json.Marshal([]any{conv})
	path := filepath.Join(t.TempDir(), "empty.json")
	_ = os.WriteFile(path, data, 0o644)
	res := store.ChatgptImportExecute([]string{path})
	if res.Skipped != 1 || res.Imported != 0 {
		t.Fatalf("空会话应跳过: %+v", res)
	}
}
