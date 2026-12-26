package main

// 文件快照与 /undo /redo（ROADMAP P2-2）。
//
// 动机：coding agent 必须能撤销自己的改动。此前只有对话级操作
// （TrimMessages/EditMessage），**文件改动完全不可回滚**——改坏了只能靠用户自己的 git。
//
// 对齐 OpenCode snapshots 的语义边界：
//   - 只还原「被 assistant 步骤归因到的路径」，无关文件不动
//   - 明确**不是事务也不是备份**：shell 命令对外部服务/进程/网络/数据库的副作用不可逆
//   - "git-ignored" 无从判断，故本项目用「大小 / 忽略目录」两条硬边界替代
//
// 与 OpenCode 的差异（有意为之）：OpenCode 用独立 Git 对象库；本项目用 SQLite 表，
// 与既有「备份/导入导出」体系同源，不引入 Git 依赖。
//
// 前像（pre-image）模型：每次写改工具在**同一 mutation queue 临界区**内记录「改动前的内容」。
// 同一 turn 内同一路径只记第一次（首次前像才是回滚目标）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// maxSnapshotBytes 单个文件快照上限（对齐 OpenCode 的 2 MiB 上限）。
	maxSnapshotBytes = 2 << 20
	// snapshotIgnoreDirs 捕获与回滚都跳过的目录。
	snapshotIgnoreDirs = ".git,node_modules,dist,build,.next,.nuxt,.cache,vendor,target,__pycache__,.venv"
)

// snapshotIgnored 判断路径是否落在忽略目录内。
func snapshotIgnored(path string) bool {
	slash := filepath.ToSlash(path)
	for _, d := range strings.Split(snapshotIgnoreDirs, ",") {
		if d == "" {
			continue
		}
		if strings.Contains(slash, "/"+d+"/") || strings.HasSuffix(slash, "/"+d) {
			return true
		}
	}
	return false
}

// SnapshotRecorder 一次运行（turn）期间的文件前像记录器。
// 首次捕获时才真正落库（无文件改动的 turn 不产生空快照行）。
type SnapshotRecorder struct {
	store     *SessionStore
	sessionID string
	root      string // 工作区根：回滚时用于 containment 复验
	turn      int    // assistant 消息序号（0-based），undo 边界定位

	mu       sync.Mutex
	snapID   int64
	created  bool
	disabled bool
}

// NewSnapshotRecorder 创建记录器（惰性建快照行）。
func NewSnapshotRecorder(store *SessionStore, sessionID, root string, turn int) *SnapshotRecorder {
	return &SnapshotRecorder{store: store, sessionID: sessionID, root: root, turn: turn}
}

// ensureSnapshotLocked 惰性创建快照行（调用方持锁）。
func (r *SnapshotRecorder) ensureSnapshotLocked() (int64, error) {
	if r.created {
		return r.snapID, nil
	}
	res, err := r.store.db.Exec(
		`INSERT INTO snapshots (session_id, turn, root, created_at) VALUES (?, ?, ?, ?)`,
		r.sessionID, r.turn, r.root, time.Now().UnixMilli(),
	)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	r.snapID = id
	r.created = true
	return id, nil
}

// Capture 记录某路径的改动前状态。
// existed=false 表示「改动前不存在」（回滚时应删除该文件）。
func (r *SnapshotRecorder) Capture(path string, existed bool, content []byte, mode os.FileMode) error {
	if r == nil || r.disabled {
		return nil
	}
	if snapshotIgnored(path) {
		return nil
	}
	if len(content) > maxSnapshotBytes {
		// 过大：跳过捕获（回滚时该文件不会被触碰）——审计 C8：记录到会话级
		// 内存注册表，由 undo 预览显式告知用户「该文件不在回滚范围内」。
		// 进程生命周期 = 「本轮快照」的生命周期：重启后快照行仍在、但跳过
		// 记录消失——此时该文件本就不属于任何可回滚集合，预览不列它是对的。
		r.store.recordSkippedOverlimit(r.sessionID, filepath.Clean(path))
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id, err := r.ensureSnapshotLocked()
	if err != nil {
		return err
	}
	var blob any
	if existed {
		blob = content
	}
	_, err = r.store.db.Exec(
		`INSERT OR IGNORE INTO snapshot_files (snapshot_id, path, content, existed, mode)
		 VALUES (?, ?, ?, ?, ?)`,
		id, filepath.Clean(path), blob, boolToInt(existed), int64(mode.Perm()),
	)
	return err
}

// Disable 关闭记录。
func (r *SnapshotRecorder) Disable() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.disabled = true
	r.mu.Unlock()
}

