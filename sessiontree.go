package main

// 会话树与上下文投影（ROADMAP P0-1）。
//
// 动机：coding agent 的交付物是「对代码库的实际改动」，用户必须能回到分叉点继续工作，
// 而不是覆盖历史。因此会话条目需要树结构（id/parent_id），且「编辑/删除某条消息」
// 必须是 **append-only 的上下文改写**，而不是 UPDATE/DELETE 原始行。
//
// 语义对齐 Pi 的 `context_edit`（packages/coding-agent/docs/session-format.md）：
//   "It changes only future model context; the target entry and its metadata remain
//    unchanged in raw history, UI, exports, and session accounting."
//
// 本文件的三个层次：
//  1. 条目层   StoredEntry —— 一行 messages 记录（message 或 context_edit）
//  2. 分支层   activeBranch —— 从 leaf 沿 parent_id 回溯到 root
//  3. 投影层   visibleMessages —— 应用最新 context_edit，产出模型可见的消息条目
//
// 与 Pi 的差异（有意为之）：Pi 用 JSONL 文件；本项目继续用 SQLite，
// 只借它的「树 + append-only 编辑」语义，不借文件格式（见 PI_COMPARISON.md §3）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"
)

// 条目类型。
const (
	// EntryMessage 普通消息条目（参与上下文，可被 context_edit 改写）。
	EntryMessage = "message"
	// EntryContextEdit 上下文改写条目：target_id 指向被改写的消息 uid；
	// replacement 为 NULL 表示「从上下文省略」，非 NULL 表示「用该内容替换」。
	// 该条目自身不参与上下文。
	EntryContextEdit = "context_edit"

	// EntryCompaction / EntryBranchSummary 预留给 P0-2 压缩与分支摘要。
	// 现在不写入，但投影层已按「不参与上下文」处理，避免未来改投影逻辑。
	EntryCompaction    = "compaction"
	EntryBranchSummary = "branch_summary"
)

