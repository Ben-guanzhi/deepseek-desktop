package main

// agent teams（GAP_PLAN B2b，对齐 DSH `dsh-experimental-agent-team`）。
//
// ── 是什么 ─────────────────────────────────────────────────────────────
// 多个子代理**共享一个目标**并行工作，结果汇总成一份。B2a 是「一父一子」；
// B2b 是「一父多子 + 一个调度器」：
//
//	team_create(goal, tasks[]) → 一次调用建 N 个成员（每个 = 一个真实子会话）
//	                          → 调度器按并发上限逐个启动
//	                          → 全部 settle 后汇总（结果按 tasks 顺序，确定性）
//	team_status(id)  → 查进度（每成员的状态）
//	team_results(id) → 取汇总（未全部结束则返回当前状态）
//	team_cancel(id)  → 取消未结束的成员
//
// ── 为什么不需要新 schema ──────────────────────────────────────────────
// B2a 已经确立：**运行时状态在内存、会话本体在 DB**。团队是运行时的调度概念，
// 重启后「某个团队正在跑」没有意义；成员是真实会话，重启后仍能从
// parent_session_id 看到父子关系与历史。因此沿用 B2a 的注册表 + 钩子，
// 不新增表 —— 也就不必再为导出/导入保真打补丁（P36 的教训）。
//
// ── 与 B2a 的边界 ─────────────────────────────────────────────────────
// 团队成员是**子代理**（parent_session_id 非空），因此自动继承单层约束：
// 它们看不到 spawn_agent / team_create，不会再派生孙代理或子团队。
//
// ── 共享目标如何注入 ───────────────────────────────────────────────────
// 每个成员的 prompt = goal + 它自己的 task + 「你是一个团队的一员」说明。
// 不把其它成员的结果喂给彼此（避免 N² 上下文与互相等待）；汇总由调度器做。
// 每个成员默认独立 worktree，避免并行改文件互相覆盖。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// maxTeamMembers 单个团队的成员上限（防止模型一次派 50 个任务打爆配额）。
const maxTeamMembers = 8

// maxConcurrentTeamMembers 团队内同时运行的成员上限。
//
// 为什么需要：RunRegistry 全局上限是 3（defaultMaxConcurrentRuns），
// 若把 8 个成员同时丢进去，多余 5 个会在 `slots` 通道上**排队**，
// 而排队期间它们已经登记为 running、占着 subagentRegistry 的状态。
// 更糟的是排队语义是「先到先服务」，团队无法控制谁先跑。
// 这里自己限流：一次只放行 N 个，成员结束（终态钩子）再放下一个。
const maxConcurrentTeamMembers = 2

// teamMember 一个团队成员（运行时，内存态）。
type teamMember struct {
	ChildID string
	Seq     int
	Label   string
	Task    string
	Prompt  string // 实际发给模型的完整任务（含共享目标）
}

// teamState 团队运行时状态（内存态）。
type teamState struct {
	TeamID          string
	ParentSessionID string
	Goal            string
	CreatedAt       int64
	SettledAt       int64
	// state: running | done | partial | cancelled
	State   string
	Error   string
	Members []teamMember
}

// teamRegistryTable 进程内的团队表（命名类型，可注册进 AppContext 并绑定到子代理表）。
type teamRegistryTable struct {
	mu    sync.RWMutex
	byID  map[string]*teamState
	order []string
}

var defaultTeamRegistry = &teamRegistryTable{byID: map[string]*teamState{}}

// teamRegistry 全局默认团队表（测试直接引用；业务路径用 c.teams()）。
var teamRegistry = defaultTeamRegistry

func (t *teamRegistryTable) get(teamID string) (teamState, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v, ok := t.byID[teamID]
	if !ok {
		return teamState{}, false
	}
	cp := *v
	cp.Members = append([]teamMember(nil), v.Members...)
	return cp, true
}

