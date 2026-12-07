package main

// 计划模式（GAP_PLAN A6，对齐 DSH `dsh-plan-mode`）。
//
// ── 解决什么 ─────────────────────────────────────────────────────────────
// 复杂任务里模型容易「边调研边改」，等用户看到时已经动了七八个文件。
// 计划模式让模型**先只调研与规划**，把完整计划交给用户审阅，
// 批准后才动手——把「方向错了」的成本从「改一堆文件」降到「改一段计划」。
//
// ── 语义（读 DSH 实现后对齐）────────────────────────────────────────────
//   · 开启后：每个模型请求注入一段「只做调研与规划、不要执行改动」的指引；
//   · `exit_plan_mode` 工具：模型提交完整计划 → 用户审阅 →
//       批准 = 退出计划模式并开始执行；保留计划 = 带着反馈继续修改；
//   · `/plan off` 直接退出；
//   · 状态**随会话持久化**（重启/导出导入后仍记住），与 DSH 的
//     「logged per-agent collaboration state」一致。
//
// ── 与 DSH 的差异（如实说明）────────────────────────────────────────────
// DSH 把计划模式做成「会话日志投影」（projection），因此 fork/resume 天然恢复。
// 本项目用 `sessions.plan_mode` 一列达到同样效果——语义等价、实现更轻，
// 且我们已经踩过一次「导出/导入漏字段」的坑（P36），这次从一开始就带上。

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 计划正文的形态校验：必须以 `# 标题` 开头（与 DSH 的 exit_plan_mode 一致）。
var (
	regexpPlanHeading  = regexp.MustCompile(`^#\s+\S`)
	regexpFirstHeading = regexp.MustCompile(`^#{1,6}\s+(.+?)\s*$`)
)

// nowMillis 统一当前时间（毫秒）。
func nowMillis() int64 { return time.Now().UnixMilli() }

// planGuidance 计划模式开启时注入的指引。
//
// 措辞要点：
//   - 明确「只调研与规划」，并给出**允许**的动作（读、搜索、问问题），
//     否则模型容易把「不做改动」理解成「什么都不做」；
//   - 明确「用 exit_plan_mode 提交」——这是唯一的出口；
//   - 给出计划的形态要求（markdown、以 # 标题开头），与工具的参数校验一致。
const planGuidance = `## 计划模式（当前处于计划模式）

用户要求先规划、后执行。**本轮及后续轮次只允许调研与规划，不得改动任何文件或系统状态。**

允许：读文件、搜索、运行只读命令来核实现状、向用户提问。
禁止：写入/编辑/删除文件、安装依赖、执行有副作用的命令（除非用户在本轮明确解除计划模式）。

完成调研后，用 ` + "`exit_plan_mode`" + ` 工具提交**完整计划**（markdown，以 ` + "`# 标题`" + ` 开头）。
用户会审阅：批准则退出计划模式并开始执行；需要修改则带着反馈继续规划。

计划应包含：目标、要改动的文件与改动点、执行顺序、验证方式、以及任何需要用户拍板的取舍。`

// planReviewTable 待审阅的计划（请求 ID → 结果 channel）。
// Phase 6 收编单例：可注册进 AppContext，经工具链透传，取代全局旁路。
// 与 question / confirm 两个注册表分离——三者的回填语义各不相同。
type planReviewTable struct {
	mu      sync.Mutex
	pending map[string]chan planReviewResult
}

// planReviewRegistry 全局默认实例（作为 AppContext 注册的默认值；测试用）。
var planReviewRegistry = &planReviewTable{}

// register 登记一个待审阅计划（请求 ID → channel）。
func (t *planReviewTable) register(id string, ch chan planReviewResult) {
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[string]chan planReviewResult{}
	}
	t.pending[id] = ch
	t.mu.Unlock()
}

// delete 移除一个待审阅计划（无论是否有结果）。
func (t *planReviewTable) delete(id string) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