// StoredEntry 一条会话条目（对应 messages 表的一行，含树字段）。
type StoredEntry struct {
	ID          int64               `json:"id"`        // messages.id：稳定自增键，也是 FTS rowid
	UID         string              `json:"uid"`       // 条目唯一标识，供 parent_id / target_id 引用
	ParentID    string              `json:"parentId"`  // 父条目 uid；空串表示根
	EntryType   string              `json:"entryType"` // message | context_edit | compaction | branch_summary
	TargetID    string              `json:"targetId"`  // 仅 context_edit：被改写的消息 uid
	Replacement *string             `json:"replacement"` // 仅 context_edit：nil = 从上下文省略
	// 仅 compaction：第一个被保留的条目 uid 与其之前的估算 token 数。
	FirstKeptUID string `json:"firstKeptUID,omitempty"`
	TokensBefore int    `json:"tokensBefore,omitempty"`
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Reasoning   string              `json:"reasoning"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	// Diffs 本条消息期间的工具改动（P1-4）。
	Diffs     []ToolDiff `json:"diffs,omitempty"`
	// Usage 本条消息的 token 计量（P0-4）。
	Usage     *usageInfo `json:"usage,omitempty"`
	CreatedAt int64      `json:"createdAt"`
}

// rowQueryer 抽象 *sql.DB 与 *sql.Tx 的查询能力，让投影逻辑能在事务内复用。
type rowQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
	// QueryRow 供「取单个标量」的场景使用（活动叶子、存在性检查）；
	// *sql.DB 与 *sql.Tx 都满足，不改变接口的适用面。
	QueryRow(query string, args ...any) *sql.Row
}

// loadEntries 按 id 升序读取会话的全部条目（raw，含 context_edit）。
func (s *SessionStore) loadEntries(sessionID string) ([]StoredEntry, error) {
	return loadEntriesFrom(s.db, sessionID)
}

// loadEntriesFrom 是 loadEntries 的 queryer 版本（事务内可用）。
func loadEntriesFrom(q rowQueryer, sessionID string) ([]StoredEntry, error) {
	rows, err := q.Query(`
		SELECT id, COALESCE(uid,''), COALESCE(parent_id,''), COALESCE(entry_type,'message'),
		       COALESCE(target_id,''), replacement, COALESCE(first_kept_uid,''), COALESCE(tokens_before,0),
		       role, content, COALESCE(reasoning,''), attachments, diffs_json, usage_json, created_at
		FROM messages
		WHERE session_id=?
		ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredEntry
	var totalBytes int
	var oversized int
	for rows.Next() {
		var e StoredEntry
		var attJSON, repl, diffsJSON, usageJSON sql.NullString
		if err := rows.Scan(&e.ID, &e.UID, &e.ParentID, &e.EntryType,
			&e.TargetID, &repl, &e.FirstKeptUID, &e.TokensBefore,
			&e.Role, &e.Content, &e.Reasoning, &attJSON, &diffsJSON, &usageJSON, &e.CreatedAt); err != nil {
			return nil, err
		}
		if repl.Valid {
			r := repl.String
			e.Replacement = &r
		}
		if attJSON.Valid && attJSON.String != "" {
			_ = json.Unmarshal([]byte(attJSON.String), &e.Attachments)
		}
		if diffsJSON.Valid && diffsJSON.String != "" {
			_ = json.Unmarshal([]byte(diffsJSON.String), &e.Diffs)
		}
		if usageJSON.Valid && usageJSON.String != "" {
			_ = json.Unmarshal([]byte(usageJSON.String), &e.Usage)
		}
		if e.EntryType == "" {
			e.EntryType = EntryMessage
		}
		// 物化护栏（审计 C7，2026-11-17）：不截断数据——本地历史必须完整；
		// 只统计单条异常体量（> maxSnapshotBytes），超量时记日志让问题可见。
		// 投影层（visibleMessages/projectContext）与压缩层本来就不搬运全量附件，
		// 这里是让「单条巨型消息」在日志里现形而不是无声拖慢每次加载。
		totalBytes += len(e.Content) + len(e.Reasoning)
		if len(e.Content)+len(e.Reasoning) > maxSnapshotBytes {
			oversized++
		}
		out = append(out, e)
	}
	if oversized > 0 {
		log.Printf("会话 %s 有 %d 条超大消息（单条 > %d 字节，累计加载 %d 字节）——考虑用压缩或修剪收敛",
			sessionID, oversized, maxSnapshotBytes, totalBytes)
	}
	return out, rows.Err()
}