func (t *teamRegistryTable) set(teamID string, fn func(*teamState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v, ok := t.byID[teamID]; ok {
		fn(v)
	}
}

func (t *teamRegistryTable) put(teamID string, st *teamState) {
	t.mu.Lock()
	if t.byID == nil {
		t.byID = map[string]*teamState{}
	}
	t.byID[teamID] = st
	t.order = append(t.order, teamID)
	t.mu.Unlock()
}

func (t *teamRegistryTable) ids() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return append([]string(nil), t.order...)
}

// c.teams() 解析本实例的团队表（挂在子代理表的配对引用上，保证两者同一实例域）。
func (c *ChatService) teams() *teamRegistryTable {
	return c.subagents().teamTable()
}

func getTeam(teamID string) (teamState, bool)    { return teamRegistry.get(teamID) }
func setTeam(teamID string, fn func(*teamState)) { teamRegistry.set(teamID, fn) }

// teamHost 包级兼容宿主：仅供直接调用 exec* 且不传 toolExecOpts.subagents 的旧测试使用。
var teamHost *ChatService

// RegisterTeamHost 注册默认表兼容团队宿主（测试用）。生产路径由表内 host 提供。
func RegisterTeamHost(c *ChatService) { teamHost = c }

// ─────────────── 会话创建与调度 ───────────────

// CreateTeam 创建团队、建成员会话、注册终态钩子、启动有界并发调度。
//
// tasks 为 [{label, prompt}]，顺序 preserved（汇总按此顺序，确定性）。
// 返回 teamID；立即返回，不阻塞。
func (c *ChatService) CreateTeam(ctx context.Context, parentSessionID, goal string, tasks []TeamTask) (string, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return "", fmt.Errorf("团队目标为空")
	}
	if len(tasks) == 0 {
		return "", fmt.Errorf("团队任务列表为空")
	}
	if len(tasks) > maxTeamMembers {
		return "", fmt.Errorf("团队最多 %d 个成员（收到 %d 个），请合并任务后再创建", maxTeamMembers, len(tasks))
	}
	store, err := c.sessionStore()
	if err != nil {
		return "", err
	}
	parent, err := store.GetSession(parentSessionID)
	if err != nil {
		return "", fmt.Errorf("读取父会话失败: %w", err)
	}

	teamID, err := genID()
	if err != nil {
		return "", fmt.Errorf("生成团队 ID 失败: %w", err)
	}
	t := &teamState{
		TeamID:          teamID,
		ParentSessionID: parentSessionID,
		Goal:            goal,
		CreatedAt:       c.clock().Now().UnixMilli(),
		State:           "running",
		Members:         make([]teamMember, 0, len(tasks)),
	}

	// 1) 逐个准备成员会话（初态 pending：等调度器放行）。
	// 若中途失败，把已建的成员置为 failed 并触发它们的终态钩子 ——
	// 否则它们永远卡在 pending，且 subagentRegistry 会泄漏（B2b 实测审查发现）。
	subs := c.subagents()
	teams := c.teams()
	created := make([]string, 0, len(tasks))
	failCreated := func(reason string) (string, error) {
		for _, id := range created {
			subs.settle(id, "failed", reason, "")
		}
		return "", fmt.Errorf("%s", reason)
	}
	for i, task := range tasks {
		taskPrompt := strings.TrimSpace(task.Prompt)
		if taskPrompt == "" {
			return failCreated(fmt.Sprintf("第 %d 个成员的任务为空", i+1))
		}
		label := strings.TrimSpace(task.Label)
		if label == "" {
			label = fmt.Sprintf("成员%d", i+1)
		}
		memberPrompt := buildTeamMemberPrompt(goal, label, taskPrompt, len(tasks))
		childID, perr := c.prepareSubagentSession(ctx, parentSessionID, memberPrompt,
			"⧉ "+label+" · ", true, "pending")
		if perr != nil {
			return failCreated(fmt.Sprintf("创建第 %d 个成员失败: %v", i+1, perr))
		}
		created = append(created, childID)
		// 团队成员不逐个发 subagent:settled：由 team:settled 统一通知父会话，
		// 否则 8 个成员 = 8 条 UI 噪音（bounded output）。
		subs.set(childID, func(s *subagentState) { s.Notify = false })
		t.Members = append(t.Members, teamMember{
			ChildID: childID, Seq: i, Label: label, Task: taskPrompt, Prompt: memberPrompt,
		})
	}

	// 2) 注册团队（在启动任何成员之前，钩子回调能查到它）。
	teams.put(teamID, t)

	// 3) 注册终态钩子：每个成员结束时唤醒调度器（登记在所属子代理表，实例隔离）。
	for _, m := range t.Members {
		childID := m.ChildID
		subs.onSettle(childID, func(st subagentState) {
			c.onTeamMemberSettled(teamID, childID, st)
		})
	}

	// 4) 启动调度器（有界并发）。
	go c.teamScheduler(teamID, parent.WorkspaceID)
	return teamID, nil
}

