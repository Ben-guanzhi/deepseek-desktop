package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestRunToolLoop 工具循环：首轮返回工具调用，次轮终止；验证对话追加
// assistant(tool_calls) + tool(结果) 消息，且工具真正执行（list_dir）。
func TestRunToolLoop(t *testing.T) {
	dir := t.TempDir()
	_ = writeTestFile(t, dir, "hello.txt", "world")
	userMsg := reqMessage{Role: "user", Content: json.RawMessage(`"hi"`)}

	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			if len(conv) != 1 {
				t.Fatalf("首轮对话应仅含原始消息，实际 %d 条", len(conv))
			}
			return []*ToolCall{{ID: "call_1", Name: "list_dir", Arguments: map[string]any{"path": dir}}}, false, nil
		}
		if rounds == 2 {
			// 第二轮对话应含 3 条：user + assistant(tool_calls) + tool(结果)
			if len(conv) != 3 {
				t.Fatalf("次轮对话应含 3 条，实际 %d", len(conv))
			}
			if conv[1].Role != "assistant" || len(conv[1].ToolCalls) != 1 {
				t.Fatalf("assistant 消息应含 tool_calls: %+v", conv[1])
			}
			if conv[2].Role != "tool" || conv[2].ToolCallID != "call_1" {
				t.Fatalf("tool 消息不符: %+v", conv[2])
			}
			var content string
			_ = json.Unmarshal(conv[2].Content, &content)
			if !strContains(content, "hello.txt") {
				t.Fatalf("tool 结果应含目录内容: %q", content)
			}
			return nil, true, nil
		}
		return nil, true, nil
	}

	conv, err := runToolLoop([]reqMessage{userMsg}, streamer, alwaysConfirm, "")
	if err != nil {
		t.Fatalf("runToolLoop: %v", err)
	}
	if rounds != 2 {
		t.Fatalf("期望 2 轮，实际 %d", rounds)
	}
	if len(conv) != 3 {
		t.Fatalf("最终对话应含 3 条，实际 %d", len(conv))
	}
}

// TestRunToolLoopDenied 用户拒绝工具：结果消息含"拒绝"说明，循环仍继续。
func TestRunToolLoopDenied(t *testing.T) {
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "c1", Name: "run_command", Arguments: map[string]any{"command": "echo hi"}}}, false, nil
		}
		if rounds == 2 {
			var content string
			_ = json.Unmarshal(conv[len(conv)-1].Content, &content)
			if !strContains(content, "拒绝") {
				t.Fatalf("拒绝应返回说明: %q", content)
			}
			return nil, true, nil
		}
		return nil, true, nil
	}
	conv, err := runToolLoop([]reqMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}}, streamer, denyConfirm, "")
	if err != nil {
		t.Fatalf("runToolLoop: %v", err)
	}
	if len(conv) != 3 {
		t.Fatalf("期望 3 条，实际 %d", len(conv))
	}
}

// TestRunToolLoopMaxRounds 工具轮数超过上限应报错。
func TestRunToolLoopMaxRounds(t *testing.T) {
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		return []*ToolCall{{ID: "c", Name: "list_dir", Arguments: map[string]any{"path": "."}}}, false, nil
	}
	if _, err := runToolLoop(nil, streamer, alwaysConfirm, ""); err == nil {
		t.Fatal("超过轮数上限应报错")
	}
}

// TestAssistantToolCallMsg wire 格式：content=null + tool_calls 参数为 JSON 字符串。
func TestAssistantToolCallMsg(t *testing.T) {
	msg := assistantToolCallMsg([]*ToolCall{{ID: "c1", Name: "read_file", Arguments: map[string]any{"path": `C:\a.txt`}}})
	if msg.Role != "assistant" || string(msg.Content) != "null" {
		t.Fatalf("assistant 消息格式不符: %+v", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "c1" || msg.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("tool_calls 不符: %+v", msg.ToolCalls)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(msg.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments 应为 JSON 字符串: %v", err)
	}
	if args["path"] != `C:\a.txt` {
		t.Fatalf("参数不符: %+v", args)
	}
}

// TestToolResultMsg tool 消息格式。
func TestToolResultMsg(t *testing.T) {
	msg := toolResultMsg("c1", "ok")
	if msg.Role != "tool" || msg.ToolCallID != "c1" {
		t.Fatalf("tool 消息不符: %+v", msg)
	}
	var c string
	_ = json.Unmarshal(msg.Content, &c)
	if c != "ok" {
		t.Fatalf("content 不符: %q", c)
	}
}

// TestOrderedToolCalls 按 index 排序。
func TestOrderedToolCalls(t *testing.T) {
	acc := map[int]*ToolCall{2: {ID: "b"}, 0: {ID: "a"}, 1: {ID: "c"}}
	ordered := orderedToolCalls(acc)
	if len(ordered) != 3 || ordered[0].ID != "a" || ordered[1].ID != "c" || ordered[2].ID != "b" {
		t.Fatalf("排序不符: %+v", ordered)
	}
	if orderedToolCalls(nil) != nil {
		t.Fatal("空应返回 nil")
	}
}

// TestPrependToolGuidance 工具启用时注入系统提示：含工作区路径 + 工具引导。
func TestPrependToolGuidance(t *testing.T) {
	msgs := prependToolGuidance([]ChatMessage{{Role: "user", Content: "分析 D:\\tools\\db"}}, `D:\tools\db`)
	if len(msgs) != 2 {
		t.Fatalf("期望 2 条（system + user），实际 %d", len(msgs))
	}
	if msgs[0].Role != "system" {
		t.Fatalf("首条应为 system: %q", msgs[0].Role)
	}
	if !strContains(msgs[0].Content, `D:\tools\db`) || !strContains(msgs[0].Content, "ls") || !strContains(msgs[0].Content, "edit") {
		t.Fatalf("提示应含工作区路径与工具名(含 ls/edit): %q", msgs[0].Content)
	}
	if msgs[1].Content != "分析 D:\\tools\\db" {
		t.Fatalf("原消息应保留: %q", msgs[1].Content)
	}
	// 无工作区路径也能生成（不 panic）
	msgs2 := prependToolGuidance([]ChatMessage{{Role: "user", Content: "hi"}}, "")
	if len(msgs2) != 2 || !strContains(msgs2[0].Content, "read") {
		t.Fatalf("无路径提示不符: %+v", msgs2)
	}
}

// writeTestFile 写测试文件。
func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
