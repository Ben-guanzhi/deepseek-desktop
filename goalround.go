package main

// 目标轮次驱动（D1 / DSH_ALIGNMENT_RC3，对齐 DSH `dsh-goal-round-driver`）。
//
// 职责（与 DSH 语义逐条对齐）：
//   1. **armed 管理**：自动续跑许可是进程本地标志——create 显式 arm；
//      pause/complete/block/clear 全部解除；session resume/fork 后需 resume 重 arm。
//   2. **轮次推进**：一轮 settled 后若 armed 且目标 active，rounds_done+1；
//      达到上限 → 目标转 blocked(budget-exhausted)，驱动停止。
//   3. **提示注入**：目标 active 时每轮在系统提示尾部注入 `<goal_round>` 块
//      （Objective / Round N/M / 续跑纪律）——对齐 DSH 的 renderGoalRoundPrompt。
//   4. **race fence**：followup 由单 goroutine 串行（复用 RunRegistry 的会话互斥），
//      不引入第二个调度面。
//
// 边界（如实，对齐 DSH README）：
//   - 目标存状态不排程工作——驱动只在「用户仍开着应用 + 会话空闲」时发起下一轮；
//   - 常规单轮工作不该建 goal；
//   - 轮次上限耗尽 → blocked(budget-exhausted)，模型可 edit 提高上限后 resume。

import (
	"fmt"
	"sync"
	"time"
)

// ArmGoalForSession 设置自动续跑许可（create_goal 成功后调用）。
func (c *ChatService) ArmGoalForSession(sessionID string) {
	c.goalRoundMu.Lock()
	c.goalArmed[sessionID] = true
	c.goalRoundMu.Unlock()
}

// disarmGoal 解除续跑许可（pause/complete/block/clear 后调用）。
func (c *ChatService) disarmGoal(sessionID string) {
	c.goalRoundMu.Lock()
	delete(c.goalArmed, sessionID)
	c.goalRoundMu.Unlock()
}

// isGoalArmed 查询续跑许可。
func (c *ChatService) isGoalArmed(sessionID string) bool {
	c.goalRoundMu.Lock()
	defer c.goalRoundMu.Unlock()
	return c.goalArmed[sessionID]
}

// goalRoundPrompt 渲染 `<goal_round>` 提示块（对齐 DSH renderGoalRoundPrompt 的
// 纪律要点：以工作区/工具结果/持久状态为权威，不要假设早先叙述仍成立）。
func goalRoundPrompt(g *Goal) string {
	return fmt.Sprintf(
		"<goal_round>\nObjective: %s\nRound: %d/%d\n\nContinue working toward the objective in this same session. "+
			"Treat the current workspace, tool results, and durable session state as authoritative; "+
			"inspect them instead of assuming earlier narration is still accurate. "+
			"When the objective is fully achieved, call update_goal(action=complete). "+
			"If you cannot make progress, call update_goal(action=blocked, blocked_reason=...) "+
			"with a stable policy code (e.g. provider-limit, execution-error, input-needed) instead of looping.\n</goal_round>",
		g.Objective, g.RoundsDone+1, g.MaxRounds)
}

// maybeAppendGoalPrompt 目标 active 且 armed 时在系统提示尾部追加轮次块。
// 挂点：buildConversation 组装完系统提示后调用。
func (c *ChatService) maybeAppendGoalPrompt(sessionID, systemPrompt string) string {
	if sessionID == "" || !c.isGoalArmed(sessionID) {
		return systemPrompt
	}
	store, err := c.sessionStore()
	if err != nil {
		return systemPrompt
	}
	g, err := store.GetGoal(sessionID)
	if err != nil || g == nil || g.Phase != GoalPhaseActive {
		return systemPrompt
	}
	sep := ""
	if systemPrompt != "" {
		sep = "\n\n"
	}
	return systemPrompt + sep + goalRoundPrompt(g)
}

