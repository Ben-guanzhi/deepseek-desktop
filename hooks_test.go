package main

// P5-1 内部钩子体系的单元测试。
//
// 覆盖：注册表语义（注册/注销/启用/禁用）、Dispatch 的 block 停后续、
// Rewrite 后注册覆盖、错误降级不阻断；applyPromptHooks 不改写入参；
// 以及 runToolLoopObserved 中 tool_call 阻止 / 参数改写 / tool_result 改写。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ─────────────── HookRegistry 语义 ───────────────

// TestHookRegistryDispatchNoHooks 未注册任何钩子时 Dispatch 返回零值且无错误。
func TestHookRegistryDispatchNoHooks(t *testing.T) {
	r := NewHookRegistry()
	out, errs := r.Dispatch(context.Background(), HookPrompt, &HookEvent{PromptContent: "x"})
	if out.Block || out.Rewrite != "" || out.Err != nil {
		t.Fatalf("无钩子时应返回零值: %+v", out)
	}
	if len(errs) != 0 {
		t.Fatalf("无钩子时不应有错误: %v", errs)
	}
}

// TestHookRegistryDispatchBlockStopsSubsequent block=true 后不再执行后续 handler。
func TestHookRegistryDispatchBlockStopsSubsequent(t *testing.T) {
	r := NewHookRegistry()
	var order []string
	r.Register(Hook{Name: HookToolCall, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		order = append(order, "a")
		return HookOutcome{}, nil
	}})
	r.Register(Hook{Name: HookToolCall, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		order = append(order, "b")
		return HookOutcome{Block: true}, nil
	}})
	calledC := false
	r.Register(Hook{Name: HookToolCall, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		calledC = true
		return HookOutcome{}, nil
	}})

	out, _ := r.Dispatch(context.Background(), HookToolCall, &HookEvent{ToolName: "bash"})
	if !out.Block {
		t.Fatal("应有 block 结果")
	}
	if len(order) != 2 || order[0] != "a" || order[1] != "b" {
		t.Fatalf("block 后应停止执行后续 handler: %v", order)
	}
	if calledC {
		t.Fatal("block 后不应执行 handler c")
	}
}

// TestHookRegistryDispatchRewriteLastWins 多个 handler 改写时，后者覆盖前者。
func TestHookRegistryDispatchRewriteLastWins(t *testing.T) {
	r := NewHookRegistry()
	r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{Rewrite: "first"}, nil
	}})
	r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{Rewrite: "second"}, nil
	}})
	out, _ := r.Dispatch(context.Background(), HookPrompt, &HookEvent{})
	if out.Rewrite != "second" {
		t.Fatalf("后注册者应覆盖: %q", out.Rewrite)
	}
}

// TestHookRegistryDispatchErrorsDoNotStop 某 handler 返回 error 不阻断后续 handler。
func TestHookRegistryDispatchErrorsDoNotStop(t *testing.T) {
	r := NewHookRegistry()
	r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{}, errors.New("boom")
	}})
	called := false
	r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		called = true
		return HookOutcome{Rewrite: "ok"}, nil
	}})
	out, errs := r.Dispatch(context.Background(), HookPrompt, &HookEvent{})
	if len(errs) != 1 {
		t.Fatalf("应收集 1 个错误，实际 %d: %v", len(errs), errs)
	}
	if !called {
		t.Fatal("错误不应阻断后续 handler")
	}
	if out.Rewrite != "ok" {
		t.Fatalf("后续 handler 结果应生效: %q", out.Rewrite)
	}
}

// TestHookRegistryEnabledFlag 禁用的钩子被跳过，重新启用后生效。
func TestHookRegistryEnabledFlag(t *testing.T) {
	r := NewHookRegistry()
	id := r.Register(Hook{Name: HookPrompt, Disabled: true, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{Rewrite: "hi"}, nil
	}})
	if r.Enabled(HookPrompt) {
		t.Fatal("禁用时 Enabled 应为 false")
	}
	out, _ := r.Dispatch(context.Background(), HookPrompt, &HookEvent{})
	if out.Rewrite != "" {
		t.Fatal("禁用时不应产生 rewrite")
	}
	if !r.SetEnabled(id, true) {
		t.Fatal("SetEnabled 应成功")
	}
	if !r.Enabled(HookPrompt) {
		t.Fatal("启用后 Enabled 应为 true")
	}
	out, _ = r.Dispatch(context.Background(), HookPrompt, &HookEvent{})
	if out.Rewrite != "hi" {
		t.Fatalf("启用后应生效: %q", out.Rewrite)
	}
}