// activeBranch 从指定叶子沿 parent_id 回溯到 root，返回 root→leaf 顺序的条目。
//
// leafUID 为空或指向不存在的条目时，回退到最后一条（历史行为，保证健壮）。
// 调用方应优先用 activeLeafUID 取会话的活动叶子（sessions.active_leaf_uid）。
//
// 容错：parent_id 指向不存在的条目（导入的旧数据未回填、或历史遗留的物理删除）
// 时按根处理并停止回溯，而不是报错——保证上下文永远可构建。
func activeBranch(entries []StoredEntry, leafUID string) []StoredEntry {
	if len(entries) == 0 {
		return nil
	}
	leaf := leafUID
	if leaf == "" {
		leaf = entries[len(entries)-1].UID
	}
	byUID := make(map[string]int, len(entries))
	for i, e := range entries {
		if e.UID != "" {
			byUID[e.UID] = i
		}
	}
	if _, ok := byUID[leaf]; !ok {
		// 叶子不存在（会话被 trim 过 / 悬空引用）→ 退回最后一条
		leaf = entries[len(entries)-1].UID
	}
	cur := leaf
	var path []StoredEntry
	seen := make(map[string]bool, len(entries))
	for cur != "" && !seen[cur] {
		idx, ok := byUID[cur]
		if !ok {
			break
		}
		seen[cur] = true
		path = append(path, entries[idx])
		cur = entries[idx].ParentID
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path
}

// contextEdit 一次上下文改写的生效状态。
type contextEdit struct {
	omit     bool   // true：从上下文省略
	replaced bool   // true：用 content 替换
	content  string // replaced 时的内容
}

// effectiveEdits 计算每个 target 上**最新**的 context_edit。
// 这是 projectContext 与 resolveProjectedUID 的**唯一**编辑语义来源，
// 保证「显示什么」与「编辑第 N 条指向谁」永远一致。
func effectiveEdits(branch []StoredEntry) map[string]contextEdit {
	edits := make(map[string]contextEdit, len(branch))
	for _, e := range branch {
		if e.EntryType != EntryContextEdit || e.TargetID == "" {
			continue
		}
		if e.Replacement == nil {
			edits[e.TargetID] = contextEdit{omit: true}
		} else {
			edits[e.TargetID] = contextEdit{replaced: true, content: *e.Replacement}
		}
	}
	return edits
}

// visibleMessages 返回活动分支上「模型可见」的消息条目（已剔除被省略者）。
func visibleMessages(branch []StoredEntry) []StoredEntry {
	edits := effectiveEdits(branch)
	out := make([]StoredEntry, 0, len(branch))
	for _, e := range branch {
		if e.EntryType != EntryMessage {
			continue
		}
		if st, ok := edits[e.UID]; ok && st.omit {
			continue
		}
		out = append(out, e)
	}
	return out
}

// projectContext 把活动分支投影为模型可见的 StoredMessage 列表。
// 原始 content 永远不被修改：只有替换类编辑会覆盖输出内容。
func projectContext(branch []StoredEntry) []StoredMessage {
	edits := effectiveEdits(branch)
	visible := visibleMessages(branch)
	out := make([]StoredMessage, 0, len(visible))
	for _, e := range visible {
		m := StoredMessage{
			// 审计 F5：带上源条目 id，前端做稳定 React key / 高度缓存键
			ID:          e.ID,
			Role:        e.Role,
			Content:     e.Content,
			Reasoning:   e.Reasoning,
			Attachments: e.Attachments,
			Diffs:       e.Diffs,
			Usage:       e.Usage,
		}
		if st, ok := edits[e.UID]; ok && st.replaced {
			m.Content = st.content
		}
		out = append(out, m)
	}
	return out
}

// GetMessages 返回会话的**上下文可见**消息（应用 context_edit 后的投影），
// 即「模型看到的」与「聊天记录显示的」一致。
// 原始历史请用 GetMessagesRaw。
func (s *SessionStore) GetMessages(sessionID string) ([]StoredMessage, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, err
	}
	return projectContext(activeBranch(entries, leaf)), nil
}

// GetMessagesRaw 返回会话的**全部原始条目**（含 context_edit，content 未被改写）。
// 供审计、导出、以及未来「显示已从上下文移除」的 UI 使用。
func (s *SessionStore) GetMessagesRaw(sessionID string) ([]StoredEntry, error) {
	return s.loadEntries(sessionID)
}

// leafUID 返回会话当前 leaf 的 uid（新条目的 parent）。
// 无条目时返回空串（新条目成为根）。用 ORDER BY id DESC LIMIT 1 保持 O(1)，
// 避免每次 append 都全量加载条目（长会话下会退化成 O(n²)）。
func leafUID(q rowQueryer, sessionID string) (string, error) {
	rows, err := q.Query(`SELECT COALESCE(uid,'') FROM messages WHERE session_id=? ORDER BY id DESC LIMIT 1`, sessionID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}
	var uid string
	if err := rows.Scan(&uid); err != nil {
		return "", err
	}
	return uid, rows.Err()
}

// resolveProjectedEntry 把「投影列表中第 index 条」解析为对应条目。
//
// 前端统一用投影列表的下标调用 EditMessage/DeleteMessage（与 GetMessages 顺序一致），
// **不能**用 messages 表的 OFFSET——因为 context_edit 等条目也在表里，
// 且被省略的消息不应占下标。这是 P0-1 相对旧实现的关键修正。
func resolveProjectedEntry(q rowQueryer, sessionID string, index int) (StoredEntry, error) {
	if index < 0 {
		return StoredEntry{}, fmt.Errorf("消息索引越界")
	}
	entries, err := loadEntriesFrom(q, sessionID)
	if err != nil {
		return StoredEntry{}, err
	}
	leaf, err := activeLeafUID(q, sessionID)
	if err != nil {
		return StoredEntry{}, err
	}
	branch := activeBranch(entries, leaf)
	visible := visibleMessages(branch)
	if index >= len(visible) {
		return StoredEntry{}, fmt.Errorf("消息索引越界")
	}
	return visible[index], nil
}

