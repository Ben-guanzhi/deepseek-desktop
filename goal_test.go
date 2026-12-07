package main

// D1 goal 三工具与轮次驱动回归测试（对齐 DSH `dsh-goal` 全组语义）。
//
// 覆盖：
//   1. CRUD：create/get/update（六动作）/clear
//   2. 单目标约束：未完成阶段建新目标被拒、completed 可直接替换
//   3. revision CAS：过期视图被拒绝
//   4. 状态机：pause/resume/complete/blocked 的合法迁移与非法迁移
//   5. blocked 必须带 reason；budget-exhausted 自动转 blocked
//   6. 轮次推进 GoalAdvanceRound（含上限转 blocked）
//   7. 工具层：create arm / pause complete block clear disarm / resume re-arm
//   8. 续跑分支：streamChat 的 goal-followup 空消息分支
//   9. armed 进程本地性（重启语义）

import (
	"strings"
	"testing"
)

// newGoalHarness 目标测试环境（会话 + mock 设置）。
func newGoalHarness(t *testing.T) (*SessionStore, string) {
	t.Helper()
	isolatedHome(t)
	store, err := NewSessionStore()
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.CreateSession()
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return store, id
}

func TestGoalCRUD(t *testing.T) {
	store, sid := newGoalHarness(t)

	// 无目标
	if g, _ := store.GetGoal(sid); g != nil {
		t.Fatalf("新会话应无目标，实际 %+v", g)
	}
	// create
	g, err := store.CreateGoal(sid, "g1", "完成迁移", 10)
	if err != nil {
		t.Fatalf("CreateGoal: %v", err)
	}
	if g.Phase != GoalPhaseActive || g.Revision != 1 || g.RoundsDone != 0 || g.MaxRounds != 10 {
		t.Fatalf("create 后形态不符: %+v", g)
	}
	// 未完成阶段建新目标被拒
	if _, err := store.CreateGoal(sid, "g2", "另一个", 0); err == nil {
		t.Fatal("未完成阶段应拒绝新目标")
	}
	// get
	g2, err := store.GetGoal(sid)
	if err != nil || g2 == nil || g2.GoalID != "g1" {
		t.Fatalf("GetGoal: %+v err=%v", g2, err)
	}
	// revision CAS：过期 revision 被拒
	if _, err := store.UpdateGoal(sid, "g1", GoalActionEdit, g2.Revision+5, "新内容", 0, "", ""); err == nil {
		t.Fatal("过期 revision 应被拒绝")
	}
	// edit 成功（objective + 上限）
	g3, err := store.UpdateGoal(sid, "g1", GoalActionEdit, g2.Revision, "迁移到 v3", 20, "", "")
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if g3.Objective != "迁移到 v3" || g3.MaxRounds != 20 || g3.Revision != g2.Revision+1 {
		t.Fatalf("edit 后形态不符: %+v", g3)
	}
}

func TestGoalCompletedReplace(t *testing.T) {
	store, sid := newGoalHarness(t)
	if _, err := store.CreateGoal(sid, "g1", "第一目标", 0); err != nil {
		t.Fatal(err)
	}
	g, _ := store.GetGoal(sid)
	if _, err := store.UpdateGoal(sid, "g1", GoalActionComplete, g.Revision, "", 0, "", ""); err != nil {
		t.Fatalf("complete: %v", err)
	}
	// completed 可被直接替换
	g2, err := store.CreateGoal(sid, "g2", "第二目标", 0)
	if err != nil {
		t.Fatalf("completed 后应可直接建新目标: %v", err)
	}
	if g2.GoalID != "g2" || g2.Phase != GoalPhaseActive {
		t.Fatalf("替换后形态不符: %+v", g2)
	}
}

