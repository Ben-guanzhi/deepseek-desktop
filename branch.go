package main

// 会话分支（对齐 Pi 的 /tree + /fork，ROADMAP P1 的遗留项）。
//
// 数据模型早就在（P0-1 的 parent_id / context_edit / entry_type），缺的是
// **「当前以哪个条目为叶子」的持久化**与**导航 UI**：
//
//   - 此前 activeBranch 恒取 entries[len-1]，appendMessage 也恒以最后一条为父
//     → 树永远退化成一条链，parent_id 形同虚设。
//   - 现在 sessions.active_leaf_uid 记录活动叶子：
//       · 新消息以它为父 → 从任意条目继续都形成真正的分支
//       · activeBranch 以它为起点回溯 → 上下文只含该分支
//       · 切回原叶子即可「回到过去」，原始历史一条不删
//
// 语义边界与 Pi 一致：**分支不复制数据**（Pi 的 /tree 也是同一 JSONL 内换 leaf），
// /fork 才新建会话（复制活动分支的条目，新 uid、同样的父子结构）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// BranchNode 分支树的一个节点（供前端渲染）。
type BranchNode struct {
	UID       string `json:"uid"`
	ParentUID string `json:"parentUid"`
	Role      string `json:"role"`
	// Headline 内容首行摘要（UI 展示用，避免把整段对话塞进树里）。
	Headline  string `json:"headline"`
	CreatedAt int64  `json:"createdAt"`
	// Depth 相对树根的深度（0 = 根）。
	Depth int `json:"depth"`
	// IsActiveLeaf 是否当前活动叶子。
	IsActiveLeaf bool `json:"isActiveLeaf"`
	// OnActiveBranch 是否在「根 → 活动叶子」的路径上。
	OnActiveBranch bool `json:"onActiveBranch"`
	// Children 直接子节点数（UI 显示分叉用）。
	Children int `json:"children"`
}

// activeLeafUID 返回会话的活动叶子 uid。
//
// 优先读 sessions.active_leaf_uid；为空（历史会话 / 从未分支过）时回退到
// 最后一条条目——**保持既有线性行为**，这是迁移能无痛落地的关键。
//
// 会话不存在时返回 ("", nil)：空会话没有叶子是**语义真**，且让 GetMessages
// 对已删会话保持「返回空列表」而非报错（与删除前的行为一致）。
// 需要严格校验的写入路径（SetActiveLeaf）另有存在性检查。
func activeLeafUID(q rowQueryer, sessionID string) (string, error) {
	var uid sql.NullString
	err := q.QueryRow("SELECT active_leaf_uid FROM sessions WHERE id=?", sessionID).Scan(&uid)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if uid.Valid && strings.TrimSpace(uid.String) != "" {
		return uid.String, nil
	}
	return leafUID(q, sessionID)
}

// SetActiveLeaf 设置会话的活动叶子。
//
// uid 为空串表示「回到最后一条」（清除分支选择）。uid 必须属于该会话，
// 否则报错——避免写进一个悬空引用让上下文永远构建失败。
func (s *SessionStore) SetActiveLeaf(sessionID, uid string) error {
	return s.SetActiveLeafIfRevision(sessionID, uid, nil, nil)
}

// SetActiveLeafIfRevision 带乐观并发 CAS 的活动叶子切换。
func (s *SessionStore) SetActiveLeafIfRevision(sessionID, uid string, expectedRevision *int64, expectedNonce *string) error {
	return s.withBusyRetry(func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var curRev int64
		var curNonce string
		if err := tx.QueryRow("SELECT revision, nonce FROM sessions WHERE id=?", sessionID).Scan(&curRev, &curNonce); err != nil {
			return err
		}
		if err := checkSessionCAS(sessionID, curRev, curNonce, expectedRevision, expectedNonce); err != nil {
			return err
		}
		if strings.TrimSpace(uid) == "" {
			if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=NULL, updated_at=? WHERE id=?",
				time.Now().UnixMilli(), sessionID); err != nil {
				return err
			}
			return tx.Commit()
		}
		var exists int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM messages WHERE session_id=? AND uid=?", sessionID, uid,
		).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("条目 %s 不属于会话 %s", uid, sessionID)
		}
		if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=?, updated_at=? WHERE id=?",
			uid, time.Now().UnixMilli(), sessionID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// branchHeadline 取条目内容的首行作树节点摘要。
