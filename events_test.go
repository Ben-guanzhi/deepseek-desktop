package main

// P0-3 回归测试：事件语义（agent:settled / 工具生命周期 / 压缩进度）。
//
// 验收对应 ROADMAP.md「阶段 P0 · P0-3」：
//   ① 正常结束发 chat:done + agent:settled{aborted:false}
//   ② 用户停止发 agent:settled{aborted:true}
//   ③ 工具执行发 start/update/end 且 durationMs>0（拒绝路径也必须有 end）
//   ④ 事件负载的 JSON 字段名稳定（前端依赖）

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// ─────────────── 事件收集器 ───────────────

type capturedEvent struct {
	name string
	data any
}

type eventCollector struct {
	mu     sync.Mutex
	events []capturedEvent
	unsubs []func()
	ready  chan struct{}
}

// newCollector 订阅指定事件并返回收集器（测试结束时自动退订）。
func newCollector(t *testing.T, names ...string) *eventCollector {
	t.Helper()
	c := &eventCollector{ready: make(chan struct{}, 16)}
	app := application.Get()
	if app == nil {
		t.Fatal("需要先创建测试 App")
	}
	for _, name := range names {
		n := name
		c.unsubs = append(c.unsubs, app.Event.On(n, func(ev *application.CustomEvent) {
			c.mu.Lock()
			c.events = append(c.events, capturedEvent{name: n, data: ev.Data})
			c.mu.Unlock()
			select {
			case c.ready <- struct{}{}:
			default:
			}
		}))
	}
	t.Cleanup(func() {
		for _, u := range c.unsubs {
			u()
		}
	})
	return c
}

// snapshot 返回当前已收集事件（拷贝）。
func (c *eventCollector) snapshot() []capturedEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedEvent(nil), c.events...)
}

// waitFor 等待出现指定事件（最多 timeout）。
func (c *eventCollector) waitFor(name string, timeout time.Duration) (any, bool) {
	deadline := time.Now().Add(timeout)
	for {
		for _, ev := range c.snapshot() {
			if ev.name == name {
				return ev.data, true
			}
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		select {
		case <-c.ready:
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// names 返回收集到的事件名序列。
func (c *eventCollector) names() []string {
	out := make([]string, 0, len(c.events))
	for _, ev := range c.snapshot() {
		out = append(out, ev.name)
	}
	return out
}

// countOf 统计某事件出现次数。
func (c *eventCollector) countOf(name string) int {
	n := 0
	for _, ev := range c.snapshot() {
		if ev.name == name {
			n++
		}
	}
	return n
}

// setupTestApp 创建一个测试用 Wails App（application.Get 会指向它）。
func setupTestApp(t *testing.T) *application.App {
	t.Helper()
	app := application.New(application.Options{Name: "events-test"})
	if app == nil {
		t.Fatal("无法创建测试 App")
	}
	return app
}

// ─────────────── 工具生命周期 ───────────────

// TestToolLoopEmitsLifecycle ③ 工具执行发 start/update/end，end 带 durationMS>0。
func TestToolLoopEmitsLifecycle(t *testing.T) {
	var events []ToolEvent
	var mu sync.Mutex
	obs := func(ev ToolEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{
				ID: "call_1", Name: "bash",
				Arguments: map[string]any{"command": "echo lifecycle"},
			}}, false, nil
		}
		return nil, true, nil
	}
	_, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, "", obs, nil)
	if err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 {
		t.Fatalf("至少应有 start 与 end，实际 %d 个事件: %+v", len(events), events)
	}
	if events[0].Kind != "start" {
		t.Fatalf("首个事件应为 start，实际 %q", events[0].Kind)
	}
	last := events[len(events)-1]
	if last.Kind != "end" {
		t.Fatalf("末个事件应为 end，实际 %q", last.Kind)
	}
	if last.Elapsed <= 0 {
		t.Fatalf("end 的耗时必须 > 0，实际 %v", last.Elapsed)
	}
	if last.Err != nil {
		t.Fatalf("echo 不应报错: %v", last.Err)
	}
	if last.Rejected {
		t.Fatal("不应标记为拒绝")
	}
	if last.Call.ID != "call_1" || last.Call.Name != "bash" {
		t.Fatalf("end 应携带工具信息: %+v", last.Call)
	}
	// start 与 end 必须成对（每个调用恰好一次）
	starts, ends := 0, 0
	hasUpdate := false
	for _, ev := range events {
		switch ev.Kind {
		case "start":
			starts++
		case "end":
			ends++
		case "update":
			hasUpdate = true
		}
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("start/end 应各 1 次，实际 start=%d end=%d", starts, ends)
	}
	// bash 的输出应至少产生一次增量（结束时 flush 保证不丢）
	if !hasUpdate {
		t.Fatalf("bash 应产生至少一次 update 事件: %+v", events)
	}
}

// TestToolLoopEmitsEndOnRejection 拒绝也必须发 end（isError=false, rejected=true）。
func TestToolLoopEmitsEndOnRejection(t *testing.T) {
	var events []ToolEvent
	var mu sync.Mutex
	obs := func(ev ToolEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{
				ID: "c2", Name: "bash",
				Arguments: map[string]any{"command": "echo nope"},
			}}, false, nil
		}
		return nil, true, nil
	}
	if _, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return false }, "", obs, nil); err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("拒绝路径应为 start+end，实际 %d: %+v", len(events), events)
	}
	end := events[1]
	if end.Kind != "end" || !end.Rejected {
		t.Fatalf("应标记 rejected: %+v", end)
	}
	if end.Err != nil {
		t.Fatalf("用户拒绝不是工具错误: %v", end.Err)
	}
}