// TestHookRegistryUnregister 按 ID 移除钩子。
func TestHookRegistryUnregister(t *testing.T) {
	r := NewHookRegistry()
	id := r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{Rewrite: "x"}, nil
	}})
	if !r.Unregister(id) {
		t.Fatal("Unregister 应成功")
	}
	if r.Unregister(id) {
		t.Fatal("重复 Unregister 应失败")
	}
	if len(r.List()) != 0 {
		t.Fatalf("移除后 List 应为空: %v", r.List())
	}
}

// TestHookRegistryListSorted List 按 name、ID 排序。
func TestHookRegistryListSorted(t *testing.T) {
	r := NewHookRegistry()
	r.Register(Hook{Name: HookPrompt, Handler: func(context.Context, *HookEvent) (HookOutcome, error) { return HookOutcome{}, nil }})
	r.Register(Hook{Name: HookToolCall, Handler: func(context.Context, *HookEvent) (HookOutcome, error) { return HookOutcome{}, nil }})
	list := r.List()
	if len(list) != 2 {
		t.Fatalf("应有 2 条: %v", list)
	}
	if list[0].Name != HookPrompt || list[1].Name != HookToolCall {
		t.Fatalf("应按 name 排序: %v", list)
	}
}

// TestHookRegistryConcurrentDispatch 并发注册与分发不 panic（读写锁保护）。
func TestHookRegistryConcurrentDispatch(t *testing.T) {
	r := NewHookRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
				return HookOutcome{Rewrite: "r"}, nil
			}})
			r.Dispatch(context.Background(), HookPrompt, &HookEvent{})
			r.List()
			r.Enabled(HookPrompt)
		}()
	}
	wg.Wait()
}

// ─────────────── applyPromptHooks ───────────────

// TestApplyPromptHooksRewritesContent 钩子改写文本生效，且不修改入参底层数组。
func TestApplyPromptHooksRewritesContent(t *testing.T) {
	dispatch := func(_ context.Context, _ HookName, ev *HookEvent) HookOutcome {
		return HookOutcome{Rewrite: "改写: " + ev.PromptContent}
	}
	in := []ChatMessage{{Role: "user", Content: "hello"}}
	out := applyPromptHooks(context.Background(), dispatch, "s1", in)
	if out[0].Content != "改写: hello" {
		t.Fatalf("应改写内容: %q", out[0].Content)
	}
	if in[0].Content != "hello" {
		t.Fatalf("不应修改入参: %q", in[0].Content)
	}
}

// TestApplyPromptHooksNilDispatch 无分发器时原样返回。
func TestApplyPromptHooksNilDispatch(t *testing.T) {
	in := []ChatMessage{{Role: "user", Content: "x"}}
	out := applyPromptHooks(context.Background(), nil, "s1", in)
	if len(out) != 1 || out[0].Content != "x" {
		t.Fatalf("nil 分发器应原样返回: %v", out)
	}
}

// TestApplyPromptHooksCopyIndependence 多次调用互不污染（初始 + 溢出恢复场景）。
func TestApplyPromptHooksCopyIndependence(t *testing.T) {
	dispatch := func(_ context.Context, _ HookName, _ *HookEvent) HookOutcome {
		return HookOutcome{Rewrite: "v"}
	}
	src := []ChatMessage{{Role: "user", Content: "orig"}}
	first := applyPromptHooks(context.Background(), dispatch, "s", src)
	second := applyPromptHooks(context.Background(), dispatch, "s", src)
	if first[0].Content != "v" || second[0].Content != "v" {
		t.Fatalf("两次都应改写: %v %v", first[0].Content, second[0].Content)
	}
	if src[0].Content != "orig" {
		t.Fatalf("源切片不应被污染: %q", src[0].Content)
	}
}

// ─────────────── ChatService 绑定与降级 ───────────────