// 与 undoTimeline 的截断口径一致：按 rune 截断，避免中文被切成半字。
func branchHeadline(e StoredEntry, maxRunes int) string {
	text := strings.TrimSpace(e.Content)
	if text == "" {
		return ""
	}
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	text = strings.TrimSpace(text)
	r := []rune(text)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return text
}

// BranchTree 返回会话的分支树（按 root→leaf 的层级顺序）。
//
// 只返回 message 条目：context_edit / compaction / branch_summary 是**上下文层**
// 的控制条目，不该出现在导航树里（与 visibleMessages 的过滤保持一致）。
func (s *SessionStore) BranchTree(sessionID string) ([]BranchNode, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, err
	}
	// 只看 message 条目，保持与 UI 列表同源
	msgs := make([]StoredEntry, 0, len(entries))
	for _, e := range entries {
		if e.EntryType == EntryMessage || e.EntryType == "" {
			msgs = append(msgs, e)
		}
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, err
	}

	byUID := make(map[string]int, len(msgs))
	for i, e := range msgs {
		if e.UID != "" {
			byUID[e.UID] = i
		}
	}

	// 活动分支：从 leaf 回溯到根，收集 uid 集合与「根→叶」顺序
	onBranch := make(map[string]bool, len(msgs))
	var chain []string
	cur := leaf
	for depth := 0; cur != ""; depth++ {
		idx, ok := byUID[cur]
		if !ok {
			break
		}
		onBranch[cur] = true
		chain = append(chain, cur)
		cur = msgs[idx].ParentID
	}

	// 子节点计数（按父分组）
	childCount := make(map[string]int, len(msgs))
	for _, e := range msgs {
		if e.ParentID != "" {
			childCount[e.ParentID]++
		}
	}

	// 每个节点的真实深度（相对树根）。
	// 只对活动分支算深度会把兄弟分支排到 -1、排到最前，树就散架了。
	//
	// 一次正向遍历即可：parent 必然先于 child 创建（追加时 parent 必须已存在），
	// 所以 depthOf[parent] 一定已经算出。悬空 parent（导入的旧数据）按根处理。
	depthOf := make(map[string]int, len(msgs))
	for _, e := range msgs {
		if e.ParentID == "" {
			depthOf[e.UID] = 0
			continue
		}
		if d, ok := depthOf[e.ParentID]; ok {
			depthOf[e.UID] = d + 1
		} else {
			depthOf[e.UID] = 0
		}
	}

	// 输出：按 depth 升序、同深度按 created_at 升序，保证树的稳定呈现
	nodes := make([]BranchNode, 0, len(msgs))
	for _, e := range msgs {
		nodes = append(nodes, BranchNode{
			UID:            e.UID,
			ParentUID:      e.ParentID,
			Role:           e.Role,
			Headline:       branchHeadline(e, 80),
			CreatedAt:      e.CreatedAt,
			Depth:          depthOf[e.UID],
			IsActiveLeaf:   e.UID == leaf,
			OnActiveBranch: onBranch[e.UID],
			Children:       childCount[e.UID],
		})
	}
	sort.SliceStable(nodes, func(a, b int) bool {
		if nodes[a].Depth != nodes[b].Depth {
			return nodes[a].Depth < nodes[b].Depth
		}
		return nodes[a].CreatedAt < nodes[b].CreatedAt
	})
	return nodes, nil
}

// CloneSession 复制**当前活动分支**到新会话（Pi 的 /clone）。
//
// 与 ForkSession 的区别只在「叶子从哪来」：/fork 由用户指定一个更早的节点，
// /clone 直接复制此刻的活动分支（root → 当前活动叶子）。
// 两者底层共用同一份复制逻辑。
func (s *SessionStore) CloneSession(sessionID, workspaceID string) (string, error) {
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return "", err
	}
	// 标题标成 (clone)：与「从更早节点分出来的 (fork)」在侧栏一眼区分
	return s.forkSession(sessionID, leaf, workspaceID, "(clone)")
}