// driveGoalAfterSettled 一轮 settled 后的自动续跑判定（streamChat 的 defer 里调用）。
// armed + active + 未达上限 → 发起下一轮。
// 任何失败只记日志——目标驱动是辅助机制，不阻塞主流程。
func (c *ChatService) driveGoalAfterSettled(sessionID string, emit func(kind, msg string)) {
	if sessionID == "" || !c.isGoalArmed(sessionID) {
		return
	}
	store, err := c.sessionStore()
	if err != nil {
		return
	}
	g, err := store.GetGoal(sessionID)
	if err != nil || g == nil {
		return
	}
	if g.Phase != GoalPhaseActive {
		// paused/blocked/complete：解除续跑（resume 才能重 arm）
		c.disarmGoal(sessionID)
		if g.Phase == GoalPhaseBlocked && emit != nil {
			emit("goal", fmt.Sprintf("目标已阻塞（%s）：%s", g.BlockedCode, g.BlockedReason))
		}
		return
	}
	// 轮次推进（含上限转 blocked）
	g, err = store.GoalAdvanceRound(sessionID)
	if err != nil {
		return
	}
	if g.Phase != GoalPhaseActive {
		c.disarmGoal(sessionID)
		if emit != nil {
			emit("goal", fmt.Sprintf("目标已阻塞（%s）：%s", g.BlockedCode, g.BlockedReason))
		}
		return
	}
	// 发起下一轮：驱动经 StreamChat（共享设置路径）。streamChat 的 goal 续跑
	// 分支允许 messages 为空——上下文照常从 store 构建，`<goal_round>` 提示由
	// buildConversation 注入。发起前自查关闭标志（N2：shutdown 与 300ms sleep
	// 之间的竞态——IsClosed 后不再发起）；RunRegistry 会话互斥在 Begin 内：
	// 并发满/回滚临界区时放弃本轮续跑（不排队，避免续跑挤占用户主动发送；
	// rounds_done 已推进，提示轮次如实反映）。
	go func() {
		time.Sleep(goalFollowupDelay)
		if c.runs.IsClosed() {
			return
		}
		_ = c.StreamChat(sessionID, nil, "")
	}()
}

// goalFollowupDelay 续跑发起前的短延迟（让 settled 事件先落 UI）。
const goalFollowupDelay = 300 * time.Millisecond

// goalLifecycleTable 会话 → 工具生命周期回调（D1/D5）。
// Phase 6 收编单例：可注册进 AppContext，经工具链透传，取代全局旁路。
// runSingleTool 是包级函数不持有 ChatService；goal 的 arm/disarm 与
// create_worktree 的执行需要 ChatService 能力，经此表注入（与 MCP source 同一模式）。
type goalLifecycleTable struct {
	mu sync.Mutex
	m  map[string]*goalLifecycle
}

// goalLifecycleRegistry 全局默认实例（作为 AppContext 注册的默认值；测试用）。
var goalLifecycleRegistry = &goalLifecycleTable{}

// register 注册会话的工具生命周期回调（幂等覆盖）。
func (t *goalLifecycleTable) register(sessionID string, lc *goalLifecycle) {
	t.mu.Lock()
	if t.m == nil {
		t.m = map[string]*goalLifecycle{}
	}
	t.m[sessionID] = lc
	t.mu.Unlock()
}

// unregister 注销会话（防 map 膨胀）。
func (t *goalLifecycleTable) unregister(sessionID string) {
	t.mu.Lock()
	delete(t.m, sessionID)
	t.mu.Unlock()
}

// lookup 工具层读取会话的回调（未注册返回 nil，工具调用安全降级）。
func (t *goalLifecycleTable) lookup(sessionID string) *goalLifecycle {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[sessionID]
}

// keys 返回当前持有的会话键（清理枚举用）。
func (t *goalLifecycleTable) keys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.m))
	for id := range t.m {
		out = append(out, id)
	}
	return out
}

type goalLifecycle struct {
	arm             func()
	disarm          func()
	createWorktree  func() (WorktreeCreateResult, error)
	setDeliverables func([]Deliverable)
}