func TestGoalStateMachine(t *testing.T) {
	store, sid := newGoalHarness(t)
	if _, err := store.CreateGoal(sid, "g1", "目标", 5); err != nil {
		t.Fatal(err)
	}
	g, _ := store.GetGoal(sid)

	// pause：active → paused
	p, err := store.UpdateGoal(sid, "g1", GoalActionPause, g.Revision, "", 0, "", "")
	if err != nil || p.Phase != GoalPhasePaused {
		t.Fatalf("pause: %+v err=%v", p, err)
	}
	// paused 不能再次 pause
	if _, err := store.UpdateGoal(sid, "g1", GoalActionPause, p.Revision, "", 0, "", ""); err == nil {
		t.Fatal("paused 再 pause 应被拒绝")
	}
	// resume：paused → active
	r, err := store.UpdateGoal(sid, "g1", GoalActionResume, p.Revision, "", 0, "", "")
	if err != nil || r.Phase != GoalPhaseActive {
		t.Fatalf("resume: %+v err=%v", r, err)
	}
	// blocked 必须带 reason
	if _, err := store.UpdateGoal(sid, "g1", GoalActionBlocked, r.Revision, "", 0, "provider-limit", ""); err == nil {
		t.Fatal("blocked 无 reason 应被拒绝")
	}
	b, err := store.UpdateGoal(sid, "g1", GoalActionBlocked, r.Revision, "", 0, "provider-limit", "模型限额")
	if err != nil || b.Phase != GoalPhaseBlocked || b.BlockedCode != "provider-limit" {
		t.Fatalf("blocked: %+v err=%v", b, err)
	}
	// blocked → resume（上限有余量）→ active
	r2, err := store.UpdateGoal(sid, "g1", GoalActionResume, b.Revision, "", 0, "", "")
	if err != nil || r2.Phase != GoalPhaseActive {
		t.Fatalf("blocked→resume: %+v err=%v", r2, err)
	}
	// complete
	c, err := store.UpdateGoal(sid, "g1", GoalActionComplete, r2.Revision, "", 0, "", "")
	if err != nil || c.Phase != GoalPhaseComplete {
		t.Fatalf("complete: %+v err=%v", c, err)
	}
	// complete 后不能 resume
	if _, err := store.UpdateGoal(sid, "g1", GoalActionResume, c.Revision, "", 0, "", ""); err == nil {
		t.Fatal("complete 后 resume 应被拒绝")
	}
}

func TestGoalAdvanceRoundBudgetExhausted(t *testing.T) {
	store, sid := newGoalHarness(t)
	if _, err := store.CreateGoal(sid, "g1", "小目标", 2); err != nil {
		t.Fatal(err)
	}
	// 第 1 轮：0→1，仍 active；**revision 必须递增**（审计 J3：轮次推进是状态变更）
	g1, err := store.GoalAdvanceRound(sid)
	if err != nil || g1.RoundsDone != 1 || g1.Phase != GoalPhaseActive {
		t.Fatalf("round 1: %+v err=%v", g1, err)
	}
	if g1.Revision != 2 {
		t.Fatalf("轮次推进应递增 revision（1→2），实际 %d", g1.Revision)
	}
	// 第 2 轮：1→2 == 上限 → blocked(budget-exhausted)
	g2, err := store.GoalAdvanceRound(sid)
	if err != nil {
		t.Fatalf("round 2: %v", err)
	}
	if g2.Phase != GoalPhaseBlocked || g2.BlockedCode != "budget-exhausted" {
		t.Fatalf("上限应转 blocked(budget-exhausted): %+v", g2)
	}
	if g2.Revision != 3 {
		t.Fatalf("转 blocked 也应递增 revision（2→3），实际 %d", g2.Revision)
	}
	// CAS：持有旧 revision 的更新必须被拒——修复前 blocked 会被旧 revision 误写
	if _, err := store.UpdateGoal(sid, "g1", GoalActionComplete, 1, "", 0, "", ""); err == nil {
		t.Fatal("轮次推进后旧 revision 应失效（CAS），否则会覆盖 blocked 状态")
	}
	// edit 提高上限后 resume 可继续
	g3, err := store.UpdateGoal(sid, "g1", GoalActionEdit, g2.Revision, "", 10, "", "")
	if err != nil {
		t.Fatalf("edit 上限: %v", err)
	}
	g4, err := store.UpdateGoal(sid, "g1", GoalActionResume, g3.Revision, "", 0, "", "")
	if err != nil || g4.Phase != GoalPhaseActive {
		t.Fatalf("提高上限后 resume: %+v err=%v", g4, err)
	}
}

func TestGoalClear(t *testing.T) {
	store, sid := newGoalHarness(t)
	if _, err := store.CreateGoal(sid, "g1", "目标", 0); err != nil {
		t.Fatal(err)
	}
	g, _ := store.GetGoal(sid)
	out, err := store.UpdateGoal(sid, "g1", GoalActionClear, g.Revision, "", 0, "", "")
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if out != nil {
		t.Fatalf("clear 应返回 nil 目标，实际 %+v", out)
	}
	if g2, _ := store.GetGoal(sid); g2 != nil {
		t.Fatalf("clear 后应无目标，实际 %+v", g2)
	}
}