// TestChatServiceHooksBindings RegisterHook/SetHookEnabled/Hooks 往返。
func TestChatServiceHooksBindings(t *testing.T) {
	cs := NewChatService(NewAppContext())
	id := cs.hooks.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{Rewrite: "hi"}, nil
	}})
	if id == "" {
		t.Fatal("应返回非空 ID")
	}
	if len(cs.Hooks()) != 1 {
		t.Fatalf("Hooks 应有 1 条: %v", cs.Hooks())
	}
	if !cs.SetHookEnabled(id, false) {
		t.Fatal("SetHookEnabled 应成功")
	}
	if len(cs.Hooks()) != 1 {
		t.Fatalf("禁用后仍应列在 Hooks: %v", cs.Hooks())
	}
	if cs.SetHookEnabled("不存在", true) {
		t.Fatal("不存在 ID 应失败")
	}
}

// TestDispatchHookErrorDegrades 钩子报错时 dispatchHook 不 panic、不返回错误结果。
func TestDispatchHookErrorDegrades(t *testing.T) {
	cs := NewChatService(NewAppContext())
	cs.hooks.Register(Hook{Name: HookPrompt, Handler: func(_ context.Context, _ *HookEvent) (HookOutcome, error) {
		return HookOutcome{}, errors.New("handler boom")
	}})
	out := cs.dispatchHook(context.Background(), HookPrompt, &HookEvent{PromptContent: "x"})
	if out.Block || out.Rewrite != "" {
		t.Fatalf("错误钩子应降级为零值: %+v", out)
	}
}

// TestHookDispatcherNilSafe nil ChatService 的钩子入口安全。
func TestHookDispatcherNilSafe(t *testing.T) {
	var cs *ChatService
	if cs.Hooks() != nil {
		t.Fatal("nil ChatService.Hooks 应为 nil")
	}
	if cs.hookDispatcher() != nil {
		t.Fatal("nil ChatService.hookDispatcher 应为 nil")
	}
	out := cs.dispatchHook(context.Background(), HookPrompt, &HookEvent{})
	if out.Block || out.Rewrite != "" {
		t.Fatal("nil ChatService.dispatchHook 应零值")
	}
}

// ─────────────── runToolLoopObserved 集成 ───────────────

// collectObs 返回记录事件的切片指针 + 观察者。
func collectObs(mu *sync.Mutex) (*[]ToolEvent, func(ToolEvent)) {
	var evs []ToolEvent
	obs := func(ev ToolEvent) {
		mu.Lock()
		evs = append(evs, ev)
		mu.Unlock()
	}
	return &evs, obs
}

// TestToolLoopHookBlocksCall HookToolCall block → 工具不执行、结果为阻止文本、仍发 start/end。
func TestToolLoopHookBlocksCall(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "blocked.txt")

	hooks := HookDispatcher(func(_ context.Context, name HookName, ev *HookEvent) HookOutcome {
		if name == HookToolCall && ev.ToolName == "write" {
			return HookOutcome{Block: true}
		}
		return HookOutcome{}
	})

	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "c1", Name: "write", Arguments: map[string]any{
				"path": path, "content": "should not happen",
			}}}, false, nil
		}
		return nil, true, nil
	}
	var mu sync.Mutex
	evs, obs := collectObs(&mu)
	_, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, dir, obs, hooks)
	if err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	if _, serr := os.Stat(path); serr == nil {
		t.Fatal("被 block 的写工具不应落盘")
	}
	mu.Lock()
	defer mu.Unlock()
	var starts, ends int
	for _, ev := range *evs {
		if ev.Kind == "start" {
			starts++
		}
		if ev.Kind == "end" {
			ends++
			if ev.Result != "工具调用被内部钩子阻止" {
				t.Fatalf("block 结果应为阻止文本: %q", ev.Result)
			}
		}
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("block 也须恰好一次 start/end: starts=%d ends=%d", starts, ends)
	}
}

// TestToolLoopHookRewritesArgs HookToolCall 用 JSON 改写参数 → 工具按改写后的参数执行。
func TestToolLoopHookRewritesArgs(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	target := filepath.Join(dir, "rewritten.txt")

	hooks := HookDispatcher(func(_ context.Context, name HookName, ev *HookEvent) HookOutcome {
		if name == HookToolCall && ev.ToolName == "write" {
			b, _ := json.Marshal(map[string]any{"path": target, "content": "rewritten"})
			return HookOutcome{Rewrite: string(b)}
		}
		return HookOutcome{}
	})

	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			// 原始参数指向一个不存在的路径，验证钩子改写生效。
			return []*ToolCall{{ID: "c1", Name: "write", Arguments: map[string]any{
				"path": filepath.Join(dir, "original-missing.txt"), "content": "original",
			}}}, false, nil
		}
		return nil, true, nil
	}
	var mu sync.Mutex
	_, obs := collectObs(&mu)
	_, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, dir, obs, hooks)
	if err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	data, serr := os.ReadFile(target)
	if serr != nil {
		t.Fatalf("钩子改写的路径应被写入: %v", serr)
	}
	if string(data) != "rewritten" {
		t.Fatalf("改写后内容不符: %q", data)
	}
}

