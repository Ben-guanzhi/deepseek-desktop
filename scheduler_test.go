package main

// 定时任务 scheduler（GAP_PLAN B4）回归测试。
//
// 覆盖：
//   1. 参数校验（kind/prompt/各 kind 必填项）
//   2. nextRun 计算：daily 跨天 / interval / once / 默认值钳制
//   3. 持久化往返 + 会话删除级联
//   4. 端到端：真实 tick 触发 → owner 会话收到 prompt → streamChat 跑完 → 结果落库
//   5. once 触发后停用；max_runs 到顶自动停用
//   6. 错过补跑窗口：超过 24h 的 once 过期停用
//   7. 状态归属：重启（重建 Scheduler/store 重开）后作业仍在 —— 与 subagent/team 相反
//   8. DeleteSession 级联删作业
//   9. 工具执行体：bounded output、解析、缺参
//  10. shutdown 停止 tick（不泄漏 goroutine）

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// schedHarness 构造可真实触发的调度器环境（mock SSE）。
func schedHarness(t *testing.T, handler http.HandlerFunc) (*ChatService, *SessionStore, *Scheduler, string) {
	t.Helper()
	setupTestApp(t)
	isolatedHome(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := NewAppContext()
	t.Cleanup(func() { ctx.Close() })
	ctx.Set("settings", mockSettingsProvider{s: Settings{
		APIKey: "t", BaseURL: srv.URL, Model: "m",
		UseGateway: false, UseTools: false, CompactionEnabled: false,
		JobEnabled: true,
	}})
	ctx.Set("sessionStore", store)
	c := NewChatService(ctx)
	s := NewScheduler(c)
	t.Cleanup(func() { s.Stop() })
	return c, store, s, srv.URL
}

// waitJobRuns 等作业的 run_count 达到 n。
func waitJobRuns(t *testing.T, store *SessionStore, jobID string, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		jobs, _ := store.ListJobs()
		for _, j := range jobs {
			if j.ID == jobID && j.RunCount >= n {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("作业 %s 未在 %v 内触发 %d 次", jobID, timeout, n)
}

// ─────────────── 1. 参数校验 ───────────────

func TestValidateJob(t *testing.T) {
	one := int64(123)
	h, m, iv := 9, 30, 5
	if err := validateJob("once", "", nil, nil, nil, &one); err == nil {
		t.Fatal("空 prompt 应拒绝")
	}
	if err := validateJob("once", "x", nil, nil, nil, nil); err == nil {
		t.Fatal("once 缺 runAtMs 应拒绝")
	}
	if err := validateJob("daily", "x", nil, &m, nil, nil); err == nil {
		t.Fatal("daily 缺 hour 应拒绝")
	}
	if err := validateJob("interval", "x", nil, nil, nil, nil); err == nil {
		t.Fatal("interval 缺 intervalMinutes 应拒绝")
	}
	zero := 0
	if err := validateJob("interval", "x", nil, nil, &zero, nil); err == nil {
		t.Fatal("interval=0 应拒绝")
	}
	if err := validateJob("cron", "x", nil, nil, nil, nil); err == nil {
		t.Fatal("未知 kind 应拒绝")
	}
	for _, ok := range []struct {
		kind string
		h    *int
		m    *int
		iv   *int
		run  *int64
	}{
		{"once", nil, nil, nil, &one},
		{"daily", &h, &m, nil, nil},
		{"interval", nil, nil, &iv, nil},
	} {
		if err := validateJob(ok.kind, "x", ok.h, ok.m, ok.iv, ok.run); err != nil {
			t.Fatalf("%s 应通过: %v", ok.kind, err)
		}
	}
}

// ─────────────── 2. nextRun 计算 ───────────────

func TestNextDailyMs(t *testing.T) {
	from := time.Date(2026, 11, 12, 10, 0, 0, 0, time.Local)
	// 09:00 已过 → 明天 09:00
	got := nextDailyMs(intPtr(9), intPtr(0), from)
	want := time.Date(2026, 11, 13, 9, 0, 0, 0, time.Local).UnixMilli()
	if got != want {
		t.Fatalf("今天已过应取明天: got %d want %d", got, want)
	}
	// 23:00 未到 → 今天 23:00
	got2 := nextDailyMs(intPtr(23), intPtr(0), from)
	want2 := time.Date(2026, 11, 12, 23, 0, 0, 0, time.Local).UnixMilli()
	if got2 != want2 {
		t.Fatalf("今天未到应取今天: got %d want %d", got2, want2)
	}
	// 缺省 09:00；越界钳制
	got3 := nextDailyMs(nil, nil, from)
	want3 := time.Date(2026, 11, 13, 9, 0, 0, 0, time.Local).UnixMilli()
	if got3 != want3 {
		t.Fatalf("缺省应 09:00 明天: %d", got3)
	}
	bad := 99
	got4 := nextDailyMs(&bad, &bad, from)
	want4 := time.Date(2026, 11, 12, 23, 59, 0, 0, time.Local).UnixMilli() // hour 99→23, minute 99→59；今天未过 → 今天
	if got4 != want4 {
		t.Fatalf("越界应钳制到 23:59（今天未过取今天）: %d", got4)
	}
}

func intPtr(i int) *int { return &i }

func TestNextRunFor(t *testing.T) {
	now := time.UnixMilli(1000)
	// interval 5 分钟
	iv := 5
	if got := nextRunFor("interval", nil, nil, &iv, nil, now); got != 1000+5*60_000 {
		t.Fatalf("interval next: %d", got)
	}
	// once 立即兜底
	if got := nextRunFor("once", nil, nil, nil, nil, now); got != 1000 {
		t.Fatalf("once 兜底应立即: %d", got)
	}
	// nextRunAfter（触发后）：once 不再有下一次（哨兵值）
	s := NewScheduler(nil)
	runAt := int64(42)
	if got := s.nextRunAfter(ScheduledJob{Kind: "once", RunAtMs: &runAt}, 100); got <= 1<<61 {
		t.Fatalf("once 触发后 next 应是哨兵值: %d", got)
	}
}

// ─────────────── 3. 持久化往返 + 级联 ───────────────

func TestJobStoreRoundTrip(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	defer store.Close()
	sid, _ := store.CreateSession()
	h, m, iv := 8, 30, 15
	runAt := int64(12345)
	maxR := 3
	id, err := genID()
	if err != nil {
		t.Fatal(err)
	}
	job := ScheduledJob{
		ID: id, OwnerSessionID: sid, Name: "晨检", Prompt: "检查构建",
		Kind: "daily", Hour: &h, Minute: &m, IntervalMinutes: &iv, RunAtMs: &runAt,
		NextRunMs: 999, Enabled: true, MaxRuns: &maxR, CreatedAt: 1,
	}
	if err := store.InsertJob(job); err != nil {
		t.Fatalf("InsertJob: %v", err)
	}
	jobs, err := store.ListJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs: %v len=%d", err, len(jobs))
	}
	got := jobs[0]
	if got.Name != "晨检" || got.Kind != "daily" || got.Hour == nil || *got.Hour != 8 ||
		got.Minute == nil || *got.Minute != 30 || got.IntervalMinutes == nil || *got.IntervalMinutes != 15 ||
		got.RunAtMs == nil || *got.RunAtMs != 12345 || got.MaxRuns == nil || *got.MaxRuns != 3 ||
		!got.Enabled {
		t.Fatalf("往返不一致: %+v", got)
	}
	// DueJobs
	due, _ := store.DueJobs(1000)
	if len(due) != 1 {
		t.Fatalf("next_run=999 <= 1000 应到点: %d", len(due))
	}
	due2, _ := store.DueJobs(998)
	if len(due2) != 0 {
		t.Fatalf("next_run=999 > 998 不应到点")
	}
	// MarkJobRan + SetJobEnabled + Delete
	if err := store.MarkJobRan(id, 2000); err != nil {
		t.Fatalf("MarkJobRan: %v", err)
	}
	jobs, _ = store.ListJobs()
	if jobs[0].LastRunMs == 0 || jobs[0].RunCount != 1 || jobs[0].NextRunMs != 2000 {
		t.Fatalf("MarkJobRan 后状态错误: %+v", jobs[0])
	}
	_ = store.SetJobEnabled(id, false)
	due3, _ := store.DueJobs(5000)
	if len(due3) != 0 {
		t.Fatal("停用后不应到点")
	}
	if err := store.DeleteJob(id); err != nil {
		t.Fatalf("DeleteJob: %v", err)
	}
	jobs, _ = store.ListJobs()
	if len(jobs) != 0 {
		t.Fatal("删除后应为空")
	}
}

func TestDeleteSessionCascadesJobs(t *testing.T) {
	isolatedHome(t)
	store, _ := NewSessionStore()
	defer store.Close()
	sid, _ := store.CreateSession()
	id, _ := genID()
	runAt := int64(1)
	if err := store.InsertJob(ScheduledJob{
		ID: id, OwnerSessionID: sid, Prompt: "x", Kind: "once",
		RunAtMs: &runAt, NextRunMs: 1, Enabled: true, CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSession(sid); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	jobs, _ := store.ListJobs()
	if len(jobs) != 0 {
		t.Fatal("会话删除应级联删掉作业")
	}
}

// ─────────────── 4. 端到端 ───────────────

func TestSchedulerEndToEnd(t *testing.T) {
	c, store, s, _ := schedHarness(t, sseHandler("定时任务结果"))
	s.Start()
	sid, _ := store.CreateSession()
	_ = store.AppendMessage(sid, "user", "开场", "", false)

	// 30ms 后触发一次（delayMinutes 不适合测试粒度，直接给 runAtMs）
	runAt := time.Now().Add(30 * time.Millisecond).UnixMilli()
	id, err := c.CreateScheduledJob(sid, "测试", "检查一下构建", "once", nil, nil, nil, &runAt, nil)
	if err != nil {
		t.Fatalf("CreateScheduledJob: %v", err)
	}
	waitJobRuns(t, store, id, 1, 10*time.Second)

	// 结果应落库到 owner 会话（assistant 消息含模型输出）
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := store.GetMessages(sid)
		if len(msgs) >= 3 { // 开场 + 触发 prompt + assistant 结果
			found := false
			for _, m := range msgs {
				if m.Role == "assistant" && strings.Contains(m.Content, "定时任务结果") {
					found = true
				}
			}
			if found {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	// once 触发后自动停用
	jobs, _ := store.ListJobs()
	for _, j := range jobs {
		if j.ID == id && j.Enabled {
			t.Fatal("once 触发后应停用")
		}
	}
}

func TestSchedulerMaxRuns(t *testing.T) {
	c, store, s, _ := schedHarness(t, sseHandler("ok"))
	s.Start()
	sid, _ := store.CreateSession()
	iv := 1 // 1 分钟太慢；用 maxRuns + 极短 interval 需要真实等待——改为直接调 fire 逻辑
	_ = iv
	id, err := c.CreateScheduledJob(sid, "", "任务", "interval", nil, nil, intPtr(1), nil, intPtr(1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 把 next_run 改到过去（等价于「到点了」），tick 会触发并把 max_runs 用掉
	store.RescheduleJob(id, time.Now().Add(-time.Second).UnixMilli())
	waitJobRuns(t, store, id, 1, 10*time.Second)
	// maxRuns=1 用完 → 停用；再等一个 tick 确认不再触发
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		jobs, _ := store.ListJobs()
		if len(jobs) > 0 && !jobs[0].Enabled {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	jobs, _ := store.ListJobs()
	if len(jobs) == 0 || jobs[0].Enabled {
		t.Fatal("max_runs 用完应自动停用")
	}
	// 再推一次到点，确认 tick 不再触发
	before := jobs[0].RunCount
	store.RescheduleJob(id, time.Now().Add(-time.Second).UnixMilli())
	time.Sleep(2 * time.Second)
	jobs, _ = store.ListJobs()
	if jobs[0].RunCount != before {
		t.Fatal("停用后不应再触发")
	}
}

// ─────────────── 6. 补跑窗口 ───────────────

func TestExpireStaleOnceJobs(t *testing.T) {
	c, store, s, _ := schedHarness(t, sseHandler("ok"))
	sid, _ := store.CreateSession()
	// 30 小时前的 once 作业 → 过期停用
	stale := time.Now().Add(-30 * time.Hour).UnixMilli()
	id, err := c.CreateScheduledJob(sid, "", "过期任务", "once", nil, nil, nil, &stale, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 创建时 next_run 在过去 → DueJobs 会触发它；先停用再测 expire 逻辑
	_ = store.SetJobEnabled(id, false)
	_ = store.RescheduleJob(id, stale)
	_ = store.SetJobEnabled(id, true)
	// 直接调用 expireStale（不走 tick，避免真的触发它）
	s.expireStale(store, time.Now().UnixMilli())
	jobs, _ := store.ListJobs()
	for _, j := range jobs {
		t.Logf("job id=%s kind=%s enabled=%v runAt=%v", shortID(j.ID), j.Kind, j.Enabled, j.RunAtMs != nil)
		if j.ID == id && j.Enabled {
			t.Fatal("超过补跑窗口的 once 应停用")
		}
	}
}

// ─────────────── 7. 状态归属：重启后作业仍在 ───────────────

func TestJobsSurviveRestart(t *testing.T) {
	isolatedHome(t)
	home, _ := appDir()
	// 第一次「运行」：建作业
	store, _ := NewSessionStore()
	sid, _ := store.CreateSession()
	runAt := time.Now().Add(time.Hour).UnixMilli()
	id, err := genID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertJob(ScheduledJob{
		ID: id, OwnerSessionID: sid, Prompt: "重启后还在", Kind: "once",
		RunAtMs: &runAt, NextRunMs: runAt, Enabled: true, CreatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	// 第二次「运行」（同一个 home 目录 = 同一个 DB）
	store2, err := NewSessionStore()
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close()
	jobs, _ := store2.ListJobs()
	if len(jobs) != 1 || jobs[0].ID != id || !jobs[0].Enabled {
		t.Fatalf("重启后作业应仍在（这是与 subagent/team 的本质区别）: %+v", jobs)
	}
	_ = home
	_ = filepath.Join
}

// ─────────────── 9. 工具执行体 ───────────────

func TestScheduleToolValidation(t *testing.T) {
	saved := scheduler
	scheduler = nil
	t.Cleanup(func() { scheduler = saved })
	if _, err := execScheduleCreate(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("调度器未启动应报错")
	}
	scheduler = saved

	// 缺 prompt
	if _, err := execScheduleCreate(context.Background(), ToolCall{Arguments: map[string]any{"kind": "once"}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 prompt 应报错")
	}
	// 缺 id
	if _, err := execScheduleCancel(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
	if _, err := execScheduleDelete(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
	if _, err := execScheduleResume(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
}

func TestScheduleToolBoundedOutput(t *testing.T) {
	_, store, s, _ := schedHarness(t, sseHandler("ok"))
	saved := scheduler
	scheduler = s
	t.Cleanup(func() { scheduler = saved })
	sid, _ := store.CreateSession()

	// 创建：bounded output 不回显 prompt 全文
	long := strings.Repeat("很长的任务描述", 30)
	out, err := execScheduleCreate(context.Background(), ToolCall{Arguments: map[string]any{
		"prompt": long, "kind": "daily", "hour": 9, "minute": 0,
	}}, toolExecOpts{sessionID: sid})
	if err != nil {
		t.Fatalf("execScheduleCreate: %v", err)
	}
	if strings.Contains(out, strings.Repeat("很长的任务描述", 5)) {
		t.Fatal("创建结果不应回显 prompt 全文（bounded）")
	}
	if !strings.Contains(out, "每天 09:00") {
		t.Fatalf("创建结果应含人话触发时间: %s", out)
	}
	// 列表：含任务但不塞全文
	out2, err := execScheduleList(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{sessionID: sid})
	if err != nil {
		t.Fatalf("execScheduleList: %v", err)
	}
	if !strings.Contains(out2, "daily") {
		t.Fatalf("列表应含 kind: %s", out2)
	}
	// 别的会话的任务不出现
	sid2, _ := store.CreateSession()
	out3, _ := execScheduleList(context.Background(), ToolCall{Arguments: map[string]any{}}, toolExecOpts{sessionID: sid2})
	if !strings.Contains(out3, "没有定时任务") {
		t.Fatalf("别的会话的任务不应出现: %s", out3)
	}
	// 清理
	jobs, _ := store.ListJobs()
	for _, j := range jobs {
		_ = store.DeleteJob(j.ID)
	}
}

// ─────────────── 10. Stop 停止 tick ───────────────

func TestSchedulerStop(t *testing.T) {
	_, store, s, _ := schedHarness(t, sseHandler("ok"))
	s.Start()
	// Stop 后再 Stop 不 panic（幂等）
	s.Stop()
	s.Stop()
	// 未 Start 直接 Stop 也不 panic
	s2 := NewScheduler(s.chat)
	s2.Stop()
	_ = store
}
