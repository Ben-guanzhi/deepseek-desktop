package main

// P4 回归测试：每会话 run 注册表 + 并行多会话。
//
// 验收对应 ROADMAP.md「阶段 P4」：
//   ① 会话 A 运行中可在会话 B 发起生成，两者都正常
//   ② 停止 A 不影响 B
//   ③ 超过并发上限时排队而非报错（且排队可被取消）
//   ④ 同一会话重复发起返回明确错误
//   ⑤ 应用退出时所有 run 被取消并等待

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─────────────── 注册表单元测试 ───────────────

// TestRegistrySameSessionRejected ④ 同一会话不能并发两次。
func TestRegistrySameSessionRejected(t *testing.T) {
	r := NewRunRegistry(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("首次 Begin: %v", err)
	}
	err := r.Begin(ctx, "s1", cancel)
	if err == nil {
		t.Fatal("同会话重复 Begin 应报错")
	}
	if !strings.Contains(err.Error(), "已有回复") {
		t.Fatalf("错误信息应明确，实际 %q", err.Error())
	}
	r.End("s1")
	// 结束后可再次进入
	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("结束后应可再次 Begin: %v", err)
	}
	r.End("s1")
}

// TestRegistryDifferentSessionsConcurrent ① 不同会话可同时登记。
func TestRegistryDifferentSessionsConcurrent(t *testing.T) {
	r := NewRunRegistry(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("Begin s1: %v", err)
	}
	if err := r.Begin(ctx, "s2", cancel); err != nil {
		t.Fatalf("Begin s2: %v", err)
	}
	if got := r.ActiveCount(); got != 2 {
		t.Fatalf("应有 2 个运行，实际 %d", got)
	}
	active := r.ActiveSessions()
	if len(active) != 2 || active[0] != "s1" || active[1] != "s2" {
		t.Fatalf("ActiveSessions 不符: %v", active)
	}
	r.End("s1")
	r.End("s2")
	if got := r.ActiveCount(); got != 0 {
		t.Fatalf("结束后应为 0，实际 %d", got)
	}
}

// TestRegistryConcurrencyLimitQueues ③ 超过上限时排队（阻塞）而非报错。
func TestRegistryConcurrencyLimitQueues(t *testing.T) {
	r := NewRunRegistry(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("Begin s1: %v", err)
	}

	// s2 应被阻塞（而不是立刻返回错误）
	entered := make(chan error, 1)
	go func() {
		entered <- r.Begin(context.Background(), "s2", cancel)
	}()
	select {
	case err := <-entered:
		t.Fatalf("上限为 1 时 s2 应排队等待，却立刻返回: %v", err)
	case <-time.After(120 * time.Millisecond):
		// 仍在等待，符合预期
	}

	// 释放一个槽位后 s2 应进入
	r.End("s1")
	select {
	case err := <-entered:
		if err != nil {
			t.Fatalf("释放槽位后 s2 应成功: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放槽位后 s2 未进入")
	}
	r.End("s2")
}

// TestRegistryQueuedBeginCancelable ③ 排队中的 Begin 可被取消（用户点「停止」不应卡住）。
func TestRegistryQueuedBeginCancelable(t *testing.T) {
	r := NewRunRegistry(1)
	holdCtx, holdCancel := context.WithCancel(context.Background())
	defer holdCancel()
	if err := r.Begin(holdCtx, "holder", holdCancel); err != nil {
		t.Fatalf("Begin holder: %v", err)
	}

	queuedCtx, queuedCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Begin(queuedCtx, "q", queuedCancel)
	}()
	time.Sleep(80 * time.Millisecond)
	queuedCancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后 Begin 应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("排队中的 Begin 未被取消（会卡住停止按钮）")
	}
	r.End("holder")
}

// TestRegistryCancelPrecise ② 取消只影响目标会话。
func TestRegistryCancelPrecise(t *testing.T) {
	r := NewRunRegistry(4)
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	if err := r.Begin(ctxA, "a", cancelA); err != nil {
		t.Fatal(err)
	}
	if err := r.Begin(ctxB, "b", cancelB); err != nil {
		t.Fatal(err)
	}

	if !r.Cancel("a") {
		t.Fatal("Cancel(a) 应返回 true")
	}
	if ctxA.Err() == nil {
		t.Fatal("a 应被取消")
	}
	if ctxB.Err() != nil {
		t.Fatal("b 不应被取消")
	}
	if r.Cancel("nope") {
		t.Fatal("未登记的会话 Cancel 应返回 false")
	}
	r.End("a")
	r.End("b")
}

// TestRegistryCancelAll ⑤ 退出时取消全部。
func TestRegistryCancelAll(t *testing.T) {
	r := NewRunRegistry(4)
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	_ = r.Begin(ctxA, "a", cancelA)
	_ = r.Begin(ctxB, "b", cancelB)

	if n := r.CancelAll(); n != 2 {
		t.Fatalf("应取消 2 个，实际 %d", n)
	}
	if ctxA.Err() == nil || ctxB.Err() == nil {
		t.Fatal("两个上下文都应被取消")
	}
	r.End("a")
	r.End("b")
}