// registerGoalLifecycle 注册会话的工具生命周期回调（streamChat 每轮调用，幂等覆盖；
// workRoot 为该轮解析的工作根——worktree 创建以它为仓库起点）。
func (c *ChatService) registerGoalLifecycle(sessionID, workRoot string) {
	if sessionID == "" {
		return
	}
	c.goalLifecycles().register(sessionID, &goalLifecycle{
		arm:            func() { c.ArmGoalForSession(sessionID) },
		disarm:         func() { c.disarmGoal(sessionID) },
		createWorktree: func() (WorktreeCreateResult, error) { return c.CreateWorktree(sessionID, workRoot) },
		setDeliverables: func(items []Deliverable) {
			if store, err := c.sessionStore(); err == nil {
				_ = store.SetDeliverables(sessionID, items)
			}
		},
	})
}

// unregisterGoalLifecycle 会话结束时注销（防 map 膨胀）。
func (c *ChatService) unregisterGoalLifecycle(sessionID string) {
	c.goalLifecycles().unregister(sessionID)
}

// CleanupSessionRuntime 清理一个会话的全部**进程内存态**（审计 H1，2026-11-17）。
//
// 修复缺口：此前四个注册表的清理函数都定义了却零生产调用——
// goalArmed / goalLifecycle / obsGuard / repeatTracker 在会话删除/应用退出后
// 永久残留（长会话应用的真实内存泄漏），且重建同 ID 会继承旧状态。
//
// 持久化状态（session_goals / session_deliverables / session_fts 等）由
// DeleteSession 的 DB 级联负责，本方法**只清进程内存态**，职责单一。
//
// 幂等：可重复调用（重复删除 map key 无害）。
func (c *ChatService) CleanupSessionRuntime(sessionID string) {
	if sessionID == "" || c == nil {
		return
	}
	// ① goal armed（进程本地续跑许可）
	c.goalRoundMu.Lock()
	delete(c.goalArmed, sessionID)
	c.goalRoundMu.Unlock()
	// ② goal 生命周期回调注册表
	c.unregisterGoalLifecycle(sessionID)
	// ③ read-before-edit 观察状态
	clearObservations(sessionID)
	// ④ 重复调用劝导窗口
	c.repeatTracker().clear(sessionID)
	// ⑤ 压缩 thrashing 状态（会话删除后复用同 id 不继承暂停）
	c.compactionThrashMu.Lock()
	delete(c.compactionThrash, sessionID)
	c.compactionThrashMu.Unlock()
}

// CleanupAllSessionRuntime 应用关闭时清理全部会话的进程内存态（审计 H3）。
// 枚举各注册表实际持有的会话键，不依赖外部传入列表——避免漏掉任何会话。
func (c *ChatService) CleanupAllSessionRuntime() {
	if c == nil {
		return
	}
	// goalArmed 的键覆盖「曾创建过目标」的会话；其余注册表键集可能不同，
	// 逐个枚举并清理（各自持锁快照后清）。
	c.goalRoundMu.Lock()
	armedIDs := make([]string, 0, len(c.goalArmed))
	for id := range c.goalArmed {
		armedIDs = append(armedIDs, id)
	}
	c.goalRoundMu.Unlock()

	lifecycleIDs := c.goalLifecycles().keys()

	seen := map[string]bool{}
	for _, id := range append(armedIDs, lifecycleIDs...) {
		if !seen[id] {
			seen[id] = true
			c.CleanupSessionRuntime(id)
		}
	}
}

// lookupGoalLifecycle 工具层读取会话的回调（未注册返回 nil，工具调用安全降级）。
func lookupGoalLifecycle(sessionID string) *goalLifecycle {
	goalLifecycleRegistry.mu.Lock()
	defer goalLifecycleRegistry.mu.Unlock()
	return goalLifecycleRegistry.m[sessionID]
}

// goalLifecycleFor 从工具执行选项解析 goal 生命周期表；未注入时回退到全局默认实例
// （测试直接调用 exec* 时未走工具链透传）。
func goalLifecycleFor(o toolExecOpts) *goalLifecycleTable {
	if o.goalLifecycles != nil {
		return o.goalLifecycles
	}
	return goalLifecycleRegistry
}