// respond 回填审阅结果（无对应请求时忽略）。
func (t *planReviewTable) respond(id string, res planReviewResult) {
	t.mu.Lock()
	ch := t.pending[id]
	if ch != nil {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// planReviewResult 计划审阅结果。
type planReviewResult struct {
	Approved bool   // 用户是否批准
	Feedback string // 保留计划时用户的反馈（可为空）
}

// planReviewRequest 发往前端的计划审阅负载。
type planReviewRequest struct {
	ID        string `json:"id"`
	Plan      string `json:"plan"`
	Heading   string `json:"heading"` // 计划的第一个 # 标题（展示用，无则空）
	SessionID string `json:"sessionID,omitempty"`
}

// planModeState 会话的计划模式状态（进程内缓存，权威值在 DB）。
//
// 为什么要缓存：每轮构建会话消息时都要判断是否注入指引，
// 每次都查库会让「判断」变成一次 IO。但**以 DB 为准**——
// 缓存只用于读，写总是走 SetPlanMode（先写库、再更新缓存）。
var planModeCache struct {
	mu   sync.RWMutex
	data map[string]bool
}

// planModeOf 读会话的计划模式状态（带缓存）。
func planModeOf(q rowQueryer, sessionID string) (bool, error) {
	planModeCache.mu.RLock()
	if v, ok := planModeCache.data[sessionID]; ok {
		planModeCache.mu.RUnlock()
		return v, nil
	}
	planModeCache.mu.RUnlock()

	var v int
	err := q.QueryRow(`SELECT plan_mode FROM sessions WHERE id=?`, sessionID).Scan(&v)
	if err != nil {
		return false, err
	}
	planModeCache.mu.Lock()
	if planModeCache.data == nil {
		planModeCache.data = map[string]bool{}
	}
	planModeCache.data[sessionID] = v == 1
	planModeCache.mu.Unlock()
	return v == 1, nil
}

// SetPlanMode 开启/关闭会话的计划模式（绑定给前端 /plan 命令）。
func (s *SessionStore) SetPlanMode(sessionID string, active bool) error {
	v := 0
	if active {
		v = 1
	}
	// 审计 J1（SICP 抽象屏障一致性）：与其他会话写操作一样走 busy 重试——
	// /plan 命令与后台消息追加可能并发，SQLite 单写者下 BUSY 会让开关丢失。
	if err := s.withBusyRetry(func() error {
		_, err := s.db.Exec(`UPDATE sessions SET plan_mode=?, updated_at=? WHERE id=?`,
			v, nowMillis(), sessionID)
		return err
	}); err != nil {
		return err
	}
	planModeCache.mu.Lock()
	if planModeCache.data == nil {
		planModeCache.data = map[string]bool{}
	}
	planModeCache.data[sessionID] = active
	planModeCache.mu.Unlock()
	return nil
}

// sessionPlanGuidance 若会话处于计划模式，返回注入指引；否则返回空串。
func (c *ChatService) sessionPlanGuidance(sessionID string) string {
	store := c.mustSessionStore()
	if store == nil || sessionID == "" {
		return ""
	}
	on, err := planModeOf(store.db, sessionID)
	if err != nil || !on {
		return ""
	}
	return planGuidance
}

// exitPlanMode 工具执行体。
//
// 与 DSH 的 `exit_plan_mode` 语义一致：
//   - 仅在计划模式下可用；
//   - plan 必须是非空 markdown 且以 `# 标题` 开头；
//   - 用户批准 → 关闭计划模式，工具结果提示「开始执行」；
//   - 用户保留 → 返回错误（带上反馈），模型据此修订后再次提交。
func execExitPlanMode(ctx context.Context, sessionID string, store *SessionStore, reviews *planReviewTable, call ToolCall) (string, error) {
	if reviews == nil {
		reviews = planReviewRegistry
	}
	plan := strings.TrimSpace(argString(call.Arguments, "plan"))
	if !regexpPlanHeading.MatchString(plan) {
		return "", fmt.Errorf("exit_plan_mode 需要非空的 markdown 计划，且以 `# 标题` 开头")
	}
	if store != nil && sessionID != "" {
		on, err := planModeOf(store.db, sessionID)
		if err != nil {
			return "", fmt.Errorf("读取计划模式状态失败: %w", err)
		}
		if !on {
			return "", fmt.Errorf("exit_plan_mode 仅在计划模式下可用（当前未开启）")
		}
	}
	heading := firstMarkdownHeading(plan)

	id, err := genID()
	if err != nil {
		return "", err
	}
	ch := make(chan planReviewResult, 1)
	reviews.register(id, ch)
	defer reviews.delete(id)

	app := application.Get()
	if app == nil {
		return "", fmt.Errorf("无交互界面，无法请用户审阅计划（请直接用 /plan off 退出计划模式）")
	}
	app.Event.Emit("plan:review", planReviewRequest{ID: id, Plan: plan, Heading: heading, SessionID: sessionID})

	select {
	case res := <-ch:
		if res.Approved {
			if store != nil && sessionID != "" {
				if err := store.SetPlanMode(sessionID, false); err != nil {
					return "", fmt.Errorf("计划已批准，但关闭计划模式失败: %w", err)
				}
			}
			return "计划已获批准——计划模式已退出。**从下一步开始执行该计划**（用户已确认方向）。", nil
		}
		if res.Feedback != "" {
			return "", fmt.Errorf("用户选择继续规划，反馈如下：\n%s\n\n请据此修订计划并再次提交。", res.Feedback)
		}
		return "", fmt.Errorf("用户选择继续规划（未附反馈）。请检视计划是否遗漏了目标、改动点或验证方式，修订后再次提交。")
	case <-ctx.Done():
		return "", fmt.Errorf("审阅被中止；计划模式仍然保持开启")
	}
}

// RespondPlanReview 前端回填计划审阅结果（绑定）。
func (c *ChatService) RespondPlanReview(id string, approved bool, feedback string) {
	c.planReviews().respond(id, planReviewResult{Approved: approved, Feedback: feedback})
}

// firstMarkdownHeading 取 markdown 的第一个 # 标题文本（无则空串）。
func firstMarkdownHeading(md string) string {
	for _, line := range strings.Split(md, "\n") {
		if m := regexpFirstHeading.FindStringSubmatch(line); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}