// TestRegistryEndIdempotent End 重复调用不应 panic 或错误释放槽位。
func TestRegistryEndIdempotent(t *testing.T) {
	r := NewRunRegistry(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatal(err)
	}
	r.End("s1")
	r.End("s1") // 幂等
	// 槽位未泄漏：仍可登记 2 个
	if err := r.Begin(ctx, "a", cancel); err != nil {
		t.Fatalf("Begin a: %v", err)
	}
	if err := r.Begin(ctx, "b", cancel); err != nil {
		t.Fatalf("Begin b（说明槽位泄漏）: %v", err)
	}
	r.End("a")
	r.End("b")
}

// TestRegistryWait ⑤ Wait 在全部结束后返回 true。
func TestRegistryWait(t *testing.T) {
	r := NewRunRegistry(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = r.Begin(ctx, "s1", cancel)
	go func() {
		time.Sleep(60 * time.Millisecond)
		r.End("s1")
	}()
	if !r.Wait(2 * time.Second) {
		t.Fatal("Wait 应在运行结束后返回 true")
	}
}

// ─────────────── 端到端并行会话 ───────────────

// parallelHarness 构造可跑多个会话的 ChatService（每个会话独立 SSE 请求）。
func parallelHarness(t *testing.T, srvURL string) (*ChatService, *SessionStore, []string) {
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
		APIKey: "k", BaseURL: srvURL, Model: "m",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
	}
	ctx.Set("settings", mockSettingsProvider{s: settings})
	ctx.Set("sessionStore", store)

	var ids []string
	for i := 0; i < 2; i++ {
		id, err := store.CreateSession()
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		ids = append(ids, id)
	}
	return NewChatService(ctx), store, ids
}

// slowSSEServer 每次请求延迟 delay 后返回一条完整回复。
func slowSSEServer(t *testing.T, delay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestParallelSessionsEndToEnd ① 两个会话同时生成，都成功且耗时近似串行的一半。
func TestParallelSessionsEndToEnd(t *testing.T) {
	setupTestApp(t)
	const delay = 400 * time.Millisecond
	srv := slowSSEServer(t, delay)
	cs, _, ids := parallelHarness(t, srv.URL)

	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = cs.StreamChat(ids[i], []ChatMessage{{Role: "user", Content: "hi"}}, "")
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("会话 %d 失败: %v", i, err)
		}
	}
	// 串行需 ~2×delay；并行应接近 1×delay
	if elapsed > delay+250*time.Millisecond {
		t.Fatalf("两会话应并行执行：耗时 %v（串行约 %v）", elapsed, 2*delay)
	}
	if got := cs.runs.ActiveCount(); got != 0 {
		t.Fatalf("结束后不应有残留运行，实际 %d", got)
	}
}

// TestParallelSessionsStopOne ② 停止 A 不影响 B。
func TestParallelSessionsStopOne(t *testing.T) {
	setupTestApp(t)
	const delay = 700 * time.Millisecond
	srv := slowSSEServer(t, delay)
	cs, _, ids := parallelHarness(t, srv.URL)

	var wg sync.WaitGroup
	errA := make(chan error, 1)
	errB := make(chan error, 1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errA <- cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "a"}}, "")
	}()
	go func() {
		defer wg.Done()
		errB <- cs.StreamChat(ids[1], []ChatMessage{{Role: "user", Content: "b"}}, "")
	}()

	// 等两个都进入运行
	deadline := time.Now().Add(2 * time.Second)
	for cs.runs.ActiveCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if cs.runs.ActiveCount() != 2 {
		t.Fatalf("应有 2 个运行，实际 %d", cs.runs.ActiveCount())
	}

	start := time.Now()
	cs.StopChat(ids[0])
	// A 应尽快返回（按正常结束处理）
	select {
	case err := <-errA:
		if err != nil {
			t.Fatalf("停止应按正常结束返回 nil，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("停止的会话未及时返回")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("停止应尽快生效，实际 %v", elapsed)
	}
	// B 仍应正常完成
	select {
	case err := <-errB:
		if err != nil {
			t.Fatalf("B 不应受影响: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("B 未完成")
	}
	wg.Wait()
}

// TestSameSessionSecondRequestRejected ④ 端到端：同会话并发被拒。
func TestSameSessionSecondRequestRejected(t *testing.T) {
	setupTestApp(t)
	srv := slowSSEServer(t, 500*time.Millisecond)
	cs, _, ids := parallelHarness(t, srv.URL)

	first := make(chan error, 1)
	go func() { first <- cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "a"}}, "") }()

	deadline := time.Now().Add(2 * time.Second)
	for !cs.runs.IsRunning(ids[0]) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	err := cs.StreamChat(ids[0], []ChatMessage{{Role: "user", Content: "again"}}, "")
	if err == nil {
		t.Fatal("同会话并发应被拒绝")
	}
	if !strings.Contains(err.Error(), "已有回复") {
		t.Fatalf("错误信息应明确，实际 %q", err.Error())
	}
	<-first
}

// TestActiveRunsBinding 绑定方法反映当前运行（前端「运行中」徽标）。
func TestActiveRunsBinding(t *testing.T) {
	r := NewRunRegistry(3)
	cs := &ChatService{runs: r}
	if got := cs.ActiveRuns(); len(got) != 0 {
		t.Fatalf("初始应为空，实际 %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = r.Begin(ctx, "x", cancel)
	got := cs.ActiveRuns()
	if len(got) != 1 || got[0] != "x" {
		t.Fatalf("应含 x，实际 %v", got)
	}
	if cs.MaxConcurrentRuns() != 3 {
		t.Fatalf("并发上限应为 3，实际 %d", cs.MaxConcurrentRuns())
	}
	r.End("x")
}
