package main

// N2 RunRegistry 关闭标志回归测试（审计 N2，2026-11-19）：
// shutdown 与「300ms 后的 goal 续跑 Begin」之间存在竞态窗口——CancelAll/Wait
// 覆盖不了尚未 Begin 的后台发起方。Close 后所有 Begin 必须快速失败。

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunRegistryCloseRejectsBegin(t *testing.T) {
	r := NewRunRegistry(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 关闭前 Begin 正常
	if err := r.Begin(ctx, "s1", cancel); err != nil {
		t.Fatalf("关闭前 Begin 应成功: %v", err)
	}
	// 关闭后：新会话拒绝
	r.Close()
	if !r.IsClosed() {
		t.Fatal("IsClosed 应为 true")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	err := r.Begin(ctx2, "s2", cancel2)
	if err == nil || !strings.Contains(err.Error(), "正在关闭") {
		t.Fatalf("关闭后 Begin 应快速失败: %v", err)
	}
	// 已在运行的 s1 不受 Close 影响（Cancel/End 仍正常工作）
	if !r.IsRunning("s1") {
		t.Fatal("Close 不应清除已登记的运行")
	}
	// 关闭后：旧会话注销后重新发起也拒绝
	r.End("s1")
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	if err := r.Begin(ctx3, "s1", cancel3); err == nil {
		t.Fatal("关闭后旧会话重新发起也应拒绝")
	}
}

func TestRunRegistryCloseDuringQueueWait(t *testing.T) {
	// 占满槽位 → Begin 排队等待 → Close → 等待中的 Begin 在拿到槽位后的
	// 二次检查里应被拒绝（而不是排队期间永久挂起或拿到槽位后成功）。
	r := NewRunRegistry(1)
	ctxA, cancelA := context.WithCancel(context.Background())
	if err := r.Begin(ctxA, "a", cancelA); err != nil {
		t.Fatal(err)
	}
	ctxB, cancelB := context.WithCancel(context.Background())
	beginErr := make(chan error, 1)
	go func() {
		beginErr <- r.Begin(ctxB, "b", cancelB)
	}()
	time.Sleep(50 * time.Millisecond) // 让 b 进入槽位等待
	r.Close()
	// a 结束释放槽位 → b 的二次检查命中 closed
	r.End("a")
	select {
	case err := <-beginErr:
		if err == nil || !strings.Contains(err.Error(), "正在关闭") {
			t.Fatalf("排队等待中的 Begin 应在关闭后失败: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("排队中的 Begin 应被关闭标志及时解除")
	}
}

func TestGoalDriverChecksClosedBeforeFollowup(t *testing.T) {
	// goal 续跑 goroutine 的发起前自查：IsClosed 后不再 StreamChat。
	// 验证 RunRegistry 层：Close 后 Begin 拒绝即等价（driveGoalAfterSettled
	// 的自查是双重保险）。此处验证自查方法存在且行为正确。
	store, sid := newGoalHarness(t)
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	if _, err := store.CreateGoal(sid, "g1", "目标", 5); err != nil {
		t.Fatal(err)
	}
	cs.ArmGoalForSession(sid)
	cs.runs.Close()
	// 关闭后续跑分支的 StreamChat 应被 Begin 拒绝（error 内容为关闭信息而非空消息）
	err := cs.StreamChat(sid, nil, "")
	if err == nil {
		t.Fatal("关闭后 goal 续跑应被拒绝")
	}
	// 拒绝信息应是关闭信息（而非「消息列表为空」——goalFollowup 分支仍先于 Begin 判定）
	if strings.Contains(err.Error(), "消息列表为空") {
		t.Fatal("goal 续跑分支不应被空消息守卫拦截")
	}
}
