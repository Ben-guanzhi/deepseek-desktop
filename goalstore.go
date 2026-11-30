package main

// 会话目标持久化（D1 / DSH_ALIGNMENT_RC3，对齐 DSH `dsh-goal`）。
//
// 语义（与 DSH 逐条对齐，见 DSH_ALIGNMENT_RC3.md §1.1）：
//   - 每会话最多一个**当前**目标：未完成（active/paused/blocked）时必须先
//     edit/pause/resume/complete/block/clear 之一，才能建新目标；
//     completed 可被直接替换。
//   - compare-and-set：update 带 revision（取自 get_goal），不匹配 → 拒绝
//     （模型需重新 get 再改，防止并发视图过期）。
//   - 四个持久阶段 active | paused | blocked | complete；
//     blocked 携带稳定策略码 + 自由文本解释——provider 限额、预算耗尽、
//     执行错误、需要人输入共用同一阶段而不是派生新状态。
//   - armed（自动续跑许可）是**进程本地**标志：不持久、resume/fork 后需重 arm。
//
// 与 DSH 的差异（如实）：DSH 用事件源 Session log 存目标（projection 形态），
// 本项目用独立表（与 todos 同款取舍：目标不进消息树、不计 token、重启可见）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// 目标阶段。
const (
	GoalPhaseActive   = "active"
	GoalPhasePaused   = "paused"
	GoalPhaseBlocked  = "blocked"
	GoalPhaseComplete = "complete"
)

// GoalAction update_goal 的动作枚举（对齐 DSH UPDATE_ACTIONS）。
const (
	GoalActionEdit    = "edit"
	GoalActionPause   = "pause"
	GoalActionResume  = "resume"
	GoalActionComplete = "complete"
	GoalActionBlocked = "blocked"
	GoalActionClear   = "clear"
)

// defaultMaxGoalRounds 默认轮次上限（对齐 DSH 默认 256）。
const defaultMaxGoalRounds = 256

