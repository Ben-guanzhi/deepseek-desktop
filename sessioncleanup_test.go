package main

// H1/H2 会话运行时清理回归测试（审计 H1，2026-11-17）：
// 修复缺口——goalArmed / goalLifecycle / obsGuard / repeatTracker 四个
// 进程级会话状态此前定义了清理函数却零生产调用，会话删除后永久残留。
// CleanupSessionRuntime 统一清理，本测试验证四者都被清空且幂等。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCleanupSessionRuntimeClearsAll(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	sid := "sess-cleanup-1"
	// ① arm goal
	cs.ArmGoalForSession(sid)
	if !cs.isGoalArmed(sid) {
		t.Fatal("前置：应已 arm")
	}
	// ② register lifecycle
	cs.registerGoalLifecycle(sid, "")
	if lookupGoalLifecycle(sid) == nil {
		t.Fatal("前置：lifecycle 应已注册")
	}
	// ③ observation（先建文件、read 登记）
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	_ = os.WriteFile(path, []byte("v1"), 0o644)
	_, _ = executeToolCtx(context.Background(), ToolCall{Name: "read", Arguments: map[string]any{"path": path}},
		func(_ context.Context, _, _ string) bool { return true }, dir, nil, guardOpts(sid))
	if len(obsGuard.m[sid]) == 0 {
		t.Fatal("前置：observation 应已登记")
	}
	// ④ repeat tracker
	key := toolCallKey("read", map[string]any{"path": path})
	for i := 0; i < 3; i++ {
		recordToolCall(sid, key)
	}
	if len(repeatTracker.m[sid]) == 0 {
		t.Fatal("前置：repeat 窗口应有记录")
	}

	// 统一清理
	cs.CleanupSessionRuntime(sid)

	if cs.isGoalArmed(sid) {
		t.Fatal("清理后 armed 应为 false")
	}
	if lookupGoalLifecycle(sid) != nil {
		t.Fatal("清理后 lifecycle 应注销")
	}
	if len(obsGuard.m[sid]) != 0 {
		t.Fatal("清理后 observation 应清空")
	}
	if len(repeatTracker.m[sid]) != 0 {
		t.Fatal("清理后 repeat 窗口应清空")
	}

	// 幂等：重复调用不 panic
	cs.CleanupSessionRuntime(sid)
}

func TestCleanupAllSessionRuntime(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	// 两个不同会话各自 arm + 注册
	for _, sid := range []string{"sess-all-1", "sess-all-2"} {
		cs.ArmGoalForSession(sid)
		cs.registerGoalLifecycle(sid, "")
	}
	cs.CleanupAllSessionRuntime()

	for _, sid := range []string{"sess-all-1", "sess-all-2"} {
		if cs.isGoalArmed(sid) || lookupGoalLifecycle(sid) != nil {
			t.Fatalf("会话 %s 的运行时状态未被全量清理", sid)
		}
	}
}

// TestStopChatDisarmsGoal（审计 I2，2026-11-17）：
// 用户点「停止生成」后，goal 自动续跑许可必须被解除——否则 settled defer
// 看到 armed 仍 true 会自动再发起下一轮，直接违背用户的停止意图。
func TestStopChatDisarmsGoal(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	sid := "sess-stop-goal"
	// goal 表有 FK 到 sessions——测试须先建真实会话行（生产路径天然满足）
	if _, err := store.db.Exec("INSERT INTO sessions (id, title, created_at, updated_at) VALUES (?, 't', 0, 0)", sid); err != nil {
		t.Fatalf("建会话: %v", err)
	}
	cs.ArmGoalForSession(sid)
	if !cs.isGoalArmed(sid) {
		t.Fatal("前置：应已 arm")
	}
	cs.StopChat(sid)
	if cs.isGoalArmed(sid) {
		t.Fatal("StopChat 后应解除 goal armed（否则会自动续跑）")
	}
	// 目标状态本身仍持久（用户可 resume 重 arm）
	if _, err := store.CreateGoal(sid, "g1", "持久目标", 5); err != nil {
		t.Fatal(err)
	}
	g, _ := store.GetGoal(sid)
	if g == nil || g.Phase != GoalPhaseActive {
		t.Fatal("停止不应改变持久目标状态")
	}
	// resume 可重 arm（DSH 语义）
	cs.ArmGoalForSession(sid)
	if !cs.isGoalArmed(sid) {
		t.Fatal("resume 应能重 arm")
	}
}

// TestStopChatAllDisarmsAllGoals（审计 I2）：全局停止解除所有会话的续跑许可。
func TestStopChatAllDisarmsAllGoals(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	for _, sid := range []string{"s1", "s2", "s3"} {
		cs.ArmGoalForSession(sid)
	}
	cs.StopChat("")
	for _, sid := range []string{"s1", "s2", "s3"} {
		if cs.isGoalArmed(sid) {
			t.Fatalf("全局停止后会话 %s 的 armed 应被清除", sid)
		}
	}
}

// TestDeleteSessionRemovesGoalAndDeliverables（审计 I1）：
// 删除会话必须连带清理 goal 与 deliverables（无 FK 的旧库也要一致）。
func TestDeleteSessionRemovesGoalAndDeliverables(t *testing.T) {
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sid, err := store.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGoal(sid, "g1", "目标", 5); err != nil {
		t.Fatal(err)
	}
	if err := store.SetDeliverables(sid, []Deliverable{{Path: "D:/x.txt"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSession(sid); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	var goalN, delN int
	_ = store.db.QueryRow("SELECT COUNT(*) FROM session_goals WHERE session_id=?", sid).Scan(&goalN)
	_ = store.db.QueryRow("SELECT COUNT(*) FROM session_deliverables WHERE session_id=?", sid).Scan(&delN)
	if goalN != 0 || delN != 0 {
		t.Fatalf("删除会话后 goal/deliverables 应被清理，实际 goal=%d deliverables=%d", goalN, delN)
	}
}