// ─────────────── 回滚 ───────────────

// UndoFile 回滚预览中的单个文件。
type UndoFile struct {
	Path   string `json:"path"`
	Action string `json:"action"` // restore | delete
	Bytes  int    `json:"bytes"`
}

// UndoPreview 回滚前的预览（供 UI 弹确认框）。
type UndoPreview struct {
	Files             []UndoFile `json:"files"`
	RemovedMessages   int        `json:"removedMessages"`
	RemovedAssistants int        `json:"removedAssistants"`
	// SkippedOverlimit 因超过单文件快照上限（2MiB）而**不在回滚范围内**的
	// 文件（审计 C8，2026-11-17）：修复前这些文件无声缺席——用户以为回滚
	// 覆盖了全部改动，实际大文件保持现状。显式列出让「回滚范围」可预期。
	SkippedOverlimit []string `json:"skippedOverlimit,omitempty"`
}

// UndoResult 回滚结果。
type UndoResult struct {
	RestoredFiles   []string `json:"restoredFiles"`
	DeletedFiles    []string `json:"deletedFiles"`
	RemovedMessages int      `json:"removedMessages"`
	Failed          []string `json:"failed"`
	Warning         string   `json:"warning"`
}

// RedoResult /redo 的结果。
type RedoResult struct {
	RestoredFiles   []string `json:"restoredFiles"`
	RevivedMessages int      `json:"revivedMessages"`
	Failed          []string `json:"failed"`
}

const undoWarning = "只回滚工具改动的文件内容；shell 命令对外部服务/进程/数据库/网络的副作用不会撤销。"

// planUndo 计算「保留前 keep 条消息」时需要回滚的快照。
//
// 边界定义（对齐 OpenCode）：只回滚**被丢弃的 assistant 轮次**归因到的路径。
// 做法：取消息下标 >= keep 的 assistant 消息中最小的 turn 序号，回滚 turn >= 该值的快照。
func (s *SessionStore) planUndo(sessionID string, keep int) (*UndoPreview, []int64, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, nil, err
	}
	branch := activeBranch(entries, leaf)
	visible := visibleMessages(branch)
	if keep < 0 {
		keep = 0
	}
	preview := &UndoPreview{}
	if keep < len(visible) {
		preview.RemovedMessages = len(visible) - keep
	}

	assistantSeen := 0
	minTurn := -1
	for i, e := range visible {
		if e.Role != "assistant" {
			continue
		}
		if i >= keep && (minTurn < 0 || assistantSeen < minTurn) {
			minTurn = assistantSeen
		}
		assistantSeen++
	}
	if minTurn < 0 {
		// 没有被丢弃的 assistant 轮次 → 不还原任何文件
		return preview, nil, nil
	}
	preview.RemovedAssistants = assistantSeen - minTurn

	rows, err := s.db.Query(`SELECT id FROM snapshots WHERE session_id=? AND turn >= ? ORDER BY id`, sessionID, minTurn)
	if err != nil {
		return nil, nil, err
	}
	var snapIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, err
		}
		snapIDs = append(snapIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	// 每个路径取**最早**的快照（首次前像才是回滚目标）
	seen := map[string]bool{}
	for _, id := range snapIDs {
		frows, err := s.db.Query(
			`SELECT path, existed, COALESCE(length(content),0) FROM snapshot_files WHERE snapshot_id=? ORDER BY path`, id)
		if err != nil {
			return nil, nil, err
		}
		for frows.Next() {
			var path string
			var existed, size int
			if err := frows.Scan(&path, &existed, &size); err != nil {
				frows.Close()
				return nil, nil, err
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			action := "restore"
			if existed == 0 {
				action = "delete"
			}
			preview.Files = append(preview.Files, UndoFile{Path: path, Action: action, Bytes: size})
		}
		frows.Close()
		if err := frows.Err(); err != nil {
			return nil, nil, err
		}
	}
	// 审计 C8：合并「因超限被跳过捕获」的文件——它们写改过但不在回滚范围内。
	// （进程内存态：本轮运行期间由 SnapshotRecorder 记录。）
	preview.SkippedOverlimit = s.skippedOverlimitFor(sessionID)
	return preview, snapIDs, nil
}

// redoFile 一次回滚所记录的文件前像（= 回滚前当前内容）。
// saveRedo 以 JSON 序列化后存入 redos 表；undoTimeline 反序列化用于时间线展示。
//
// Content 保留**原始字节**（JSON 中 base64 编码）——审计 B3（2026-11-16）：
// 修复前用 string，非 UTF-8 文件（GBK/Latin-1/半二进制）经 json.Marshal 被把
// 非法字节替换为 U+FFFD，redo 恢复即永久 Mojibake——同一功能 undo 路径走
// BLOB 无损、redo 路径有损的口径分裂。旧记录（string 形态）在新版反序列化
// 会失败：redo 记录是瞬态的（每次 undo 重建、redo 消费），升级边界的旧记录
// 按错误降级处理，可接受。
type redoFile struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	Content []byte `json:"content"`
	Mode    uint32 `json:"mode,omitempty"`
}