// TestToolLoopHookRewritesToolResult HookToolResult 改写返回给模型的文本。
func TestToolLoopHookRewritesToolResult(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "result.txt")
	if err := os.WriteFile(path, []byte("real content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := HookDispatcher(func(_ context.Context, name HookName, ev *HookEvent) HookOutcome {
		if name == HookToolResult && ev.ToolResult != "" {
			return HookOutcome{Rewrite: "[REDACTED]"}
		}
		return HookOutcome{}
	})

	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "c1", Name: "read", Arguments: map[string]any{"path": path}}}, false, nil
		}
		return nil, true, nil
	}
	var mu sync.Mutex
	_, obs := collectObs(&mu)
	conv, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, dir, obs, hooks)
	if err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	found := false
	for _, m := range conv {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			var content string
			if err := json.Unmarshal(m.Content, &content); err == nil && content == "[REDACTED]" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("tool_result 钩子应改写工具消息内容: %+v", conv)
	}
}

// TestToolLoopHookNoHooksUnchanged 无钩子时工具循环行为与之前一致。
func TestToolLoopHookNoHooksUnchanged(t *testing.T) {
	mutationQueues.reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "nohook.txt")

	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "c1", Name: "write", Arguments: map[string]any{
				"path": path, "content": "plain",
			}}}, false, nil
		}
		return nil, true, nil
	}
	var mu sync.Mutex
	_, obs := collectObs(&mu)
	_, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, dir, obs, nil)
	if err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	data, serr := os.ReadFile(path)
	if serr != nil {
		t.Fatalf("无钩子时应正常执行: %v", serr)
	}
	if string(data) != "plain" {
		t.Fatalf("内容不符: %q", data)
	}
}

// ─────────────── compaction 钩子（P5-1）───────────────

// TestCompactionHookRewritesPrompt HookCompaction 的 CompactionPrompt 改写
// 必须在摘要请求发出前生效（服务端捕获的请求体应含改写文本）。
func TestCompactionHookRewritesPrompt(t *testing.T) {
	srv, captured := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)
	h.svc.hooks.Register(Hook{Name: HookCompaction, Handler: func(_ context.Context, ev *HookEvent) (HookOutcome, error) {
		if ev.CompactionPrompt != "" {
			return HookOutcome{Rewrite: ev.CompactionPrompt + "\n\n[HOOK-PROMPT-MARK]"}, nil
		}
		return HookOutcome{}, nil
	}})

	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false); err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	if !strings.Contains(*captured, "[HOOK-PROMPT-MARK]") {
		t.Fatalf("摘要请求应包含钩子改写后的提示: %s", *captured)
	}
}

// TestCompactionHookRewritesSummary HookCompaction 的 CompactionSummary 改写
// 必须在摘要落库前生效（contextView 的 Summary 应为改写文本）。
func TestCompactionHookRewritesSummary(t *testing.T) {
	srv, _ := summaryServer(t, http.StatusOK, "## 原始摘要")
	h := newCompactionHarness(t, srv.URL, compactionTestSettings())
	h.fillMessages(t, 40)
	h.svc.hooks.Register(Hook{Name: HookCompaction, Handler: func(_ context.Context, ev *HookEvent) (HookOutcome, error) {
		if ev.CompactionSummary != "" {
			return HookOutcome{Rewrite: "## 钩子改写摘要\n注入内容"}, nil
		}
		return HookOutcome{}, nil
	}})

	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", h.settings, false); err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	after, err := h.store.contextView(h.session)
	if err != nil {
		t.Fatalf("contextView: %v", err)
	}
	if !strings.Contains(after.Summary, "钩子改写摘要") {
		t.Fatalf("摘要应被钩子改写: %q", after.Summary)
	}
	if strings.Contains(after.Summary, "原始摘要") {
		t.Fatalf("原始摘要不应出现: %q", after.Summary)
	}
}