// backfillEntryTree 为没有 uid 的历史条目补全 uid 与 parent_id（按 id 线性串联）。
//
// 幂等：只处理 uid 为 NULL/空的行。必须覆盖三条路径：
//   - v4→v5 schema 迁移
//   - 旧版 JSON 文件迁移（migrateLegacyJSON 写入的行没有 uid）
//   - 恢复备份后 reopen
//
// db 形态自带内层事务（调用方传 *sql.DB）；迁移事务内请用 backfillEntryTreeTx
// （审计 E1：外层事务里再 Begin 会报 "transaction has already begun"）。
func backfillEntryTree(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := backfillEntryTreeTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillEntryTreeTx 事务内版本（调用方提供事务；由调用方提交/回滚）。
func backfillEntryTreeTx(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT id, session_id FROM messages
		WHERE uid IS NULL OR uid=''
		ORDER BY session_id, id`)
	if err != nil {
		return err
	}
	type pending struct {
		id        int64
		sessionID string
		uid       string
	}
	var items []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.sessionID); err != nil {
			rows.Close()
			return err
		}
		p.uid = deterministicUID(p.id)
		items = append(items, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	// 先收集每会话**已有 uid** 的最后一条，作为待补行的起点 parent。
	lastBySession := make(map[string]string)
	existing, err := tx.Query(`
		SELECT session_id, uid FROM messages
		WHERE uid IS NOT NULL AND uid<>''
		ORDER BY session_id, id`)
	if err != nil {
		return err
	}
	for existing.Next() {
		var sid, uid string
		if err := existing.Scan(&sid, &uid); err != nil {
			existing.Close()
			return err
		}
		lastBySession[sid] = uid
	}
	existing.Close()
	if err := existing.Err(); err != nil {
		return err
	}

	stmt, err := tx.Prepare(`UPDATE messages SET uid=?, parent_id=?, entry_type=COALESCE(NULLIF(entry_type,''), 'message') WHERE id=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range items {
		parent := lastBySession[p.sessionID]
		if _, err := stmt.Exec(p.uid, parent, p.id); err != nil {
			return err
		}
		lastBySession[p.sessionID] = p.uid
	}
	return nil
}

// deterministicUID 为历史行生成稳定 uid（迁移可重复执行而结果一致）。
func deterministicUID(id int64) string {
	return fmt.Sprintf("m%016x", id)
}

// ensureEntryIndexes 创建树字段索引。
//
// 必须与 schema 常量分离：旧库升级时 messages 表已存在但尚无 uid/target_id 列，
// 若在 schema 常量里建索引会报 "no such column: uid"。因此在「建表 + 迁移」之后调用。
func ensureEntryIndexes(db *sql.DB) error {
	for _, ddl := range []string{
		"CREATE INDEX IF NOT EXISTS idx_messages_uid ON messages(uid)",
		"CREATE INDEX IF NOT EXISTS idx_messages_target ON messages(target_id)",
	} {
		if _, err := db.Exec(ddl); err != nil {
			return err
		}
	}
	return nil
}

// projectSessionContent 返回会话内「条目 id → 投影内容」与「可见性」映射。
//
// 搜索路径需要它：FTS 索引存的是投影后的内容，但 SELECT 若直接取 m.content
// 会拿到**原始**内容（与用户所见不一致）。这里复用与 projectContext 相同的
// effectiveEdits/visibleMessages，保证「显示、搜索、上下文」三者同源。
func (s *SessionStore) projectSessionContent(sessionID string) (content map[int64]string, visible map[int64]bool, err error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, nil, err
	}
	branch := activeBranch(entries, leaf)
	edits := effectiveEdits(branch)
	content = make(map[int64]string, len(branch))
	visible = make(map[int64]bool, len(branch))
	for _, e := range visibleMessages(branch) {
		c := e.Content
		if st, ok := edits[e.UID]; ok && st.replaced {
			c = st.content
		}
		content[e.ID] = c
		visible[e.ID] = true
	}
	return content, visible, nil
}