// fileState 回滚所需的单个文件前像。
type fileState struct {
	path    string
	existed bool
	content []byte
	mode    os.FileMode
	root    string
}

// loadUndoStates 读取每个路径**最早**的前像。
func (s *SessionStore) loadUndoStates(snapIDs []int64) (map[string]fileState, error) {
	states := map[string]fileState{}
	for _, id := range snapIDs {
		var root string
		if err := s.db.QueryRow(`SELECT COALESCE(root,'') FROM snapshots WHERE id=?`, id).Scan(&root); err != nil {
			return nil, err
		}
		rows, err := s.db.Query(
			`SELECT path, existed, content, COALESCE(mode,0) FROM snapshot_files WHERE snapshot_id=? ORDER BY path`, id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var path string
			var existed, mode int
			var content []byte
			if err := rows.Scan(&path, &existed, &content, &mode); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := states[path]; ok {
				continue
			}
			states[path] = fileState{path: path, existed: existed == 1, content: content, mode: os.FileMode(mode), root: root}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return states, nil
}

// omittedMessage 被省略的消息（redo 时用于复活）。
type omittedMessage struct {
	UID     string `json:"uid"`
	Content string `json:"content"`
	Role    string `json:"role"`
}

// messagesBeyond 返回投影视图里索引 >= keep 的消息（uid + 有效内容）。
func (s *SessionStore) messagesBeyond(sessionID string, keep int) ([]omittedMessage, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, err
	}
	branch := activeBranch(entries, leaf)
	edits := effectiveEdits(branch)
	visible := visibleMessages(branch)
	if keep >= len(visible) {
		return nil, nil
	}
	out := make([]omittedMessage, 0, len(visible)-keep)
	for _, e := range visible[keep:] {
		c := e.Content
		if st, ok := edits[e.UID]; ok && st.replaced {
			c = st.content
		}
		out = append(out, omittedMessage{UID: e.UID, Content: c, Role: e.Role})
	}
	return out, nil
}

// undoPreviewTo 返回回滚预览。
func (s *SessionStore) undoPreviewTo(sessionID string, keep int) (UndoPreview, error) {
	p, _, err := s.planUndo(sessionID, keep)
	if err != nil {
		return UndoPreview{}, err
	}
	if p == nil {
		return UndoPreview{}, nil
	}
	return *p, nil
}

// undoTo 回滚到「保留前 keep 条消息」：
//  1. 还原 / 删除被丢弃轮次触碰过的文件（每路径用最早前像）
//  2. 追加 context_edit 把 keep 之后的消息从上下文省略（原文保留）
//  3. 记录 redo（文件当前内容 + 被省略消息）供 redoLastUndo 使用
func (s *SessionStore) undoTo(sessionID string, keep int) (UndoResult, error) {
	result := UndoResult{Warning: undoWarning}
	preview, snapIDs, err := s.planUndo(sessionID, keep)
	if err != nil {
		return result, err
	}
	if preview == nil {
		return result, nil
	}
	states, err := s.loadUndoStates(snapIDs)
	if err != nil {
		return result, err
	}

	// 还原文件；写入前记录 redo 前像（= 当前内容）
	redoFiles := make([]redoFile, 0, len(states))
	for _, st := range states {
		if st.root != "" && !pathWithin(st.root, st.path) {
			result.Failed = append(result.Failed, st.path+"（超出工作区，已拒绝）")
			continue
		}
		if cur, cerr := os.ReadFile(st.path); cerr == nil {
			redoFiles = append(redoFiles, redoFile{Path: st.path, Existed: true, Content: cur, Mode: uint32(fileModeOf(st.path))})
		} else {
			redoFiles = append(redoFiles, redoFile{Path: st.path, Existed: false})
		}
		if err := restoreFile(st.path, st.existed, st.content, st.mode); err != nil {
			result.Failed = append(result.Failed, st.path)
			continue
		}
		if st.existed {
			result.RestoredFiles = append(result.RestoredFiles, st.path)
		} else {
			result.DeletedFiles = append(result.DeletedFiles, st.path)
		}
	}

	omitted, err := s.messagesBeyond(sessionID, keep)
	if err != nil {
		return result, err
	}
	result.RemovedMessages = len(omitted)
	if err := s.saveRedo(sessionID, redoFiles, omitted); err != nil {
		return result, err
	}

	// 对话回滚：复用 P0-1 的 append-only 省略
	if err := s.TrimMessages(sessionID, keep); err != nil {
		return result, err
	}

	// 消费已回滚的快照，避免二次 undo 重复还原同一批
	for _, id := range snapIDs {
		if _, err := s.db.Exec(`DELETE FROM snapshots WHERE id=?`, id); err != nil {
			return result, err
		}
	}
	return result, nil
}

// saveRedo 记录一次可撤销的回滚。files 为任意可 JSON 序列化的文件前像列表。
func (s *SessionStore) saveRedo(sessionID string, files any, msgs []omittedMessage) error {
	filesJSON, err := json.Marshal(files)
	if err != nil {
		return err
	}
	msgsJSON, err := json.Marshal(msgs)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO redos (session_id, files_json, messages_json, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, string(filesJSON), string(msgsJSON), time.Now().UnixMilli(),
	)
	return err
}

// redoLastUndo 撤销最近一次 undoTo：还原文件到回滚前状态，并复活被省略的消息。
// 无可 redo 记录时返回空结果（不是错误）。
//
// 快照重建（2026-11-11）：undoTo 会消费（删除）快照行，否则二次 undo 会重复还原。
// 但如果 redo 不重建任何东西，undo→redo→再 undo 时文件就**不会**再被还原
// （planUndo 找不到快照行，只回消息）——undo/redo 不再是可重复的逆操作对。
// 因此 redo 在恢复文件后，把这些文件的「redo 前状态」（即 undo 后、redo 前的内容）
// 作为新快照行落库，turn 取被复活消息所在轮次 —— 使 redo 的效果再次可回滚，
// 时间线也能显示这个节点。
func (s *SessionStore) redoLastUndo(sessionID string) (RedoResult, error) {
	var result RedoResult
	var id int64
	var filesJSON, msgsJSON string
	err := s.db.QueryRow(
		`SELECT id, files_json, messages_json FROM redos WHERE session_id=? ORDER BY id DESC LIMIT 1`, sessionID,
	).Scan(&id, &filesJSON, &msgsJSON)
	if err == sql.ErrNoRows {
		return result, nil
	}
	if err != nil {
		return result, err
	}

	var files []struct {
		Path    string `json:"path"`
		Existed bool   `json:"existed"`
		Content []byte `json:"content"`
		Mode    uint32 `json:"mode"`
	}
	if err := json.Unmarshal([]byte(filesJSON), &files); err != nil {
		return result, err
	}
	// redo 前像：恢复文件**之前**先记下当前内容（= undo 后状态），
	// 这就是「再 undo」应该还原到的目标。
	type preImage struct {
		path    string
		existed bool
		content []byte
		mode    os.FileMode
	}
	preImages := make([]preImage, 0, len(files))
	for _, f := range files {
		if f.Path == "" {
			continue
		}
		var pi preImage
		pi.path = f.Path
		if cur, cerr := os.ReadFile(f.Path); cerr == nil {
			pi.existed = true
			pi.content = cur
			pi.mode = fileModeOf(f.Path)
		}
		preImages = append(preImages, pi)
		// 权限用 redo 记录里保存的原始权限位；旧记录缺 mode 时回退 0644
		mode := os.FileMode(f.Mode)
		if mode == 0 {
			mode = 0o644
		}
		if err := restoreFile(f.Path, f.Existed, f.Content, mode); err != nil {
			result.Failed = append(result.Failed, f.Path)
			continue
		}
		result.RestoredFiles = append(result.RestoredFiles, f.Path)
	}

	var msgs []omittedMessage
	if err := json.Unmarshal([]byte(msgsJSON), &msgs); err != nil {
		return result, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	for _, m := range msgs {
		c := m.Content
		if err := appendContextEdit(tx, sessionID, m.UID, &c); err != nil {
			continue // 目标已被裁剪 → 跳过而不是整次失败
		}
		result.RevivedMessages++
	}
	if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", time.Now().UnixMilli(), sessionID); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}

	// 快照重建：把 redo 恢复的文件以「redo 前像」记回 snapshots。
	// turn 取「被复活的 assistant 轮次」的序号：undo 消费的是 turn >= minTurn 的快照，
	// redo 复活的消息正是那些轮次。turn 口径与 chat.go 一致（第 N 轮 assistant 的 turn=N）。
	// 第一个被复活的 assistant 的 turn = 复活后视图中的 assistant 总数 − 复活的 assistant 数。
	if len(preImages) > 0 {
		turn := 0
		revivedAssistants := 0
		for _, m := range msgs {
			if m.Role == "assistant" {
				revivedAssistants++
			}
		}
		if view, verr := s.contextView(sessionID); verr == nil {
			totalAssistants := 0
			for _, e := range view.Entries {
				if e.Role == "assistant" {
					totalAssistants++
				}
			}
			if first := totalAssistants - revivedAssistants; first >= 0 {
				turn = first
			}
		}
		rec := NewSnapshotRecorder(s, sessionID, "", turn)
		for _, pi := range preImages {
			mode := pi.mode
			if mode == 0 {
				mode = 0o644
			}
			_ = rec.Capture(pi.path, pi.existed, pi.content, mode)
		}
	}

	if _, err := s.db.Exec(`DELETE FROM redos WHERE id=?`, id); err != nil {
		return result, err
	}
	return result, nil
}

// hasUndo 是否存在可回滚的快照。
func (s *SessionStore) hasUndo(sessionID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE session_id=?`, sessionID).Scan(&n)
	return n > 0, err
}

// hasRedo 是否存在可 redos 记录。
func (s *SessionStore) hasRedo(sessionID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM redos WHERE session_id=?`, sessionID).Scan(&n)
	return n > 0, err
}

// UndoTimelineNode 撤销栈时间线的一个检查点（ROADMAP P5-3）。
//
// 对齐 Context Paradigm 的「可逆效应」视角：每个节点都是 history 中的一次
// 状态变更，节点序列构成可回退的线性历史。两种节点：
//   - snapshot：一次 assistant 轮次引发的文件改动（正向效应，可回滚）
//   - redo    ：一次已被撤销的改动（逆操作的燃料，只读历史标记）
type UndoTimelineNode struct {
	Kind           string     `json:"kind"` // "snapshot" | "redo"
	Seq            int        `json:"seq"`  // 时间线序号（升序，从 1 开始）
	Turn           int        `json:"turn"` // snapshot：assistant 轮次序号；redo：-1
	Keep           int        `json:"keep"` // 回滚到此点需保留的消息数；-1=不可回滚
	CreatedAtMs    int64      `json:"createdAtMs"`
	Files          []UndoFile `json:"files"`
	FileCount      int        `json:"fileCount"`
	TotalBytes     int        `json:"totalBytes"`
	MessageSnippet string     `json:"messageSnippet"` // 该轮 assistant 回复摘要
	Title          string     `json:"title"`          // 该轮用户提问摘要
	Rollbackable   bool       `json:"rollbackable"`   // 是否可一键回滚到此点
	ReviveMessages int        `json:"reviveMessages"` // 仅 redo：被复活的消息数
}

// undoTimelineLimits 时间线节点载荷上限，避免超长会话把快照内容全部拉到前端。
const (
	undoTimelineMaxNodes     = 500
	undoTimelineMaxFiles     = 64
	undoTimelineSnippetRunes = 240
	undoTimelineTitleRunes   = 120
)

// undoTimeline 构建会话的撤销栈时间线（ROADMAP P5-3）。
//
// 语义边界与 planUndo 完全一致：snapshot 节点沿用「首次前像胜出」的路径集，
// redo 节点来自 redos 表。两者按 created_at 合并排序，构成可回退的历史轴。
func (s *SessionStore) undoTimeline(sessionID string) ([]UndoTimelineNode, error) {
	entries, err := s.loadEntries(sessionID)
	if err != nil {
		return nil, err
	}
	leaf, err := activeLeafUID(s.db, sessionID)
	if err != nil {
		return nil, err
	}
	branch := activeBranch(entries, leaf)
	visible := visibleMessages(branch)

	// assistant 轮次 → 其在可见消息中的下标（= 回滚到此点需保留的 keep）。
	assistantIndex := make(map[int]int)
	assistantContent := make(map[int]string)
	prevUser := make(map[int]string)
	seen := 0
	curUser := ""
	for i, e := range visible {
		switch e.Role {
		case "assistant":
			assistantIndex[seen] = i
			assistantContent[seen] = e.Content
			prevUser[i] = curUser
			seen++
		case "user":
			if t := strings.TrimSpace(e.Content); t != "" {
				curUser = t
			}
		}
	}

	var nodes []UndoTimelineNode

	// ── snapshot 节点（正向改动，可回滚）──
	snapRows, err := s.db.Query(
		`SELECT id, turn, created_at FROM snapshots WHERE session_id=? ORDER BY created_at ASC, id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	for snapRows.Next() {
		var id int64
		var turn int
		var createdAt int64
		if err := snapRows.Scan(&id, &turn, &createdAt); err != nil {
			snapRows.Close()
			return nil, err
		}
		files, total, err := s.snapshotFileList(id)
		if err != nil {
			snapRows.Close()
			return nil, err
		}
		fileCount := len(files)
		if fileCount > undoTimelineMaxFiles {
			files = files[:undoTimelineMaxFiles]
		}
		keep, hasAssistant := assistantIndex[turn]
		if !hasAssistant {
			keep = -1
		}
		nodes = append(nodes, UndoTimelineNode{
			Kind:           "snapshot",
			Turn:           turn,
			Keep:           keep,
			CreatedAtMs:    createdAt,
			Files:          files,
			FileCount:      fileCount,
			TotalBytes:     total,
			MessageSnippet: truncateRunes(assistantContent[turn], undoTimelineSnippetRunes),
			Title:          truncateRunes(prevUser[keep], undoTimelineTitleRunes),
			Rollbackable:   keep >= 0 && len(files) > 0,
		})
	}
	if err := snapRows.Err(); err != nil {
		snapRows.Close()
		return nil, err
	}
	snapRows.Close()

	// ── redo 节点（已撤销的改动，只读历史标记）──
	redoRows, err := s.db.Query(
		`SELECT files_json, messages_json, created_at FROM redos WHERE session_id=? ORDER BY created_at ASC, id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	for redoRows.Next() {
		var filesJSON, msgsJSON string
		var createdAt int64
		if err := redoRows.Scan(&filesJSON, &msgsJSON, &createdAt); err != nil {
			redoRows.Close()
			return nil, err
		}
		var redoFiles []redoFile
		if err := json.Unmarshal([]byte(filesJSON), &redoFiles); err != nil {
			redoFiles = nil
		}
		var revMsgs []omittedMessage
		if err := json.Unmarshal([]byte(msgsJSON), &revMsgs); err != nil {
			revMsgs = nil
		}
		files := make([]UndoFile, 0, len(redoFiles))
		var total int
		for _, rf := range redoFiles {
			files = append(files, UndoFile{
				Path:   rf.Path,
				Action: undoAction(rf.Existed),
				Bytes:  len(rf.Content),
			})
			total += len(rf.Content)
		}
		nodes = append(nodes, UndoTimelineNode{
			Kind:           "redo",
			Turn:           -1,
			Keep:           -1,
			CreatedAtMs:    createdAt,
			Files:          files,
			FileCount:      len(files),
			TotalBytes:     total,
			ReviveMessages: len(revMsgs),
		})
	}
	if err := redoRows.Err(); err != nil {
		redoRows.Close()
		return nil, err
	}
	redoRows.Close()

	// ── 合并排序：snapshot 与 redo 按时间升序；同刻 snapshot 在前 ──
	kindRank := func(k string) int {
		if k == "snapshot" {
			return 0
		}
		return 1
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].CreatedAtMs != nodes[j].CreatedAtMs {
			return nodes[i].CreatedAtMs < nodes[j].CreatedAtMs
		}
		return kindRank(nodes[i].Kind) < kindRank(nodes[j].Kind)
	})
	if len(nodes) > undoTimelineMaxNodes {
		nodes = nodes[len(nodes)-undoTimelineMaxNodes:]
	}
	for i := range nodes {
		nodes[i].Seq = i + 1
	}
	return nodes, nil
}

