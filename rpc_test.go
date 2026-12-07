package main

// rpc_test.go — RPC 适配器（Phase 3）的端到端验证：JSONL 分帧、prompt 分派、
// 事件流、响应，以及核心落库（与 Wails 路径共用同一 AgentSession）。

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestRPCServerPromptEndToEnd prompt 命令：发出 chat:delta / agent:settled 事件，
// 返回成功响应，且 assistant 由核心落库。
func TestRPCServerPromptEndToEnd(t *testing.T) {
	srv := sseServer(t)
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{
		APIKey: "k", BaseURL: srv.URL, Model: "m",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
	}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}

	in := &bytes.Buffer{}
	_ = json.NewEncoder(in).Encode(rpcRequest{
		ID:     1,
		Method: "prompt",
		Params: json.RawMessage(`{"session_id":"` + sid + `","message":"hi"}`),
	})
	out := &bytes.Buffer{}
	rpc := newRPCServer(in, out, cs, store, ctx)
	if err := rpc.Serve(); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	var resp *rpcResponse
	var events []rpcEvent
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var msg struct {
			Type string `json:"type"`
			rpcResponse
			rpcEvent
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("输出行解析失败: %v (%s)", err, line)
		}
		if msg.Type == "event" {
			events = append(events, msg.rpcEvent)
		} else {
			r := msg.rpcResponse
			resp = &r
		}
	}

	if resp == nil {
		t.Fatal("未收到响应")
	}
	if !resp.OK {
		t.Fatalf("prompt 应成功，实际错误: %s", resp.Error)
	}

	var sawDelta, sawSettled bool
	for _, ev := range events {
		if ev.Event == "chat:delta" {
			sawDelta = true
		}
		if ev.Event == "agent:settled" {
			sawSettled = true
		}
	}
	if !sawDelta {
		t.Fatalf("应发出 chat:delta 事件，已收到 %+v", events)
	}
	if !sawSettled {
		t.Fatalf("应发出 agent:settled 事件，已收到 %+v", events)
	}

	msgs, err := store.GetMessages(sid)
	if err != nil {
		t.Fatal(err)
	}
	// 核心只落库 assistant（user 消息不在此 RPC 路径落库，见蓝图 Phase 3 命令映射）。
	if len(msgs) != 1 || msgs[0].Role != "assistant" || msgs[0].Content != "ok" {
		t.Fatalf("assistant 未由核心落库: %+v", msgs)
	}
}

// TestRPCServerGetCommands get_commands 返回命令清单。
func TestRPCServerGetCommands(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{APIKey: "k", Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	in := &bytes.Buffer{}
	_ = json.NewEncoder(in).Encode(rpcRequest{ID: 1, Method: "get_commands"})
	out := &bytes.Buffer{}
	rpc := newRPCServer(in, out, cs, store, ctx)
	if err := rpc.Serve(); err != nil {
		t.Fatal(err)
	}

	var resp rpcResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if !resp.OK {
		t.Fatalf("get_commands 应成功: %s", resp.Error)
	}
	list, ok := resp.Result.([]any)
	if !ok {
		t.Fatalf("结果应为数组: %T", resp.Result)
	}
	found := false
	for _, m := range list {
		if s, ok := m.(string); ok && s == "prompt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("命令清单应含 prompt: %v", list)
	}
}

// TestRPCServerUnknownMethod 未知方法返回错误响应。
func TestRPCServerUnknownMethod(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{APIKey: "k", Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	in := &bytes.Buffer{}
	_ = json.NewEncoder(in).Encode(rpcRequest{ID: 7, Method: "nope"})
	out := &bytes.Buffer{}
	rpc := newRPCServer(in, out, cs, store, ctx)
	if err := rpc.Serve(); err != nil {
		t.Fatal(err)
	}

	var resp rpcResponse
	_ = json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp)
	if resp.OK {
		t.Fatal("未知方法应返回失败")
	}
	if !strings.Contains(resp.Error, "nope") {
		t.Fatalf("错误应含方法名: %s", resp.Error)
	}
}