// Goal 一个会话的持久目标（前端/模型可见形态）。
type Goal struct {
	GoalID        string `json:"goalId"`
	Objective     string `json:"objective"`
	Phase         string `json:"phase"`         // active | paused | blocked | complete
	BlockedCode   string `json:"blockedCode,omitempty"`
	BlockedReason string `json:"blockedReason,omitempty"`
	Revision      int64  `json:"revision"`
	RoundsDone    int    `json:"roundsDone"`
	MaxRounds     int    `json:"maxRounds"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// scanGoal 行扫描。
func scanGoal(scan func(dest ...any) error) (*Goal, error) {
	var g Goal
	var blockedCode, blockedReason sql.NullString
	err := scan(&g.GoalID, &g.Objective, &g.Phase, &blockedCode, &blockedReason,
		&g.Revision, &g.RoundsDone, &g.MaxRounds, &g.CreatedAt, &g.UpdatedAt)
	if err != nil {
		return nil, err
	}
	g.BlockedCode = blockedCode.String
	g.BlockedReason = blockedReason.String
	return &g, nil
}

// GetGoal 读取会话的当前目标；无目标返回 (nil, nil)。
func (s *SessionStore) GetGoal(sessionID string) (*Goal, error) {
	if s == nil || sessionID == "" {
		return nil, nil
	}
	row := s.db.QueryRow(
		`SELECT goal_id, objective, phase, blocked_code, blocked_reason, revision, rounds_done, max_rounds, created_at, updated_at
		 FROM session_goals WHERE session_id=?`, sessionID)
	g, err := scanGoal(row.Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return g, err
}

// CreateGoal 创建会话目标。
// 未完成阶段已存在 → 拒绝（completed 可直接替换）；maxRounds<=0 → 默认 256。
func (s *SessionStore) CreateGoal(sessionID, goalID, objective string, maxRounds int) (*Goal, error) {
	if s == nil || sessionID == "" || goalID == "" {
		return nil, fmt.Errorf("创建目标缺少会话或目标标识")
	}
	if str := trimSpaceBytes(objective); str == "" {
		return nil, fmt.Errorf("目标内容为空")
	}
	if maxRounds <= 0 {
		maxRounds = defaultMaxGoalRounds
	}
	if existing, err := s.GetGoal(sessionID); err != nil {
		return nil, err
	} else if existing != nil && existing.Phase != GoalPhaseComplete {
		return nil, fmt.Errorf("会话已有未完成目标（%s），请先 edit/pause/resume/complete/block/clear", existing.Phase)
	}
	now := time.Now().UnixMilli()
	_, err := s.db.Exec(
		`INSERT INTO session_goals (session_id, goal_id, objective, phase, revision, rounds_done, max_rounds, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', 1, 0, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   goal_id=excluded.goal_id, objective=excluded.objective, phase='active',
		   blocked_code=NULL, blocked_reason=NULL, revision=1, rounds_done=0,
		   max_rounds=excluded.max_rounds, updated_at=excluded.updated_at`,
		sessionID, goalID, objective, maxRounds, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetGoal(sessionID)
}

// UpdateGoal 对目标做 compare-and-set 更新（revision 不匹配 → 错误，模型需重新 get）。
// action ∈ edit | pause | resume | complete | blocked | clear。
// 返回更新后的目标；clear 返回 (nil, nil)。
func (s *SessionStore) UpdateGoal(sessionID, goalID, action string, revision int64, objective string, maxRounds int, blockedCode, blockedReason string) (*Goal, error) {
	if s == nil || sessionID == "" {
		return nil, fmt.Errorf("更新目标缺少会话")
	}
	cur, err := s.GetGoal(sessionID)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, fmt.Errorf("会话没有目标")
	}
	if cur.GoalID != goalID {
		return nil, fmt.Errorf("目标 id 不匹配（当前 %s）", cur.GoalID)
	}
	if cur.Revision != revision {
		return nil, fmt.Errorf("revision 过期（当前 %d，请求 %d）：请重新 get_goal 后再改", cur.Revision, revision)
	}
	now := time.Now().UnixMilli()
	newRevision := cur.Revision + 1
	switch action {
	case GoalActionEdit:
		obj := cur.Objective
		if str := trimSpaceBytes(objective); str != "" {
			obj = objective
		}
		mr := cur.MaxRounds
		if maxRounds > 0 {
			mr = maxRounds
		}
		if _, err := s.db.Exec(
			`UPDATE session_goals SET objective=?, max_rounds=?, revision=?, updated_at=? WHERE session_id=?`,
			obj, mr, newRevision, now, sessionID); err != nil {
			return nil, err
		}
	case GoalActionPause:
		if cur.Phase != GoalPhaseActive {
			return nil, fmt.Errorf("只有 active 目标可暂停（当前 %s）", cur.Phase)
		}
		if _, err := s.db.Exec(
			`UPDATE session_goals SET phase='paused', revision=?, updated_at=? WHERE session_id=?`,
			newRevision, now, sessionID); err != nil {
			return nil, err
		}
	case GoalActionResume:
		// 对齐 DSH：stopped（paused/blocked）或 active-but-disarmed 可 resume，
		// 且仅在轮次上限有余量时。
		if cur.Phase == GoalPhaseComplete {
			return nil, fmt.Errorf("已完成的目标不可恢复")
		}
		if cur.RoundsDone >= cur.MaxRounds {
			return nil, fmt.Errorf("轮次上限已用尽（%d/%d），请 edit 提高上限或新建目标", cur.RoundsDone, cur.MaxRounds)
		}
		if _, err := s.db.Exec(
			`UPDATE session_goals SET phase='active', blocked_code=NULL, blocked_reason=NULL, revision=?, updated_at=? WHERE session_id=?`,
			newRevision, now, sessionID); err != nil {
			return nil, err
		}
	case GoalActionComplete:
		if _, err := s.db.Exec(
			`UPDATE session_goals SET phase='complete', blocked_code=NULL, blocked_reason=NULL, revision=?, updated_at=? WHERE session_id=?`,
			newRevision, now, sessionID); err != nil {
			return nil, err
		}
	case GoalActionBlocked:
		if str := trimSpaceBytes(blockedReason); str == "" {
			return nil, fmt.Errorf("blocked 动作必须提供 blocked_reason")
		}
		if _, err := s.db.Exec(
			`UPDATE session_goals SET phase='blocked', blocked_code=?, blocked_reason=?, revision=?, updated_at=? WHERE session_id=?`,
			blockedCode, blockedReason, newRevision, now, sessionID); err != nil {
			return nil, err
		}
	case GoalActionClear:
		if _, err := s.db.Exec(`DELETE FROM session_goals WHERE session_id=?`, sessionID); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("未知动作 %q（可选 edit/pause/resume/complete/blocked/clear）", action)
	}
	return s.GetGoal(sessionID)
}

// GoalAdvanceRound 轮次推进：一轮自动续跑完成后 rounds_done+1。
// 达到上限 → 目标转 blocked（budget-exhausted）——模型在下一轮提示里看到
// 上限耗尽，可 edit 提高上限或 complete。
// 返回推进后的目标（上限耗尽时是 blocked 形态）。
func (s *SessionStore) GoalAdvanceRound(sessionID string) (*Goal, error) {
	cur, err := s.GetGoal(sessionID)
	if err != nil || cur == nil {
		return cur, err
	}
	if cur.Phase != GoalPhaseActive {
		return cur, nil
	}
	next := cur.RoundsDone + 1
	// CAS 纪律（审计 J3，SICP 抽象屏障判据发现）：轮次推进**改变目标状态**
	//（rounds_done / phase / blocked_reason），必须递增 revision——否则持有旧
	// revision 的模型仍可 update_goal 成功，覆盖刚发生的 blocked/轮次转换。
	// 与 UpdateGoal 五动作「每次变更必增 revision」保持一致。
	newRevision := cur.Revision + 1
	if next >= cur.MaxRounds {
		_, err = s.db.Exec(
			`UPDATE session_goals SET rounds_done=?, phase='blocked', blocked_code='budget-exhausted',
			 blocked_reason=?, revision=?, updated_at=? WHERE session_id=?`,
			next, fmt.Sprintf("轮次上限 %d 已用尽；可 update_goal(edit) 提高上限后 resume，或 complete", cur.MaxRounds),
			newRevision, time.Now().UnixMilli(), sessionID)
	} else {
		_, err = s.db.Exec(
			`UPDATE session_goals SET rounds_done=?, revision=?, updated_at=? WHERE session_id=?`,
			next, newRevision, time.Now().UnixMilli(), sessionID)
	}
	if err != nil {
		return nil, err
	}
	return s.GetGoal(sessionID)
}

// goalJSON 目标的 JSON 视图（模型结果/前端共用）。
func goalJSON(g *Goal) string {
	if g == nil {
		return "{}"
	}
	b, err := json.Marshal(g)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// trimSpaceBytes 去除首尾空白（目标内容非空校验用）。
func trimSpaceBytes(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

// ─────────────── 交付物声明（D7，对齐 DSH tool-present）───────────────

// SetDeliverables 覆盖写入会话的交付物声明（present 工具调用；整体覆盖）。
func (s *SessionStore) SetDeliverables(sessionID string, items []Deliverable) error {
	if s == nil || sessionID == "" {
		return fmt.Errorf("SetDeliverables 缺少会话")
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO session_deliverables (session_id, items_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET items_json=excluded.items_json, updated_at=excluded.updated_at`,
		sessionID, string(data), time.Now().UnixMilli())
	return err
}

// GetDeliverables 读取会话的交付物声明（无记录返回空切片）。
func (s *SessionStore) GetDeliverables(sessionID string) ([]Deliverable, error) {
	if s == nil || sessionID == "" {
		return nil, nil
	}
	var raw string
	err := s.db.QueryRow(`SELECT items_json FROM session_deliverables WHERE session_id=?`, sessionID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []Deliverable
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, nil // 数据损坏按空处理（辅助信息不阻断）
	}
	return items, nil
}