// snapshotFileList 读取某个快照记录的文件前像（含字节总数）。
func (s *SessionStore) snapshotFileList(snapID int64) ([]UndoFile, int, error) {
	rows, err := s.db.Query(
		`SELECT path, existed, COALESCE(length(content),0) FROM snapshot_files WHERE snapshot_id=? ORDER BY path`, snapID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var files []UndoFile
	var total int
	for rows.Next() {
		var path string
		var existed, size int
		if err := rows.Scan(&path, &existed, &size); err != nil {
			return nil, 0, err
		}
		action := "restore"
		if existed == 0 {
			action = "delete"
		}
		files = append(files, UndoFile{Path: path, Action: action, Bytes: size})
		total += size
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return files, total, nil
}

// undoAction 由 existed 映射回滚动作。
func undoAction(existed bool) string {
	if existed {
		return "restore"
	}
	return "delete"
}

// truncateRunes 按 rune 截断（中文按字符而非字节），超出部分以 … 结尾。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return string(r[:n-1]) + "…"
}

// ─────────────── Wails 绑定（唯一公开入口）───────────────

// SnapshotStatus 前端用来决定是否显示「撤销」入口。
type SnapshotStatus struct {
	CanUndo bool `json:"canUndo"`
	CanRedo bool `json:"canRedo"`
}

// UndoStatus 查询当前会话是否可撤销/重做。
func (c *ChatService) UndoStatus(sessionID string) (SnapshotStatus, error) {
	st, err := c.sessionStore()
	if err != nil {
		return SnapshotStatus{}, err
	}
	u, err := st.hasUndo(sessionID)
	if err != nil {
		return SnapshotStatus{}, err
	}
	r, err := st.hasRedo(sessionID)
	if err != nil {
		return SnapshotStatus{}, err
	}
	return SnapshotStatus{CanUndo: u, CanRedo: r}, nil
}

// UndoTimeline 返回会话的撤销栈时间线（ROADMAP P5-3）。
// snapshot 节点可一键回滚（keep 已解析），redo 节点为只读历史标记。
func (c *ChatService) UndoTimeline(sessionID string) ([]UndoTimelineNode, error) {
	st, err := c.sessionStore()
	if err != nil {
		return nil, err
	}
	return st.undoTimeline(sessionID)
}

// UndoPreview 返回「回滚到 keep 条消息」的文件与消息预览。
func (c *ChatService) UndoPreview(sessionID string, keep int) (UndoPreview, error) {
	st, err := c.sessionStore()
	if err != nil {
		return UndoPreview{}, err
	}
	return st.undoPreviewTo(sessionID, keep)
}

// UndoTo 回滚到 keep 条消息（文件 + 对话）。
// 该会话生成中拒绝执行（验收 ⑤）：此时写入与快照仍在进行，回滚会与工具竞争。
// P4：只检查**本会话**是否在运行——其它会话并行生成不影响本会话回滚。
// 审计 F1（2026-11-17）：检查与回滚经 WithSessionSuspended 原子化——修复前
// 检查与执行之间 streamChat 的 Begin 可插入（用户同时点「发送」与「回滚」），
// 回滚会与工具执行竞争；现在回滚全程持有会话互斥标记，Begin 双向拒绝。
func (c *ChatService) UndoTo(sessionID string, keep int) (UndoResult, error) {
	return c.UndoToIfRevision(sessionID, keep, nil, nil)
}

// UndoToIfRevision 带乐观并发 CAS 的回滚：在暂停会话运行的同一临界区内先核对
// expected_revision / expected_nonce 再执行 undoTo，避免「检查后到执行前」窗口被新消息插入。
func (c *ChatService) UndoToIfRevision(sessionID string, keep int, expectedRevision *int64, expectedNonce *string) (UndoResult, error) {
	st, err := c.sessionStore()
	if err != nil {
		return UndoResult{}, err
	}
	var result UndoResult
	err = c.runs.WithSessionSuspended(sessionID, func() error {
		if expectedRevision != nil || (expectedNonce != nil && *expectedNonce != "") {
			meta, cerr := st.GetSessionRevision(sessionID)
			if cerr != nil {
				return cerr
			}
			if cerr := checkSessionCAS(sessionID, meta.Revision, meta.Nonce, expectedRevision, expectedNonce); cerr != nil {
				return cerr
			}
		}
		var innerErr error
		result, innerErr = st.undoTo(sessionID, keep)
		return innerErr
	})
	return result, err
}

// RedoLastUndo 撤销最近一次回滚（文件 + 复活消息）。
// 与 UndoTo 同一临界区保护（审计 F1）。
func (c *ChatService) RedoLastUndo(sessionID string) (RedoResult, error) {
	st, err := c.sessionStore()
	if err != nil {
		return RedoResult{}, err
	}
	var result RedoResult
	err = c.runs.WithSessionSuspended(sessionID, func() error {
		var innerErr error
		result, innerErr = st.redoLastUndo(sessionID)
		return innerErr
	})
	return result, err
}

//   - existed=false：删除（不存在也算成功）
//   - existed=true：写回内容（自动建父目录，尽力保留权限）
//
// restoreFile 把文件还原到指定状态。
//   - existed=false：删除（不存在也算成功）
//   - existed=true：写回内容（自动建父目录，尽力保留权限）
func restoreFile(path string, existed bool, content []byte, mode os.FileMode) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("回滚路径必须是绝对路径: %s", path)
	}
	if existed {
		if dir := filepath.Dir(clean); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		perm := mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		return os.WriteFile(clean, content, perm)
	}
	if err := os.Remove(clean); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