// TestToolLoopEmitsEndOnError 工具报错也必须发 end（isError=true）。
func TestToolLoopEmitsEndOnError(t *testing.T) {
	var events []ToolEvent
	var mu sync.Mutex
	obs := func(ev ToolEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	rounds := 0
	streamer := func(conv []reqMessage) ([]*ToolCall, bool, error) {
		rounds++
		if rounds == 1 {
			return []*ToolCall{{ID: "c3", Name: "read", Arguments: map[string]any{"path": "does-not-exist-xyz.txt"}}}, false, nil
		}
		return nil, true, nil
	}
	if _, err := runToolLoopObserved(context.Background(), "", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, streamer,
		func(_ context.Context, _, _ string) bool { return true }, t.TempDir(), obs, nil); err != nil {
		t.Fatalf("runToolLoopObserved: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	end := events[len(events)-1]
	if end.Kind != "end" || end.Err == nil {
		t.Fatalf("读不存在文件应产生 end 且 isError: %+v", end)
	}
}

// ─────────────── agent:settled（端到端 StreamChat） ───────────────

// streamChatHarness 构造可跑完整 streamChat 的服务与设置。
func streamChatHarness(t *testing.T, baseURL string) (*ChatService, Settings) {
	t.Helper()
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := NewAppContext()
	t.Cleanup(func() { ctx.Close() })

	settings := Settings{
		APIKey: "test-key", BaseURL: baseURL, Model: "test-model",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)
	return NewChatService(ctx), settings
}

// sseServer 返回一个只发一条文本增量然后结束的 SSE 服务。
func sseServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAgentSettledNormalCompletion ① 正常结束：chat:done + agent:settled{aborted:false}。
func TestAgentSettledNormalCompletion(t *testing.T) {
	setupTestApp(t)
	srv := sseServer(t)
	cs, _ := streamChatHarness(t, srv.URL)
	c := newCollector(t, "chat:done", "agent:settled", "chat:error")

	err := cs.StreamChat("", []ChatMessage{{Role: "user", Content: "hi"}}, "")
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if _, ok := c.waitFor("chat:done", 2*time.Second); !ok {
		t.Fatalf("应发出 chat:done；已收到 %v", c.names())
	}
	data, ok := c.waitFor("agent:settled", 2*time.Second)
	if !ok {
		t.Fatalf("应发出 agent:settled；已收到 %v", c.names())
	}
	ev, ok := data.(AgentSettledEvent)
	if !ok {
		t.Fatalf("负载类型错误: %T", data)
	}
	if ev.Aborted {
		t.Fatalf("正常结束不应标记 aborted: %+v", ev)
	}
	if n := c.countOf("agent:settled"); n != 1 {
		t.Fatalf("agent:settled 应恰好一次，实际 %d", n)
	}
}

// TestAgentSettledOnAbort ② 用户停止：agent:settled{aborted:true}，仍然只发一次。
func TestAgentSettledOnAbort(t *testing.T) {
	setupTestApp(t)
	hit := make(chan struct{}, 1)
	// 服务端先发 header 再挂起，直到请求被取消。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case hit <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	cs, _ := streamChatHarness(t, srv.URL)
	c := newCollector(t, "chat:done", "agent:settled")

	done := make(chan error, 1)
	go func() {
		done <- cs.StreamChat("", []ChatMessage{{Role: "user", Content: "hi"}}, "")
	}()
	select {
	case <-hit:
	case <-time.After(3 * time.Second):
		t.Fatal("请求未到达服务端")
	}
	cs.StopChat("")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("用户停止应按正常结束返回 nil，实际 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopChat 后 StreamChat 未返回")
	}

	data, ok := c.waitFor("agent:settled", 2*time.Second)
	if !ok {
		t.Fatalf("应发出 agent:settled；已收到 %v", c.names())
	}
	ev := data.(AgentSettledEvent)
	if !ev.Aborted {
		t.Fatalf("用户停止应标记 aborted: %+v", ev)
	}
	if n := c.countOf("agent:settled"); n != 1 {
		t.Fatalf("agent:settled 应恰好一次，实际 %d", n)
	}
}

// TestAgentSettledNotEmittedBeforeRun 早期校验失败（无 API Key）不应发 settled。
func TestAgentSettledNotEmittedBeforeRun(t *testing.T) {
	setupTestApp(t)
	srv := sseServer(t)
	cs, _ := streamChatHarness(t, srv.URL)
	// 覆盖为直连但无 Key → 在 runStarted 之前返回错误
	cs.ctx.Set("settings", mockSettingsProvider{s: Settings{
		APIKey: "", BaseURL: srv.URL, Model: "m", UseGateway: false, UseTools: false,
	}})
	c := newCollector(t, "agent:settled")

	if err := cs.StreamChat("", []ChatMessage{{Role: "user", Content: "hi"}}, ""); err == nil {
		t.Fatal("缺少 API Key 应报错")
	}
	time.Sleep(120 * time.Millisecond) // 给异步分发留时间
	if n := c.countOf("agent:settled"); n != 0 {
		t.Fatalf("未开始运行不应发 agent:settled，实际 %d", n)
	}
}

// ─────────────── 压缩进度事件 ───────────────

// TestCompactionEventsEmitted 压缩开始/结束都发事件，且带正确的 token 数。
func TestCompactionEventsEmitted(t *testing.T) {
	setupTestApp(t)
	srv, _ := summaryServer(t, http.StatusOK, "## Goal\n摘要")
	settings := compactionTestSettings()
	h := newCompactionHarness(t, srv.URL, settings)
	h.fillMessages(t, 40)
	c := newCollector(t, "compaction:start", "compaction:end")

	out, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", settings, false)
	if err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	if !out.Compacted {
		t.Fatalf("应发生压缩: %+v", out)
	}
	startData, ok := c.waitFor("compaction:start", 2*time.Second)
	if !ok {
		t.Fatalf("应发 compaction:start；已收到 %v", c.names())
	}
	start := startData.(CompactionStartEvent)
	if start.Reason != "threshold" || start.TokensBefore <= 0 || start.MessagesToSum <= 0 {
		t.Fatalf("start 事件字段不符: %+v", start)
	}
	endData, ok := c.waitFor("compaction:end", 2*time.Second)
	if !ok {
		t.Fatalf("应发 compaction:end；已收到 %v", c.names())
	}
	end := endData.(CompactionEndEvent)
	if !end.Compacted || end.Error != "" {
		t.Fatalf("end 事件应表示成功: %+v", end)
	}
	if end.TokensAfter >= end.TokensBefore {
		t.Fatalf("end 应反映 token 下降: %+v", end)
	}
	if end.MessagesKept <= 0 {
		t.Fatalf("end 应带保留条数: %+v", end)
	}
}

// TestCompactionEndEventOnFailure 失败时也要发 end 并带 error。
func TestCompactionEndEventOnFailure(t *testing.T) {
	setupTestApp(t)
	srv, _ := summaryServer(t, http.StatusInternalServerError, "")
	settings := compactionTestSettings()
	h := newCompactionHarness(t, srv.URL, settings)
	h.fillMessages(t, 40)
	c := newCollector(t, "compaction:end")

	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", settings, false); err == nil {
		t.Fatal("服务端 500 应返回错误")
	}
	data, ok := c.waitFor("compaction:end", 2*time.Second)
	if !ok {
		t.Fatalf("失败也应发 compaction:end；已收到 %v", c.names())
	}
	end := data.(CompactionEndEvent)
	if end.Compacted {
		t.Fatalf("失败不应标记 compacted: %+v", end)
	}
	if end.Error == "" {
		t.Fatalf("失败应在 end 事件里带 error: %+v", end)
	}
}

// TestCompactionNoEventsOnNoop 空操作不应发压缩事件（避免 UI 误报）。
func TestCompactionNoEventsOnNoop(t *testing.T) {
	setupTestApp(t)
	srv, _ := summaryServer(t, http.StatusOK, "不应调用")
	settings := compactionTestSettings()
	h := newCompactionHarness(t, srv.URL, settings)
	h.fillMessages(t, 3) // 未超阈值
	c := newCollector(t, "compaction:start", "compaction:end")

	if _, err := h.svc.compactContext(h.session, "threshold", srv.URL, "", "test-model", settings, false); err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	if n := c.countOf("compaction:start") + c.countOf("compaction:end"); n != 0 {
		t.Fatalf("空操作不应发压缩事件，实际 %d 个: %v", n, c.names())
	}
}

// ─────────────── 负载字段稳定性 ───────────────

// TestEventPayloadJSONShape ④ 负载 JSON 字段名是前端契约，改名会静默打断 UI。
func TestEventPayloadJSONShape(t *testing.T) {
	cases := []struct {
		name string
		v    any
		keys []string
	}{
		{"AgentSettledEvent", AgentSettledEvent{SessionID: "s", Aborted: true}, []string{"sessionID", "aborted"}},
		{"ToolStartEvent", ToolStartEvent{SessionID: "s", CallID: "c", Tool: "bash", Detail: "d", Seq: 1},
			[]string{"sessionID", "callID", "tool", "detail", "seq"}},
		{"ToolUpdateEvent", ToolUpdateEvent{SessionID: "s", CallID: "c", Partial: "p", ElapsedMS: 5},
			[]string{"sessionID", "callID", "partial", "elapsedMS"}},
		{"ToolEndEvent", ToolEndEvent{SessionID: "s", CallID: "c", Tool: "bash", IsError: true, Rejected: false, DurationMS: 7, Bytes: 3},
			[]string{"sessionID", "callID", "tool", "isError", "rejected", "durationMS", "bytes"}},
		{"CompactionStartEvent", CompactionStartEvent{SessionID: "s", Reason: "threshold", TokensBefore: 9, MessagesToSum: 2},
			[]string{"sessionID", "reason", "tokensBefore", "messagesToSummarize"}},
		{"CompactionEndEvent", CompactionEndEvent{SessionID: "s", Reason: "manual", Compacted: true, TokensBefore: 9, TokensAfter: 3, MessagesKept: 1},
			[]string{"sessionID", "reason", "compacted", "tokensBefore", "tokensAfter", "messagesKept"}},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.v)
		if err != nil {
			t.Fatalf("%s 序列化失败: %v", c.name, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s 反序列化失败: %v", c.name, err)
		}
		for _, k := range c.keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%s 缺少字段 %q: %s", c.name, k, raw)
			}
		}
	}
}
