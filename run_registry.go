package main

// 每会话运行注册表（ROADMAP P4）。
//
// 动机：此前 ChatService 用服务级单例控制并发——
//
//	streaming  atomic.Bool          // 全局：一次只能一轮
//	runCancel  context.CancelFunc    // 单槽：只能取消当前这一个
//	runWG      sync.WaitGroup        // 单组：shutdown 只能等一个
//
// 这使「并行多 agent」不可能：会话 A 在生成时，会话 B 只能排队或被拒。
//
// 现在改成**按会话**的句柄表：
//   - 同一会话同时最多一个 run（重复发起返回明确错误）
//   - 不同会话可同时运行，受 MaxConcurrentRuns 限制（超限排队而非报错）
//   - 取消按会话精确生效；shutdown 等待全部
//
// 与 Pi/OpenCode 的差异：OpenCode 每个会话是一个 tab + 独立 child session，
// 其并行还包含 subagent 嵌套；本项只做「同一进程内多个独立会话并行」，
// 不做会话内 subagent（Pi 明确 skip，OpenCode 需要 child session 基础设施）。
//
// 注意：并行的是**会话**，不是「同一会话里多个 agent 改同一批文件」——
// 后者需要 worktree 隔离（P5-4），否则会互相踩踏。

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// defaultMaxConcurrentRuns 默认并发上限：防止用户一次开 20 个 agent 打爆 API 配额与本地资源。
const defaultMaxConcurrentRuns = 3

// RunHandle 一次运行（一次 streamChat 调用）。
type RunHandle struct {
	SessionID string
	Cancel    context.CancelFunc
	StartedAt time.Time
}

// RunRegistry 每会话运行表 + 全局并发闸门。
type RunRegistry struct {
	mu    sync.Mutex
	runs  map[string]*RunHandle
	slots chan struct{} // 容量 = 并发上限
	wg    sync.WaitGroup
	// undoHeld 正在执行回滚的会话（审计 F1）：Begin 在这些会话上拒绝，
	// 与「运行中拒绝回滚」互为镜像，使检查与执行原子。
	undoHeld map[string]bool
	// closed 关闭标志（审计 N2，2026-11-19）：shutdown 后 Begin 一律拒绝。
	// 修复的竞态窗口：goal 续跑 goroutine 有 300ms sleep——shutdown 的
	// CancelAll/Wait 不包含「尚未 Begin」的它；关闭后它 Begin 会成功并
	// 发起真实网络请求（MCP/插件已关闭，行为未定义）。fire 边界的 runJob
	// 同理。closed 让关闭后的所有 Begin 快速失败。
	closed bool
}

// Close 标记注册表关闭（shutdown 时调用）：之后所有 Begin 快速失败。
// 已在运行的轮次由调用方 CancelAll + Wait 负责取消与回收——Close 只挡新增。
func (r *RunRegistry) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// IsClosed 返回关闭标志（goal 驱动等后台发起方可在发起前自查）。
func (r *RunRegistry) IsClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// NewRunRegistry 创建注册表；max<=0 时使用默认上限。
func NewRunRegistry(max int) *RunRegistry {
	if max <= 0 {
		max = defaultMaxConcurrentRuns
	}
	return &RunRegistry{
		runs:  make(map[string]*RunHandle),
		slots: make(chan struct{}, max),
	}
}