// TeamTask 一个成员的任务（工具层解析后传入）。
type TeamTask struct {
	Label  string
	Prompt string
}

// buildTeamMemberPrompt 把共享目标 + 成员任务 + 团队协作说明拼成完整 prompt。
//
// 只说「你是一个团队的一员」和「专注自己的任务」，**不**把其它成员的结果
// 注入进来：那会让每个成员的上下文随 N 增长，还会诱导互相等待。
func buildTeamMemberPrompt(goal, label, task string, total int) string {
	return fmt.Sprintf(
		"【共享目标】%s\n\n"+
			"你是这个团队的第 %s 位成员（共 %d 位），彼此独立并行工作。"+
			"请只专注并完成**你自己的任务**，不要替其它成员做事、也不要等待它们。\n\n"+
			"【你的任务】%s\n\n"+
			"完成后用简洁的中文给出结论与关键改动（供汇总使用）。",
		goal, label, total, task)
}

// teamScheduler 有界并发调度：一次最多 maxConcurrentTeamMembers 个成员运行，
// 成员 settle 后（终态钩子）再放行下一个。全部 settle 后汇总。
func (c *ChatService) teamScheduler(teamID, workspaceID string) {
	teams := c.teams()
	t, ok := teams.get(teamID)
	if !ok {
		return
	}
	// 已启动计数 + 待启动队列（按 Seq 顺序）
	started := 0
	pending := append([]teamMember(nil), t.Members...)

	// 初轮：放行前 N 个
	launch := func() {
		for started < len(pending) && c.countTeamRunning(teamID) < maxConcurrentTeamMembers {
			m := pending[started]
			started++
			// 检查团队是否已被取消：取消后不再启动新成员
			if cur, ok := teams.get(teamID); ok && cur.State == "cancelled" {
				return
			}
			c.runSubagentSession(m.ChildID, t.ParentSessionID, m.Prompt, workspaceID)
		}
	}
	launch()

	// 等待「全部成员 settle」。轮询间隔走注入的时钟（默认真实时钟，测试可虚拟推进）。
	interval := 200 * time.Millisecond
	clk := c.clock()
	timer := clk.Timer(interval)
	defer timer.Stop()
	for {
		select {
		case <-timer.C():
			cur, ok := teams.get(teamID)
			if !ok {
				return
			}
			if cur.State == "cancelled" {
				return
			}
			launch()
			if c.allTeamMembersSettled(teamID) {
				c.finishTeam(teamID)
				return
			}
			timer.Reset(interval)
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *ChatService) countTeamRunning(teamID string) int {
	return countTeamRunningIn(c.teams(), c.subagents(), teamID)
}

func (c *ChatService) allTeamMembersSettled(teamID string) bool {
	return allTeamMembersSettledIn(c.teams(), c.subagents(), teamID)
}

func countTeamRunningIn(teams *teamRegistryTable, subs *subagentRegistryTable, teamID string) int {
	t, ok := teams.get(teamID)
	if !ok {
		return 0
	}
	n := 0
	for _, m := range t.Members {
		if st, ok := subs.get(m.ChildID); ok && st.State == "running" {
			n++
		}
	}
	return n
}

func allTeamMembersSettledIn(teams *teamRegistryTable, subs *subagentRegistryTable, teamID string) bool {
	t, ok := teams.get(teamID)
	if !ok {
		return false
	}
	for _, m := range t.Members {
		st, ok := subs.get(m.ChildID)
		if !ok {
			return false
		}
		switch st.State {
		case "done", "failed", "cancelled":
		default:
			return false
		}
	}
	return true
}

// 兼容旧测试：默认表上的查询辅助。
func countTeamRunning(teamID string) int {
	return countTeamRunningIn(teamRegistry, subagentRegistry, teamID)
}
func allTeamMembersSettled(teamID string) bool {
	return allTeamMembersSettledIn(teamRegistry, subagentRegistry, teamID)
}

// onTeamMemberSettled 终态钩子：一个成员结束 → 可能放行下一个 → 尝试汇总。
func (c *ChatService) onTeamMemberSettled(teamID, childID string, st subagentState) {
	if _, ok := c.teams().get(teamID); !ok {
		return
	}
	if c.allTeamMembersSettled(teamID) {
		c.finishTeam(teamID)
	}
}

// finishTeam 汇总所有成员结果，定团队终态，发通知。
//
// 汇总**只在内存里**做（不写父会话历史，保持 append-only）；
// 结果按成员 Seq 排序，保证确定性（与完成先后无关）。
func (c *ChatService) finishTeam(teamID string) {
	teams := c.teams()
	subs := c.subagents()
	// 用 set 的锁做「只汇总一次」的原子判定：多个成员的终态钩子
	// 可能几乎同时到达，若把判定放在锁外会重复发 team:settled。
	teams.set(teamID, func(t *teamState) {
		if t.State == "done" || t.State == "partial" || t.State == "cancelled" {
			return // 已汇总，幂等
		}
		results := make([]TeamMemberResult, 0, len(t.Members))
		failed := 0
		for _, m := range t.Members {
			st, ok := subs.get(m.ChildID)
			if !ok {
				continue
			}
			r := TeamMemberResult{
				ChildID: m.ChildID, Seq: m.Seq, Label: m.Label, Task: m.Task,
				State: st.State, Result: st.Result, Error: st.Err,
			}
			if st.State != "done" {
				failed++
			}
			results = append(results, r)
		}
		sort.Slice(results, func(i, j int) bool { return results[i].Seq < results[j].Seq })

		state := "done"
		if failed > 0 {
			state = "partial"
		}
		t.State = state
		t.SettledAt = c.clock().Now().UnixMilli()
		// 事件与状态同一临界区发出，保证 order；emit 不回调进 registry，无死锁。
		emitTeamSettled(applicationGet(), TeamSettledEvent{
			ParentSessionID: t.ParentSessionID,
			TeamID:          teamID,
			State:           state,
			MemberCount:     len(results),
			FailedCount:     failed,
		})
	})
}

// TeamMemberResult 单个成员的汇总条目（绑定给前端/模型）。
type TeamMemberResult struct {
	ChildID string `json:"childId"`
	Seq     int    `json:"seq"`
	Label   string `json:"label"`
	Task    string `json:"task"`
	State   string `json:"state"`
	Result  string `json:"result"`
	Error   string `json:"error"`
}

// ─────────────── 查询 / 取消 ───────────────

// TeamStatus 查团队进度（绑定给前端/模型）。
func (c *ChatService) TeamStatus(teamID string) (map[string]any, error) {
	t, ok := c.teams().get(teamID)
	if !ok {
		return nil, fmt.Errorf("未知的团队: %s", teamID)
	}
	subs := c.subagents()
	members := make([]map[string]any, 0, len(t.Members))
	running := 0
	for _, m := range t.Members {
		st, _ := subs.get(m.ChildID)
		members = append(members, map[string]any{
			"childId": m.ChildID, "seq": m.Seq, "label": m.Label,
			"task": truncateText(m.Task, 120), "state": st.State,
		})
		if st.State == "running" {
			running++
		}
	}
	return map[string]any{
		"teamId": t.TeamID, "goal": truncateText(t.Goal, 400),
		"parentId": t.ParentSessionID, "state": t.State,
		"createdAt": t.CreatedAt, "settledAt": t.SettledAt,
		"memberCount": len(t.Members), "running": running,
		"members": members, "error": t.Error,
	}, nil
}

// TeamResults 取团队汇总（未全部结束则返回当前状态，不阻塞）。
//
// 与 agent_result 同设计：轮询 + 状态可见，不做不可取消的阻塞等待。
func (c *ChatService) TeamResults(teamID string) (map[string]any, error) {
	t, ok := c.teams().get(teamID)
	if !ok {
		return nil, fmt.Errorf("未知的团队: %s", teamID)
	}
	subs := c.subagents()
	m, err := c.TeamStatus(teamID)
	if err != nil {
		return nil, err
	}
	results := make([]TeamMemberResult, 0, len(t.Members))
	failed := 0
	for _, mem := range t.Members {
		st, _ := subs.get(mem.ChildID)
		r := TeamMemberResult{
			ChildID: mem.ChildID, Seq: mem.Seq, Label: mem.Label, Task: mem.Task,
			State: st.State, Result: truncateText(st.Result, 4000), Error: st.Err,
		}
		if st.State != "done" {
			failed++
		}
		results = append(results, r)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Seq < results[j].Seq })
	allSettled := c.allTeamMembersSettled(teamID)
	m["settled"] = allSettled
	m["results"] = results
	m["failedCount"] = failed
	if allSettled {
		c.finishTeam(teamID)
		if cur, ok := c.teams().get(teamID); ok {
			m["state"] = cur.State
			m["settledAt"] = cur.SettledAt
		}
	}
	return m, nil
}

// CancelTeam 取消团队：把未结束的成员（running + pending）全部置为 cancelled。
func (c *ChatService) CancelTeam(teamID string) error {
	t, ok := c.teams().get(teamID)
	if !ok {
		return fmt.Errorf("未知的团队: %s", teamID)
	}
	subs := c.subagents()
	c.teams().set(teamID, func(t *teamState) {
		t.State = "cancelled"
		t.SettledAt = c.clock().Now().UnixMilli()
	})
	for _, m := range t.Members {
		st, ok := subs.get(m.ChildID)
		if !ok {
			continue
		}
		switch st.State {
		case "done", "failed", "cancelled":
			continue
		case "running":
			c.runs.Cancel(m.ChildID)
		}
		subs.settle(m.ChildID, "cancelled", "团队已取消", "")
	}
	emitTeamSettled(applicationGet(), TeamSettledEvent{
		ParentSessionID: t.ParentSessionID,
		TeamID:          teamID,
		State:           "cancelled",
		MemberCount:     len(t.Members),
		FailedCount:     0,
	})
	return nil
}

// ListTeams 列出某父会话的团队（绑定给前端 UI）。
func (c *ChatService) ListTeams(parentSessionID string) ([]map[string]any, error) {
	teams := c.teams()
	ids := teams.ids()
	out := make([]map[string]any, 0)
	for _, id := range ids {
		t, ok := teams.get(id)
		if !ok || t.ParentSessionID != parentSessionID {
			continue
		}
		out = append(out, map[string]any{
			"teamId": t.TeamID, "goal": truncateText(t.Goal, 120),
			"state": t.State, "memberCount": len(t.Members),
			"createdAt": t.CreatedAt, "settledAt": t.SettledAt,
		})
	}
	return out, nil
}

// applicationGet 取 Wails app（单独包一层，便于测试里不依赖全局单例）。
func applicationGet() *application.App { return application.Get() }