func TestGoalToolLifecycle(t *testing.T) {
	store, sid := newGoalHarness(t)
	armed := false
	disarmed := false
	o := toolExecOpts{
		sessionID:  sid,
		store:      store,
		armGoal:    func() { armed = true; disarmed = false },
		disarmGoal: func() { disarmed = true; armed = false },
	}

	// create → arm
	out, err := execGoalTool(nil, ToolCall{Name: "create_goal", Arguments: map[string]any{
		"objective": "完成 D1", "maxGoalRounds": float64(3),
	}}, o)
	if err != nil || !strings.Contains(out, "goalId") {
		t.Fatalf("create_goal: %v out=%q", err, out)
	}
	if !armed || disarmed {
		t.Fatal("create 后应 arm")
	}
	g, _ := store.GetGoal(sid)

	// pause → disarm
	if _, err := execGoalTool(nil, ToolCall{Name: "update_goal", Arguments: map[string]any{
		"goal_id": g.GoalID, "revision": float64(g.Revision), "action": "pause",
	}}, o); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if !disarmed || armed {
		t.Fatal("pause 后应 disarm")
	}
	g, _ = store.GetGoal(sid)

	// resume → re-arm
	if _, err := execGoalTool(nil, ToolCall{Name: "update_goal", Arguments: map[string]any{
		"goal_id": g.GoalID, "revision": float64(g.Revision), "action": "resume",
	}}, o); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !armed {
		t.Fatal("resume 后应重新 arm")
	}
	g, _ = store.GetGoal(sid)

	// CAS 过期 → 错误文本（fail informative）
	out, err = execGoalTool(nil, ToolCall{Name: "update_goal", Arguments: map[string]any{
		"goal_id": g.GoalID, "revision": float64(g.Revision + 9), "action": "complete",
	}}, o)
	if err != nil {
		t.Fatalf("update_goal 过期不应返回 error（应作为文本给模型）: %v", err)
	}
	if !strings.Contains(out, "revision") {
		t.Fatalf("过期提示应说明 revision: %q", out)
	}
	// 用真实 revision complete → disarm
	g, _ = store.GetGoal(sid)
	if _, err := execGoalTool(nil, ToolCall{Name: "update_goal", Arguments: map[string]any{
		"goal_id": g.GoalID, "revision": float64(g.Revision), "action": "complete",
	}}, o); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if armed {
		t.Fatal("complete 后应 disarm（armed=false）")
	}
}

func TestGoalFollowupBranchInStreamChat(t *testing.T) {
	// goal 续跑分支：messages 为空 + active + armed → 合法；无目标 → 拒绝
	store, sid := newGoalHarness(t)
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m", APIKey: "k"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)

	// 无目标 + 空消息 → 拒绝
	if err := cs.StreamChat(sid, nil, ""); err == nil {
		t.Fatal("无目标的空消息应被拒绝")
	}
	// 有目标但未 arm → 拒绝（armed 是进程本地许可）
	if _, err := store.CreateGoal(sid, "g1", "目标", 5); err != nil {
		t.Fatal(err)
	}
	if err := cs.StreamChat(sid, nil, ""); err == nil {
		t.Fatal("未 armed 的空消息应被拒绝")
	}
	// arm 后 → 续跑分支放行（streamChat 会走真实网络——这里只验证「不再报空消息」错误）
	cs.ArmGoalForSession(sid)
	err := cs.StreamChat(sid, nil, "")
	if err != nil && strings.Contains(err.Error(), "消息列表为空") {
		t.Fatalf("armed 续跑不应被空消息守卫拦截: %v", err)
	}
	// （网络失败是预期——测试环境无真实端点；只要不是「消息列表为空」即分支正确）
}

func TestGoalArmedProcessLocal(t *testing.T) {
	// armed 是进程本地标志：重新创建 ChatService（模拟重启）后 armed 丢失，
	// 目标状态仍在（DB 持久）——与 DSH 语义一致。
	store, sid := newGoalHarness(t)
	ctx := NewAppContext()
	defer ctx.Close()
	ctx.Set("settings", mockSettingsProvider{s: Settings{Model: "m"}})
	ctx.Set("sessionStore", store)
	cs := NewChatService(ctx)
	cs.ArmGoalForSession(sid)

	if _, err := store.CreateGoal(sid, "g1", "目标", 5); err != nil {
		t.Fatal(err)
	}
	cs2 := NewChatService(ctx) // 新实例 = 模拟重启
	if cs2.isGoalArmed(sid) {
		t.Fatal("新实例的 armed 应为 false（续跑许可不持久）")
	}
	if g, _ := store.GetGoal(sid); g == nil || g.Phase != GoalPhaseActive {
		t.Fatalf("目标状态应持久（DB），实际 %+v", g)
	}
}
