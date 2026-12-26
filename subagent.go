package main

// subagent（GAP_PLAN B2a，对齐 DSH `dsh-subagent` / `tool-subagent`）。
//
// ── 是什么 ─────────────────────────────────────────────────────────────
// 让一个会话能**派生子代理**：子代理是一个**完整的真实会话**（复用会话树、
// 上下文压缩、undo/快照、权限门禁、worktree 隔离等全部基础设施），
// 外加一条父子关系。父会话可以继续对话，子代理在后台跑，跑完把结果交回来。
//
// ── 为什么是「真会话」而不是新运行时 ──────────────────────────────────
// DSH 的 subagent 服务有 139KB——因为它要重建一整套上下文/压缩/工具路由。
// 本项目的会话模型已经具备全部能力，所以 subagent = 一个会话 + parent 指针：
//   · RunRegistry 本来就按会话隔离（上限 3）→ 子代理直接占用配额，无需新运行时；
//   · worktree 注册表本来就按会话隔离 → 子代理默认启用隔离，
//     「并行改文件互不覆盖」的承诺天然成立；
//   · 权限/快照/undo 全部按会话工作 → 不需要任何适配。
//
// ── 单层（B2a）的边界 ─────────────────────────────────────────────────
// 本文件只实现**一层**：子代理自己不能再派生子代理（spawn 工具在子代理里不出现）。
// DSH 有 delegation depth 控制；本项目用「子代理的工具集不含 spawn_agent」表达，
// 更简单也更难出错（不需要在运行时传递深度）。

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// subagentState 子代理的运行时状态（内存态；会话本身在 DB 里）。
type subagentState struct {
	ChildID   string
	ParentID  string
	Prompt    string
	CreatedAt int64
	SettledAt int64
	// state: running | done | failed | cancelled
	State string
	// 最终结果（done 时有值）
	Result string
	// 失败原因
	Err string
	// 是否启用了 worktree 隔离
	Worktree bool
	// Notify 是否在 settle 时给父会话发 subagent:settled 事件。
	// 团队成员由 team:settled 统一通知，逐个发会造成 N 条噪音（B2b）。
	Notify bool
}

// subagentRegistryTable 进程内的子代理运行时状态（childID → state）。
// Phase 6 收编单例：可注册进 AppContext，经工具链透传，取代全局旁路。
//
// 为什么在内存里：子代理是**运行时**概念（正在跑/已结束），
// 重启后旧子代理的「运行中」状态没有意义。会话本身在 DB 里，
// 重启后仍能通过 parent_session_id 看到父子关系与历史。
type subagentRegistryTable struct {
	mu    sync.RWMutex
	byID  map[string]*subagentState
	order []string // 稳定顺序（便于 UI 列举）
	// host 子代理/团队工具的执行宿主（默认由 NewChatService 挂接所属 ChatService）。
	// 工具执行经 toolExecOpts.subagents 透传本表，不再依赖包级 subagentHost。
	host *ChatService
	// teams 同实例的团队表（与 byID 配对，隔离不同 ChatService 的运行时）。
	teams *teamRegistryTable
	// hooks 一次性终态回调（childID → handlers），与状态在同一把锁内取出、锁外调用。
	hooks map[string][]func(subagentState)
}

// subagentRegistry 全局默认实例（作为 AppContext 默认注册的表；测试/自由函数用）。
// 命名类型与默认实例保留以兼容直接操作默认表的测试；业务路径一律经 c.subagents() 解析。
var subagentRegistry = &subagentRegistryTable{byID: map[string]*subagentState{}, teams: defaultTeamRegistry}

func (t *subagentRegistryTable) getHost() *ChatService {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.host
}

func (t *subagentRegistryTable) setHost(h *ChatService) {
	t.mu.Lock()
	t.host = h
	t.mu.Unlock()
}

func (t *subagentRegistryTable) teamTable() *teamRegistryTable {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.teams != nil {
		return t.teams
	}
	return defaultTeamRegistry
}

// subagentHostFor 解析 spawn/team 工具宿主：显式注入了表则从表取（不跨实例回退全局），
// 未注入表（直接单测 exec* 工具体）回退包级 RegisterSubagentHost 注册的兼容宿主。
func subagentHostFor(o toolExecOpts) *ChatService {
	if o.subagents != nil {
		if h := o.subagents.getHost(); h != nil {
			return h
		}
	}
	return subagentHost
}