// AppendBranchSummary 把一条 LLM 生成的分支摘要挂到指定节点下。
//
// 摘要是**上下文层**条目（entry_type=branch_summary），与 message 分开：
// UI 消息列表不显示它（visibleMessages 只取 EntryMessage），
// 但构建模型上下文时会作为 system 消息注入。
//
// 挂载点 = 被描述的节点（leafUID）。contextView 收集「父节点在**活动分支**上」
// 的 branch_summary——因此同一条摘要只在它所属的分支被激活时可见，
// 不会串到兄弟分支（与 context_edit 的「分支相对」语义一致）。
//
// 语义对齐 Pi：切分支时可为刚离开的那条分支生成摘要，挂到分支点上，
// 之后回到该分支时模型能立刻恢复语境。
func (s *SessionStore) AppendBranchSummary(sessionID, leafUID, content string) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("分支摘要不能为空")
	}
	var exists int
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM messages WHERE session_id=? AND uid=?", sessionID, leafUID,
	).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return fmt.Errorf("节点 %s 不属于会话 %s", leafUID, sessionID)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	uid, err := genID()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO messages (session_id, uid, parent_id, entry_type, role, content, created_at)
		 VALUES (?, ?, ?, ?, 'system', ?, ?)`,
		sessionID, uid, leafUID, EntryBranchSummary, strings.TrimSpace(content), time.Now().UnixMilli(),
	); err != nil {
		return err
	}
	return tx.Commit()
}

// buildBranchSummaryPrompt 构造分支摘要请求。
//
// 与压缩摘要的区别：压缩是「把历史压成上下文」，分支摘要是「说明这条分支在做什么」，
// 用于切走后再回来时快速恢复语境。因此要求**保留目标与关键决策**，允许更短。
func buildBranchSummaryPrompt(branch []StoredEntry) string {
	msgs := make([]ChatMessage, 0, len(branch))
	for _, e := range branch {
		if e.EntryType != EntryMessage {
			continue
		}
		msgs = append(msgs, ChatMessage{Role: e.Role, Content: e.Content})
	}
	var sb strings.Builder
	sb.WriteString("请用中文为下面这段对话分支写一份简短说明（150 字以内），用于之后切回该分支时快速恢复语境。\n")
	sb.WriteString("要求：\n")
	sb.WriteString("1. 说明这条分支的**目标**（用户想达成什么）\n")
	sb.WriteString("2. 列出**已完成的关键动作**（不超过 5 条）\n")
	sb.WriteString("3. 列出**当前状态**（进行到哪一步、有无阻塞）\n")
	sb.WriteString("4. 不要复述原始对话，不要展开细节\n\n")
	sb.WriteString("分支内容：\n\n")
	sb.WriteString(serializeConversation(msgs))
	return sb.String()
}

// SummarizeBranch 用 LLM 为指定分支生成摘要并落库（Pi 的 branch summary）。
//
// 生成后挂在 leafUID 节点上；contextView 只在**该节点所在分支被激活**时
// 才把它注入上下文（见 compaction.go 的 branchSummaries 收集逻辑）。
func (s *SessionStore) SummarizeBranch(sessionID, leafUID, baseURL, apiKey, model string) (string, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return "", err
	}
	branch := activeBranch(entries, leafUID)
	if len(branch) == 0 {
		return "", fmt.Errorf("叶子 %s 无法解析出分支", leafUID)
	}
	prompt := buildBranchSummaryPrompt(branch)
	summary, err := summarizeConversation(context.Background(), baseURL, apiKey, model, prompt)
	if err != nil {
		return "", fmt.Errorf("生成分支摘要失败: %w", err)
	}
	if err := s.AppendBranchSummary(sessionID, leafUID, summary); err != nil {
		return "", err
	}
	return summary, nil
}

// ForkSession 从指定叶子复制活动分支到新会话（Pi 的 /fork）。
//
// 复制的是**活动分支**（根 → leaf），不是整棵会话树：新会话从该点继续时，
// 上下文与旧会话在该点的状态一致。新条目用新 uid，父子结构保持，
// 因此新会话后续的分支/编辑互不干扰。
func (s *SessionStore) ForkSession(sessionID, leafUID, workspaceID string) (string, error) {
	return s.forkSession(sessionID, leafUID, workspaceID, "(fork)")
}

// forkSession 是 CloneSession / ForkSession 的共用实现。
// titleSuffix 由入口决定（(clone) / (fork)），侧栏一眼区分来源。
func (s *SessionStore) forkSession(sessionID, leafUID, workspaceID, titleSuffix string) (string, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return "", err
	}
	// 解析活动分支（复用 activeBranch 语义，但 leaf 由调用方指定）
	branch := activeBranch(entries, leafUID)
	if len(branch) == 0 {
		return "", fmt.Errorf("叶子 %s 无法解析出分支", leafUID)
	}

	newSessionID, err := genID()
	if err != nil {
		return "", err
	}
	if workspaceID == "" {
		workspaceID = "ws-default"
	}
	// 标题：沿用来源会话 + 入口决定的后缀
	var srcTitle string
	if err := s.db.QueryRow("SELECT title FROM sessions WHERE id=?", sessionID).Scan(&srcTitle); err != nil {
		return "", err
	}
	title := srcTitle + " " + titleSuffix
	now := time.Now().UnixMilli()
	if _, err := s.db.Exec(
		`INSERT INTO sessions (id, title, pinned, workspace_id, archived, active_leaf_uid, created_at, updated_at)
		 VALUES (?, ?, 0, ?, 0, NULL, ?, ?)`,
		newSessionID, title, workspaceID, now, now,
	); err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// 先写入所有条目（新 uid），再按「旧 uid → 新 uid」映射回填 parent_id。
	// 不在分支里的条目（兄弟分支）不复制——否则新会话会带着一堆无关历史。
	uidMap := make(map[string]string, len(branch))
	for _, e := range branch {
		newUID, err := genID()
		if err != nil {
			return "", err
		}
		uidMap[e.UID] = newUID
	}
	for _, e := range branch {
		parent := ""
		if e.ParentID != "" {
			if mapped, ok := uidMap[e.ParentID]; ok {
				parent = mapped
			}
		}
		var attJSON, diffsJSON any
		if len(e.Attachments) > 0 {
			if b, err := json.Marshal(e.Attachments); err == nil {
				attJSON = string(b)
			}
		}
		if len(e.Diffs) > 0 {
			if b, err := json.Marshal(e.Diffs); err == nil {
				diffsJSON = string(b)
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO messages (session_id, uid, parent_id, entry_type, role, content, reasoning, attachments, diffs_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newSessionID, uidMap[e.UID], parent, e.EntryType, e.Role, e.Content, e.Reasoning, attJSON, diffsJSON, e.CreatedAt,
		); err != nil {
			return "", err
		}
	}
	// 活动叶子 = 分支末端（即被 fork 的那个叶子）
	if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=? WHERE id=?", uidMap[branch[len(branch)-1].UID], newSessionID); err != nil {
		return "", err
	}
	// P1（fork/clone 语义推演）：交付物**复制**、目标**不复制**。
	//   - deliverables 是「已交付的事实」——原会话交付的文件在盘上依然有效，
	//     新会话继续工作时这些声明仍指向真实文件，复制让前端卡片继续可用；
	//   - goal 是「原会话的完成目标」——fork 是另一条工作线，不该隐式背上
	//     一个自动续跑的目标（armed 本就不复制，goal 若复制则语义纠缠）。
	//     新会话要继续原目标 = 用户显式 create_goal。
	if items, derr := s.GetDeliverables(sessionID); derr == nil && len(items) > 0 {
		if b, jerr := json.Marshal(items); jerr == nil {
			if _, err := tx.Exec(
				`INSERT INTO session_deliverables (session_id, items_json, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(session_id) DO UPDATE SET items_json=excluded.items_json, updated_at=excluded.updated_at`,
				newSessionID, string(b), time.Now().UnixMilli(),
			); err != nil {
				return "", err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return newSessionID, nil
}