// resyncFTSFromEdits 按「上下文投影」重建整个全文索引。
//
// 用于导入/恢复之后：导入时逐条插入的是**原始内容**，但用户所见（可搜索的）
// 应是应用 context_edit 后的内容。全量重建是 O(n) 一次性成本，
// 只在导入/恢复路径调用，日常写入仍由 AppendMessage/appendContextEdit 增量维护。
func (s *SessionStore) resyncFTSFromEdits() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec("DELETE FROM messages_fts"); err != nil {
		return err
	}

	// 逐会话处理：投影是会话内概念，跨会话合并没有意义。
	rows, err := tx.Query("SELECT id FROM sessions")
	if err != nil {
		return err
	}
	var sessionIDs []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return err
		}
		sessionIDs = append(sessionIDs, sid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	stmt, err := tx.Prepare(`INSERT INTO messages_fts(rowid, content, session_id, role) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, sid := range sessionIDs {
		entries, err := loadEntriesFrom(tx, sid)
		if err != nil {
			return err
		}
		leaf, err := activeLeafUID(tx, sid)
		if err != nil {
			return err
		}
		branch := activeBranch(entries, leaf)
		edits := effectiveEdits(branch)
		for _, e := range visibleMessages(branch) {
			content := e.Content
			if st, ok := edits[e.UID]; ok && st.replaced {
				content = st.content
			}
			if _, err := stmt.Exec(e.ID, content, sid, e.Role); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// appendContextEdit 追加一条 context_edit 条目（append-only 上下文改写），并同步 FTS。
//
//   - replacement != nil：把目标消息在**未来上下文**中替换为该内容
//   - replacement == nil：把目标消息从**未来上下文**中省略
//
// 目标消息原始行不变（Pi 的 context_edit 语义）。该条目自身不进入上下文。
func appendContextEdit(tx *sql.Tx, sessionID, targetUID string, replacement *string) error {
	if targetUID == "" {
		return fmt.Errorf("context_edit 缺少目标条目")
	}
	// 校验目标存在并取 FTS 同步所需的 id/role。
	var targetID int64
	var targetRole string
	if err := tx.QueryRow(
		`SELECT id, role FROM messages WHERE session_id=? AND uid=?`, sessionID, targetUID,
	).Scan(&targetID, &targetRole); err != nil {
		return fmt.Errorf("上下文改写的目标条目不存在: %w", err)
	}
	uid, err := genID()
	if err != nil {
		return err
	}
	// 控制条目（context_edit）挂在当前活动叶子上。
	parent, err := activeLeafUID(tx, sessionID)
	if err != nil {
		return err
	}
	var repl any
	if replacement != nil {
		repl = *replacement
	}
	if _, err := tx.Exec(
		`INSERT INTO messages (session_id, uid, parent_id, entry_type, target_id, replacement, role, content, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, '', ?)`,
		sessionID, uid, parent, EntryContextEdit, targetUID, repl, EntryContextEdit, time.Now().UnixMilli(),
	); err != nil {
		return err
	}
	// 活动叶子推进到这条控制条目（P6 分支）。
	//
	// 这不是可选的：activeBranch 是从叶子**向上**回溯的，若把 context_edit 挂在
	// 叶子之下而不推进，它就成了叶子的子节点、不在回溯路径上，
	// effectiveEdits 看不到它 → 省略/替换全部失效。旧实现用
	// 「leaf = 最后一条（含控制条目）」天然满足这一点，现在必须显式推进。
	if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=? WHERE id=?", uid, sessionID); err != nil {
		return err
	}
	// FTS 跟随「用户所见」：替换后用新内容可被搜到，省略后不可被搜到。
	if replacement == nil {
		if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid=?`, targetID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO messages_fts(rowid, content, session_id, role) VALUES (?, ?, ?, ?)`,
			targetID, *replacement, sessionID, targetRole,
		); err != nil {
			return err
		}
	}
	return nil
}