func teamHostFor(o toolExecOpts) *ChatService {
	if o.subagents != nil {
		if h := o.subagents.getHost(); h != nil {
			return h
		}
	}
	return teamHost
}

// subagentsFor 从工具执行选项解析子代理注册表；未注入时回退到全局默认实例。
func subagentsFor(o toolExecOpts) *subagentRegistryTable {
	if o.subagents != nil {
		return o.subagents
	}
	return subagentRegistry
}

// add 登记一个新子代理（幂等覆盖，追加 order）。
func (t *subagentRegistryTable) add(childID string, s *subagentState) {
	t.mu.Lock()
	if t.byID == nil {
		t.byID = map[string]*subagentState{}
	}
	t.byID[childID] = s
	t.order = append(t.order, childID)
	t.mu.Unlock()
}

// countRunning 统计某父会话仍在运行的子代理数。
func (t *subagentRegistryTable) countRunning(parentID string) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	n := 0
	for _, s := range t.byID {
		if s.ParentID == parentID && s.State == "running" {
			n++
		}
	}
	return n
}

// get 读取子代理状态（副本快照）。
func (t *subagentRegistryTable) get(childID string) (subagentState, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	s, ok := t.byID[childID]
	if !ok {
		return subagentState{}, false
	}
	return *s, true
}