// Begin 为 sessionID 登记一次运行。
//
// 行为：
//   - 同一会话已有运行 → 立即返回错误（不排队，避免同一会话两条流互相污染历史）
//   - 全局并发已满 → **排队等待**，但等待过程可被 runCtx 取消（用户点「停止」不会卡住）
//
// 成功返回后调用方必须配对调用 End（含 defer）。
func (r *RunRegistry) Begin(runCtx context.Context, sessionID string, cancel context.CancelFunc) error {
	r.mu.Lock()
	// 审计 N2：注册表关闭后一律拒绝（shutdown 与 300ms 后的 goal 续跑 Begin
	// 之间的竞态窗口——CancelAll/Wait 覆盖不了「尚未 Begin」的后台发起方）。
	if r.closed {
		r.mu.Unlock()
		return fmt.Errorf("应用正在关闭，不再接受新的生成请求")
	}
	if _, exists := r.runs[sessionID]; exists {
		r.mu.Unlock()
		return fmt.Errorf("该会话已有回复正在生成中，请等待完成或先停止")
	}
	// 审计 F1：回滚临界区内拒绝新运行（与「运行中拒绝回滚」互为镜像）
	if r.undoHeld[sessionID] {
		r.mu.Unlock()
		return fmt.Errorf("该会话正在回滚中，请稍后再发送")
	}
	r.mu.Unlock()

	// 并发闸门：等待空位（可取消）
	select {
	case r.slots <- struct{}{}:
	case <-runCtx.Done():
		return fmt.Errorf("已取消")
	}

	r.mu.Lock()
	// 拿到槽位后再检查一次（等待期间可能有同会话的另一请求进入）
	if r.closed {
		r.mu.Unlock()
		<-r.slots
		return fmt.Errorf("应用正在关闭，不再接受新的生成请求")
	}
	if _, exists := r.runs[sessionID]; exists {
		r.mu.Unlock()
		<-r.slots
		return fmt.Errorf("该会话已有回复正在生成中，请等待完成或先停止")
	}
	if r.undoHeld[sessionID] {
		r.mu.Unlock()
		<-r.slots
		return fmt.Errorf("该会话正在回滚中，请稍后再发送")
	}
	r.runs[sessionID] = &RunHandle{SessionID: sessionID, Cancel: cancel, StartedAt: time.Now()}
	r.wg.Add(1)
	r.mu.Unlock()
	return nil
}

// End 注销一次运行并释放并发槽位（幂等）。
func (r *RunRegistry) End(sessionID string) {
	r.mu.Lock()
	_, exists := r.runs[sessionID]
	if exists {
		delete(r.runs, sessionID)
	}
	r.mu.Unlock()
	if !exists {
		return
	}
	select {
	case <-r.slots:
	default:
	}
	r.wg.Done()
}

// Cancel 精确取消某会话的运行；返回是否确有运行被取消。
func (r *RunRegistry) Cancel(sessionID string) bool {
	r.mu.Lock()
	h := r.runs[sessionID]
	r.mu.Unlock()
	if h == nil {
		return false
	}
	h.Cancel()
	return true
}

// CancelAll 取消全部运行（应用关闭 / 全局停止）。
func (r *RunRegistry) CancelAll() int {
	r.mu.Lock()
	handles := make([]*RunHandle, 0, len(r.runs))
	for _, h := range r.runs {
		handles = append(handles, h)
	}
	r.mu.Unlock()
	for _, h := range handles {
		h.Cancel()
	}
	return len(handles)
}

// IsRunning 判断某会话是否正在生成。
func (r *RunRegistry) IsRunning(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.runs[sessionID]
	return ok
}

// WithSessionSuspended 在「sessionID 必须无运行」的临界区内执行 fn（审计 F1，2026-11-17）。
//
// 修复 undoTo 的 check-then-act 竞态：修复前 UndoTo 先 IsRunning 检查再回滚，
// 检查与回滚之间 streamChat 的 Begin 可以插入（用户同时点「发送」与「回滚」），
// 回滚会与工具执行竞争。现在回滚全程持 `undoHeld[sessionID]` 互斥标记，
// Begin 在该会话有回滚标记时同样拒绝——两个方向都进不去，检查与执行原子。
//
// fn 返回的 error 原样透传；defer 保证标记在任何退出路径下清除。
func (r *RunRegistry) WithSessionSuspended(sessionID string, fn func() error) error {
	if sessionID == "" {
		return fn()
	}
	r.mu.Lock()
	if _, exists := r.runs[sessionID]; exists {
		r.mu.Unlock()
		return fmt.Errorf("该会话正在生成回复，无法回滚；请先停止生成")
	}
	if r.undoHeld == nil {
		r.undoHeld = map[string]bool{}
	}
	if r.undoHeld[sessionID] {
		r.mu.Unlock()
		return fmt.Errorf("该会话正在回滚中")
	}
	r.undoHeld[sessionID] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.undoHeld, sessionID)
		r.mu.Unlock()
	}()
	return fn()
}

// ActiveSessions 返回当前正在运行的会话 ID（按字典序，便于稳定展示）。
func (r *RunRegistry) ActiveSessions() []string {
	r.mu.Lock()
	out := make([]string, 0, len(r.runs))
	for id := range r.runs {
		out = append(out, id)
	}
	r.mu.Unlock()
	sort.Strings(out)
	return out
}

// ActiveCount 当前运行数。
func (r *RunRegistry) ActiveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// Wait 等待全部运行退出（最多 timeout）。返回是否在超时前全部结束。
func (r *RunRegistry) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