// list 列出某父会话的所有子代理（按创建时间）。
func (t *subagentRegistryTable) list(parentID string) []subagentState {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []subagentState
	for _, id := range t.order {
		if s, ok := t.byID[id]; ok && s.ParentID == parentID {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// set 原子更新子代理状态。
func (t *subagentRegistryTable) set(childID string, fn func(*subagentState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s, ok := t.byID[childID]; ok {
		fn(s)
	}
}

// finalize 写终态（first-wins）：只有非终态（running/pending）才会被改写。
// 返回 (是否写入, 锁内快照)；未注册或已 settle 时返回 false。
func (t *subagentRegistryTable) finalize(childID string, state, errText, result string) (bool, subagentState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.byID[childID]
	if !ok {
		return false, subagentState{}
	}
	switch s.State {
	case "done", "failed", "cancelled":
		return false, subagentState{} // 已 settle，first-wins
	}
	s.State = state
	s.Err = errText
	s.Result = result
	s.SettledAt = time.Now().UnixMilli()
	return true, *s // 锁内取快照，锁外只读
}

// maxRunningSubagentsPerParent 每个父会话同时可运行的子代理上限（GAP_PLAN B2 风险项）。
// 防止模型在一轮里滥派子代理打爆 token 配额；RunRegistry 的全局上限（3）是第二道闸。
const maxRunningSubagentsPerParent = 2

// countRunningSubagents 统计某父会话仍在运行的子代理数（全局回退，测试/自由函数用）。
func countRunningSubagents(parentID string) int {
	return subagentRegistry.countRunning(parentID)
}

// subagentHost 包级兼容宿主：仅供直接调用 exec* 且不传 toolExecOpts.subagents 的旧测试使用。
// 生产路径的宿主挂在 c.subagents().host 上，由 NewChatService 自动绑定，不依赖全局注册。
var subagentHost *ChatService

// RegisterSubagentHost 注册默认表兼容宿主（测试用）。生产路径由 NewChatService 自动绑定表内 host。
func RegisterSubagentHost(c *ChatService) { subagentHost = c }

// ─────────────── 工具执行体（工具层调用）───────────────

// execSpawnAgent spawn_agent 工具：派生子代理并立即返回其会话 ID。
//
// 立即返回（不阻塞等结果）——父会话可以继续对话，子代理在后台跑。
// 结果用 agent_status / agent_result 轮询获取。
func execSpawnAgent(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := subagentHostFor(o)
	if host == nil {
		return "", unsupportedf("subagent", "子代理不可用（宿主未注册）")
	}
	prompt := strings.TrimSpace(argString(call.Arguments, "prompt"))
	if prompt == "" {
		prompt = strings.TrimSpace(argString(call.Arguments, "task"))
	}
	if prompt == "" {
		return "", fmt.Errorf("spawn_agent 缺少 prompt 参数")
	}
	worktree := true // 默认隔离：并行改文件不互相覆盖
	if v, ok := call.Arguments["worktree"]; ok {
		if b, ok := v.(bool); ok {
			worktree = b
		}
	}
	childID, err := host.SpawnSubagent(ctx, o.sessionID, prompt, worktree)
	if err != nil {
		return "", err
	}
	st, ok := subagentsFor(o).get(childID)
	wt := "已启用"
	if ok && !st.Worktree {
		wt = "未启用（创建失败，退化为共享工作区）"
	}
	return fmt.Sprintf("子代理已启动：%s（worktree 隔离：%s）\n用 agent_status(\"%s\") 查进度，agent_result(\"%s\") 取结果。",
		childID, wt, childID, childID), nil
}

// execAgentStatus agent_status 工具：查子代理进度。
func execAgentStatus(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := subagentHostFor(o)
	if host == nil {
		return "", unsupportedf("subagent", "子代理不可用（宿主未注册）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("agent_status 缺少 id 参数")
	}
	m, err := host.SubagentStatus(id)
	if err != nil {
		return "", err
	}
	return formatSubagentStatus(m), nil
}

// execAgentResult agent_result 工具：取子代理结果（未结束则返回当前状态）。
func execAgentResult(ctx context.Context, call ToolCall, o toolExecOpts) (string, error) {
	host := subagentHostFor(o)
	if host == nil {
		return "", unsupportedf("subagent", "子代理不可用（宿主未注册）")
	}
	id := strings.TrimSpace(argString(call.Arguments, "id"))
	if id == "" {
		return "", fmt.Errorf("agent_result 缺少 id 参数")
	}
	m, err := host.SubagentResult(id)
	if err != nil {
		return "", err
	}
	if settled, _ := m["settled"].(bool); !settled {
		return fmt.Sprintf("子代理仍在运行中。\n%s", formatSubagentStatus(m)), nil
	}
	if state, _ := m["state"].(string); state == "failed" || state == "cancelled" {
		return fmt.Sprintf("子代理未成功完成（%s）：%s", state, m["error"]), nil
	}
	result, _ := m["result"].(string)
	if result == "" {
		return "子代理已完成，但没有产出文本结果。", nil
	}
	return result, nil
}

// formatSubagentStatus 把状态 map 渲染成一行可读文本。
func formatSubagentStatus(m map[string]any) string {
	get := func(k string) string { s, _ := m[k].(string); return s }
	state := get("state")
	switch state {
	case "done":
		return "状态：已完成"
	case "failed":
		return fmt.Sprintf("状态：失败（%s）", get("error"))
	case "cancelled":
		return "状态：已取消"
	default:
		return "状态：运行中"
	}
}

// getSubagent 读子代理状态。
//
// **必须返回副本**：注册表里存的是指针，而 setSubagentState 会在锁内
// 通过指针原地改字段。若把指针交给读方，读方在锁外读 st.State 就与
// 写方的 fn(s) 构成数据竞争（go test -race 实测捕获）。
// 返回 subagentState 值（全为标量字段，拷贝即快照），读方拿到的是
// 某一时刻的一致视图，锁外随便读都不会竞争。
func getSubagent(childID string) (subagentState, bool) {
	return subagentRegistry.get(childID)
}

// listSubagents 列出某父会话的所有子代理（按创建时间）。同样返回副本切片。
func listSubagents(parentID string) []subagentState {
	return subagentRegistry.list(parentID)
}

// setSubagentState 原子更新子代理状态（全局回退，测试/自由函数用）。
func setSubagentState(childID string, fn func(*subagentState)) {
	subagentRegistry.set(childID, fn)
}

// ── 终态钩子（B2b 团队调度器用）────────────────────────────────────────
//
// 团队需要在某个成员结束时被唤醒，以便启动下一个等待中的成员。
// 与其把 ChatService 层层传进团队调度器，不如在这里留一个「终态回调」：
// 任何让子代理进入终态的路径（正常/失败/取消/panic）都恰好触发一次。
//
// 钩子在**锁外**调用（finalizeSubagent 先释放 subagentRegistry 的锁、
// 再释放 hooks 的锁），所以回调里可以安全地再次调度、甚至再创建子代理。
// onSubagentSettle 注册一次性终态回调到默认表（测试/兼容用）；业务路径用 t.onSettle。
func onSubagentSettle(childID string, fn func(subagentState)) {
	subagentRegistry.onSettle(childID, fn)
}

// onSettle 注册一次性终态回调（必须在启动 goroutine 之前注册）。
func (t *subagentRegistryTable) onSettle(childID string, fn func(subagentState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hooks == nil {
		t.hooks = map[string][]func(subagentState){}
	}
	t.hooks[childID] = append(t.hooks[childID], fn)
}

// finalizeSubagent 是**唯一**写终态的出口：状态 + 事件 + 钩子，恰好一次。
//
// **first-wins**：只有非终态（running/pending）才会被改写。
// 这一点至关重要——取消与 goroutine 的失败路径会竞争：
// CancelSubagent / CancelTeam 同步调 runs.Cancel 后立刻置 cancelled，
// 而 goroutine 要等 streamChat 返回 + 排空 delta（≥120ms）才置 failed。
// 若允许覆盖，最终状态取决于谁跑得慢（实测是 flake）；first-wins 让
// 「取消」稳定胜出，且多个成员的终态钩子同时到达时也只汇总一次。
func finalizeSubagent(childID string, state, errText, result string) {
	subagentRegistry.settle(childID, state, errText, result)
}

// settle 写终态（first-wins）并在锁外触发本表登记的一次性终态回调。
func (t *subagentRegistryTable) settle(childID, state, errText, result string) {
	t.mu.Lock()
	s, ok := t.byID[childID]
	if !ok {
		t.mu.Unlock()
		return
	}
	switch s.State {
	case "done", "failed", "cancelled":
		t.mu.Unlock()
		return // 已 settle，first-wins
	}
	s.State = state
	s.Err = errText
	s.Result = result
	s.SettledAt = time.Now().UnixMilli()
	st := *s // 锁内取快照，锁外只读
	hs := t.hooks[childID]
	delete(t.hooks, childID)
	t.mu.Unlock()

	if st.Notify {
		emitSubagentSettled(application.Get(), SubagentSettledEvent{
			ParentSessionID: st.ParentID,
			ChildSessionID:  childID,
			State:           state,
			Error:           errText,
			Result:          truncateText(result, 2000),
		})
	}
	for _, h := range hs {
		h(st)
	}
}

// ─────────────── 会话准备与运行（B2a 复用给 B2b）───────────────

// prepareSubagentSession 建子会话 + 父子关系 + 标题 + 可选 worktree +
// 注册运行时状态 + 落库用户消息。**不启动 goroutine**。
//
// initialState 允许团队先创建一批 "pending" 成员，由调度器按并发上限逐个启动。
func (c *ChatService) prepareSubagentSession(ctx context.Context, parentSessionID, prompt, titlePrefix string, worktree bool, initialState string) (string, error) {
	store, err := c.sessionStore()
	if err != nil {
		return "", err
	}
	parent, err := store.GetSession(parentSessionID)
	if err != nil {
		return "", fmt.Errorf("读取父会话失败: %w", err)
	}
	childID, err := store.CreateSessionInWorkspace(parent.WorkspaceID)
	if err != nil {
		return "", fmt.Errorf("创建子代理会话失败: %w", err)
	}
	if err := store.SetParentSession(childID, parentSessionID); err != nil {
		return "", fmt.Errorf("建立父子关系失败: %w", err)
	}
	if err := store.RenameSession(childID, titlePrefix+truncateText(prompt, 24)); err != nil {
		_ = err // 标题只是可读性，失败不致命
	}

	wtEnabled := false
	if worktree {
		if res, werr := c.worktrees.CreateWorktree(ctx, childID, parent.WorkspaceID); werr == nil {
			wtEnabled = res.Info.Path != ""
		}
		// worktree 创建失败不阻断：退化为共享工作区（如实告知）
	}

	tbl := c.subagents()
	tbl.add(childID, &subagentState{
		ChildID:   childID,
		ParentID:  parentSessionID,
		Prompt:    prompt,
		CreatedAt: time.Now().UnixMilli(),
		State:     initialState,
		Worktree:  wtEnabled,
		Notify:    true,
	})

	// 任务作为**用户消息**落库（streamChat 的上下文来自库）。
	if err := store.AppendMessage(childID, "user", prompt, "", false); err != nil {
		return "", fmt.Errorf("写入子代理任务失败: %w", err)
	}
	return childID, nil
}

// runSubagentSession 启动一个已准备好的子代理的第一轮（后台 goroutine）。
//
// 取消语义：streamChat 自己建 runCtx 并登记进 RunRegistry，所以取消走
// c.runs.Cancel(childID)（与前端「停止」同一通道）。
//
// Phase 2 修复 P47：assistant 落库职责已移回核心（AgentSession.Prompt 在
// agent:settled 前持久化）。子代理不再需要手工订阅 chat:delta 累积内容——
// 流结束后直接从存储读取最后一条 assistant 作为结果。
func (c *ChatService) runSubagentSession(childID, parentSessionID, prompt, workspaceID string) {
	tbl := c.subagents()
	store, err := c.sessionStore()
	if err != nil {
		tbl.settle(childID, "failed", err.Error(), "")
		return
	}
	// pending → running（团队调度器创建成员时初态是 pending）。
	// 只从 pending 转 running：若成员已被 team_cancel 置为终态，这里**不覆盖**，
	// 也不启动 goroutine（否则取消团队时会有「刚 picked up 但还没启动」的成员复活）。
	tbl.set(childID, func(s *subagentState) {
		if s.State == "pending" {
			s.State = "running"
		}
	})
	if st, ok := tbl.get(childID); !ok || st.State != "running" {
		return
	}

	go func() {
		defer func() {
			// panic 兜底：不能让子代理 goroutine 静默死掉
			if r := recover(); r != nil {
				tbl.settle(childID, "failed", fmt.Sprintf("子代理 panic: %v", r), "")
			}
		}()
		runErr := c.streamChat(c.ctx, childID, []ChatMessage{{Role: "user", Content: prompt}}, "", workspaceID)
		if runErr != nil {
			tbl.settle(childID, "failed", runErr.Error(), "")
			return
		}
		// 核心已落库 assistant；读取最后一条 assistant 作为结果。
		result := lastAssistantContent(store, childID)
		tbl.settle(childID, "done", "", result)
	}()
}

// lastAssistantContent 读取会话最后一条 assistant 消息内容（去空白）。
// 无 assistant 时返回空串（finalizeSubagent 会如实记录空结果）。
func lastAssistantContent(store *SessionStore, sessionID string) string {
	msgs, err := store.GetMessages(sessionID)
	if err != nil {
		return ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
			return strings.TrimSpace(msgs[i].Content)
		}
	}
	return ""
}

// SpawnSubagent 创建子代理会话并启动它的第一轮。
//
// 参数：
//
//	· parentSessionID 父会话
//	· prompt          子代理的任务
//	· worktree        是否启用 worktree 隔离（默认 true——并行改文件不互相覆盖）
//
// 返回子代理会话 ID。错误时返回 error（调用方如实报给模型）。
func (c *ChatService) SpawnSubagent(ctx context.Context, parentSessionID, prompt string, worktree bool) (string, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "", fmt.Errorf("子代理任务内容为空")
	}

	// 配额检查（GAP_PLAN B2 风险项）：每父会话同时最多 2 个运行中的子代理。
	// 放在建会话之前，避免超限时留下空的孤儿会话。
	if n := c.subagents().countRunning(parentSessionID); n >= maxRunningSubagentsPerParent {
		return "", fmt.Errorf("当前父会话已有 %d 个运行中的子代理（上限 %d），请等其中一个结束后再派生，或用 agent_status / agent_result 查询它们",
			n, maxRunningSubagentsPerParent)
	}

	childID, err := c.prepareSubagentSession(ctx, parentSessionID, prompt, "↳ ", worktree, "running")
	if err != nil {
		return "", err
	}
	store, err := c.sessionStore()
	if err != nil {
		return "", err
	}
	p, err := store.GetSession(parentSessionID)
	if err != nil {
		return "", fmt.Errorf("读取父会话失败: %w", err)
	}
	c.runSubagentSession(childID, parentSessionID, prompt, p.WorkspaceID)
	return childID, nil
}

// SetParentSession 建立父子关系（B2a）。
// 审计 J1（SICP 抽象屏障一致性）：并发子代理 spawn 与消息追加可能同时写 sessions 表，
// 与其他会话写操作一样走 busy 重试（SQLite 单写者下 BUSY 不该让父子关系丢失）。
func (s *SessionStore) SetParentSession(childID, parentID string) error {
	return s.withBusyRetry(func() error {
		_, err := s.db.Exec(`UPDATE sessions SET parent_session_id=? WHERE id=?`, parentID, childID)
		return err
	})
}

// ParentSessionID 读某会话的父会话 ID（NULL → 空串）。
func (s *SessionStore) ParentSessionID(sessionID string) (string, error) {
	var p sql.NullString
	if err := s.db.QueryRow(`SELECT parent_session_id FROM sessions WHERE id=?`, sessionID).Scan(&p); err != nil {
		return "", err
	}
	return p.String, nil
}

// SubagentStatus 查询子代理状态（绑定给前端/模型）。
func (c *ChatService) SubagentStatus(childID string) (map[string]any, error) {
	st, ok := c.subagents().get(childID)
	if !ok {
		return nil, fmt.Errorf("未知的子代理会话: %s", childID)
	}
	return map[string]any{
		"childId":   st.ChildID,
		"parentId":  st.ParentID,
		"state":     st.State,
		"prompt":    truncateText(st.Prompt, 200),
		"worktree":  st.Worktree,
		"createdAt": st.CreatedAt,
		"settledAt": st.SettledAt,
		"result":    truncateText(st.Result, 4000),
		"error":     st.Err,
	}, nil
}

// SubagentResult 取子代理结果，未结束时返回当前状态（不阻塞）。
//
// 设计说明：刻意**不做成阻塞式**——模型可以轮询，父会话不被卡住。
// DSH 的 result 工具会阻塞至 settle；本项目的对话是流式的、用户可中断，
// 阻塞式 API 会让「取结果」变成不可取消的操作。轮询 + 状态可见更安全。
func (c *ChatService) SubagentResult(childID string) (map[string]any, error) {
	st, ok := c.subagents().get(childID)
	if !ok {
		return nil, fmt.Errorf("未知的子代理会话: %s", childID)
	}
	// 用同一个快照构造返回，避免再查一次注册表出现前后不一致。
	m := map[string]any{
		"childId":   st.ChildID,
		"parentId":  st.ParentID,
		"state":     st.State,
		"prompt":    truncateText(st.Prompt, 200),
		"worktree":  st.Worktree,
		"createdAt": st.CreatedAt,
		"settledAt": st.SettledAt,
		"result":    truncateText(st.Result, 4000),
		"error":     st.Err,
	}
	m["settled"] = st.State == "done" || st.State == "failed" || st.State == "cancelled"
	return m, nil
}

// ListSubagents 列出父会话的子代理（绑定给前端 UI）。
func (c *ChatService) ListSubagents(parentSessionID string) ([]map[string]any, error) {
	list := c.subagents().list(parentSessionID)
	out := make([]map[string]any, 0, len(list))
	for _, st := range list {
		out = append(out, map[string]any{
			"childId":   st.ChildID,
			"state":     st.State,
			"prompt":    truncateText(st.Prompt, 120),
			"worktree":  st.Worktree,
			"createdAt": st.CreatedAt,
			"settledAt": st.SettledAt,
		})
	}
	return out, nil
}

// CancelSubagent 取消子代理（停止其运行中的轮次）。
//
// 注意与「排队中」的区分：RunRegistry 的槽位是排队语义，cancel 只影响
// 已 Begin 成功、真正在跑的轮次；pending 成员（团队里尚未启动）由
// finalizeSubagent 直接置终态即可，不需要动 RunRegistry。
func (c *ChatService) CancelSubagent(childID string) error {
	tbl := c.subagents()
	st, ok := tbl.get(childID)
	if !ok {
		return fmt.Errorf("未知的子代理会话: %s", childID)
	}
	if st.State == "running" {
		c.runs.Cancel(childID)
	}
	tbl.settle(childID, "cancelled", "用户取消", "")
	return nil
}

// truncateText 截断文本（按 rune，避免切断多字节字符）。
func truncateText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
