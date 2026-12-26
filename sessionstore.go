package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// Session 会话元信息（侧边栏列表项）。
// Session 会话元数据。
// ActiveLeafUID 仅在**导出**时填充（ListSessions 不查它）：
// 导出/导入保真需要它，否则导入后分支会话的活动叶子丢失、退回线性行为。
type Session struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Pinned      bool   `json:"pinned"`      // 是否置顶（侧边栏优先排序）
	WorkspaceID string `json:"workspaceId"` // 所属工作区 ID（参考 DSH 多工作区模型）
	Archived    bool   `json:"archived"`    // 是否归档（从默认列表隐藏，可在"归档"视图查看）
	CreatedAt   int64  `json:"createdAt"`   // Unix 毫秒，作为排序的稳定性次级键
	UpdatedAt   int64  `json:"updatedAt"`   // Unix 毫秒
	// ActiveLeafUID 活动叶子（P6 分支）。`json:"activeLeafUid,omitempty"`
	// 仅供导出/导入使用；运行时读取走 activeLeafUID()（含 NULL 回退语义）。
	ActiveLeafUID string `json:"activeLeafUid,omitempty"`
	// PlanMode 计划模式（A6）：开启时只调研规划、不执行改动，
	// 由 exit_plan_mode 工具提交计划供用户审阅。随会话持久化（重启恢复）。
	PlanMode bool `json:"planMode"`
	// ParentSessionID 父会话（B2a subagent）：空串 = 顶层会话。
	// 仅供导出/导入与 UI 展示；运行时状态在内存里。
	ParentSessionID string `json:"parentSessionId,omitempty"`
	// Revision / Nonce 乐观并发控制（schema v17）：每次元数据/消息/分支变更递增 revision
	// 并刷新 nonce。RPC 客户端在 rename_session / set_active_leaf / undo_to 时携带
	// expected_revision / expected_nonce 做 CAS，过期基线收到 SessionConflictError。
	Revision int64  `json:"revision"`
	Nonce    string `json:"nonce,omitempty"`
}

// Workspace 工作区：按磁盘目录组织的会话容器（参考 DSH workspace 模型）。
// 每个工作区绑定一个本地目录（path），可包含多个会话；会话可归档/置顶。
type Workspace struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Path         string `json:"path"` // 绑定的磁盘目录（可为空=未绑定）
	SessionCount int    `json:"sessionCount"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
}

// defaultWorkspaceID 默认工作区 ID：容纳迁移自旧版本的会话。
const defaultWorkspaceID = "ws-default"

// StoredMessage 持久化的单条消息。
type StoredMessage struct {
	// ID 来源条目的 messages.id（审计 F5，2026-11-17）：前端用它做 React key
	// 与虚拟滚动高度缓存的稳定键——此前每次 GetMessages 前端重新 genId()，
	// 打开同一会话也全部重挂载、高度缓存全失效。0 = 无对应条目（纯前端构造）。
	ID          int64               `json:"id,omitempty"`
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Reasoning   string              `json:"reasoning"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	// Diffs 本条消息生成期间工具造成的文件改动（P1-4）。
	// 随消息持久化，使 diff 评审在重启后仍可查看。
	Diffs []ToolDiff `json:"diffs,omitempty"`
	// Usage 本条消息的 token 计量（P0-4）。
	Usage *usageInfo `json:"usage,omitempty"`
}

// MessageAttachment 一条消息的附件（多模态输入，参考 DSH attachments 能力）。
// Type 为 "image"（image_url，Data 为 base64 data URI）或 "file"（文本文件内联）。
type MessageAttachment struct {
	Type string `json:"type"` // "image" | "file"
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data string `json:"data"` // image: data URI；file: 内联文本
}

// SessionStore 基于 SQLite 的会话持久化。
// 数据位于 %AppData%/deepseek-desktop/sessions/sessions.db：
//   - sessions 表  会话元信息（原先 index.json 承担的角色）
//   - messages 表  每个会话的消息记录（原先每个会话 <id>.json 承担的角色）
//
// 相较于纯 JSON 文件方案，SQLite 提供：
//  1. 事务（BEGIN/COMMIT）：AppendMessage 的“写消息+更新会表”在同一事务中，
//     保证原子性，不再出现索引—数据不一致（阶段 A 解决的问题，由数据库内核原生兜底）。
//  2. WAL 日志（_journal_mode=WAL）：崩溃恢复、断电持久性（对应 ch06 WAL/ARIES 能力）。
//  3. B+ 树索引（主键 id + messages(session_id, id)）：避免全表扫描 index.json，
//     查询从 O(N) 降到 O(log N)（对应 ch04 查询处理器/索引）。
//  4. SQLite 内部页缓存与锁：替代自定义缓冲池与跨进程 fileLock（对应 ch02 缓冲池、ch07 锁）。
//
// 纯 Go 驱动（modernc.org/sqlite，无 CGO），可无缝跨平台交叉编译。
// 对外 API 与 JSON 版本完全一致，可平滑替换。
// AutoBackupConfig 自动备份配置（对应 ch07 备份/实用工具能力）。
type AutoBackupConfig struct {
	Enabled       bool `json:"enabled"`       // 是否启用自动备份
	IntervalHours int  `json:"intervalHours"` // 备份间隔（小时）
	MaxBackups    int  `json:"maxBackups"`    // 最大保留备份数量
}

// SessionStore 基于 SQLite 的会话持久化。
type SessionStore struct {
	db  *sql.DB
	dir string

	// backupMu 保护自动备份三字段与定时任务的启停。
	// 这些字段被 UI 线程（SetAutoBackupConfig）、后台 goroutine（runAutoBackup）、
	// Close() 并发读写；无锁会导致 double close panic 与数据竞争（见 ANALYSIS.md §1.3）。
	backupMu         sync.Mutex
	autoBackupTicker *time.Ticker
	autoBackupStop   chan struct{}
	autoBackupConfig AutoBackupConfig

	// skippedOverlimit 因超限被快照跳过的文件（按会话，审计 C8，2026-11-17）。
	// 进程内存态：undo 预览把「不会回滚的文件」显式告知用户；轮次 settle 后清空。
	skippedMu    sync.Mutex
	skippedFiles map[string]map[string]bool // sessionID → set(path)
}

// recordSkippedOverlimit 记录「因超限被快照跳过」的文件（SnapshotRecorder 调用）。
func (s *SessionStore) recordSkippedOverlimit(sessionID, path string) {
	if s == nil || sessionID == "" || path == "" {
		return
	}
	s.skippedMu.Lock()
	if s.skippedFiles == nil {
		s.skippedFiles = map[string]map[string]bool{}
	}
	if s.skippedFiles[sessionID] == nil {
		s.skippedFiles[sessionID] = map[string]bool{}
	}
	s.skippedFiles[sessionID][path] = true
	s.skippedMu.Unlock()
}

// skippedOverlimitFor 返回该会话全部被跳过的文件（快照序，预览稳定展示）。
func (s *SessionStore) skippedOverlimitFor(sessionID string) []string {
	if s == nil || sessionID == "" {
		return nil
	}
	s.skippedMu.Lock()
	defer s.skippedMu.Unlock()
	set := s.skippedFiles[sessionID]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// clearSkippedOverlimit 清空会话的跳过记录（轮次 settle 后调用：
// 新一轮的快照集合已重建，旧记录不再属于「当前可回滚范围」的语境）。
func (s *SessionStore) clearSkippedOverlimit(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.skippedMu.Lock()
	delete(s.skippedFiles, sessionID)
	s.skippedMu.Unlock()
}

// schema 创建表与索引。
const schema = `
CREATE TABLE IF NOT EXISTS sessions (
    id         TEXT PRIMARY KEY,
    title      TEXT NOT NULL DEFAULT '新对话',
    pinned     INTEGER NOT NULL DEFAULT 0,
    workspace_id TEXT,
    archived   INTEGER NOT NULL DEFAULT 0,
    -- 活动叶子（P6 / Pi /tree + /fork）：上下文与新消息都以它为基准。
    -- NULL = 未指定，回退到最后一条条目（历史会话的线性行为）。
    active_leaf_uid TEXT,
    -- 计划模式（A6 / GAP_PLAN）：开启时注入「只做调研与规划」的指引，
    -- 并由 exit_plan_mode 工具提交计划供用户审阅。
    plan_mode INTEGER NOT NULL DEFAULT 0,
    -- 父会话（B2a subagent）：NULL = 顶层会话；非空 = 由父会话派生的子代理。
    -- 子代理仍是**完整会话**（复用树/压缩/undo/权限全部基础设施），
    -- 只是多一条父子关系用于 UI 展示与结果回收。
    parent_session_id TEXT,
    -- 乐观并发版本（v17）：由触发器自动维护，外部条件写同时核对。
    revision   INTEGER NOT NULL DEFAULT 1,
    nonce      TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS workspaces (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    path       TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    -- 树字段（schema v5，ROADMAP P0-1）：
    --   uid         条目唯一标识（供 parent_id / target_id 引用）
    --   parent_id   父条目 uid；NULL = 根
    --   entry_type  message | context_edit | compaction | branch_summary
    --   target_id   仅 context_edit：被改写的消息 uid
    --   replacement 仅 context_edit：NULL = 从上下文省略，非 NULL = 替换内容
    uid        TEXT,
    parent_id  TEXT,
    entry_type TEXT NOT NULL DEFAULT 'message',
    target_id  TEXT,
    replacement TEXT,
    -- 压缩条目专用（schema v6，P0-2）：
    --   first_kept_uid 第一个被保留的条目 uid（其之前的消息被摘要替代）
    --   tokens_before  压缩前的估算 token 数（用于 UI 与审计）
    first_kept_uid TEXT,
    tokens_before  INTEGER,
    role       TEXT NOT NULL,
    content    TEXT NOT NULL,
    reasoning  TEXT,
    attachments TEXT,
    -- 本次 assistant 消息期间工具造成的文件改动（JSON，schema v7 / P1-4）
    diffs_json TEXT,
    -- 本条消息消耗的 token 计量（JSON，schema v9 / P0-4）
    usage_json TEXT,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id);
-- 注意：uid / target_id 的索引不能在 schema 常量里创建。
-- 旧库升级时 messages 表已存在（CREATE TABLE IF NOT EXISTS 是 no-op），
-- 此时该表还没有 uid 列，建索引会报 "no such column: uid"。
-- 因此这两个索引由 ensureEntryIndexes() 在「schema + 迁移」之后统一创建。
-- 跨会话全文搜索（FTS5）：对消息正文建立倒排索引，支持关键词检索与相关性打分（bm25）。
-- tokenize='trigram' 支持中英文子串匹配（对中文有效，unicode61 会把连续中文当单个 token），
-- 查询需 >= 3 字符才能走索引；更短查询由应用层 LIKE 回退（见 SearchMessages）。
-- 由应用层在事务中显式同步（AppendMessage/DeleteMessage/TrimMessages/DeleteSession），
-- 避免触发器在某些 SQLite 发行版中的兼容性问题（对应 ch04 查询处理器/索引、ch12 搜索能力）。
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, session_id, role, tokenize='trigram');
-- Schema 版本管理表，记录当前数据库架构版本，支持未来结构平滑升级（对应 ch07 共享组件/目录管理）。
CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY);
-- 应用配置表，存储自动备份等持久化配置，支持应用重启后保留用户设置（对应 ch07 共享组件/目录管理）。
CREATE TABLE IF NOT EXISTS app_config (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
-- 文件快照（schema v8 / P2-2）：每次运行（turn）记录被写改文件的**前像**，
-- 供 /undo 还原。/redo 记录存放在 redos 表。
CREATE TABLE IF NOT EXISTS snapshots (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    turn       INTEGER NOT NULL DEFAULT 0,   -- assistant 消息序号（0-based），undo 边界定位
    root       TEXT NOT NULL DEFAULT '',     -- 捕获时的工作区根，还原时做 containment 复验
    created_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_snapshots_session ON snapshots(session_id, turn);
CREATE TABLE IF NOT EXISTS snapshot_files (
    snapshot_id INTEGER NOT NULL,
    path        TEXT NOT NULL,
    content     BLOB,                        -- NULL 表示改动前不存在
    existed     INTEGER NOT NULL DEFAULT 1,
    mode        INTEGER,
    PRIMARY KEY (snapshot_id, path),
    FOREIGN KEY (snapshot_id) REFERENCES snapshots(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS redos (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id    TEXT NOT NULL,
    files_json    TEXT NOT NULL,             -- 回滚前的文件内容（用于 redo 还原）
    messages_json TEXT NOT NULL,             -- 被省略消息的 uid/内容（用于 redo 复活）
    created_at    INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_redos_session ON redos(session_id, id);
-- 待办清单（schema v11 / GAP_PLAN A5）：模型用 todo 工具维护的任务清单。
-- **独立表而非消息条目**：清单不进消息树（不参与分支/投影）、不计入 token 估算，
-- 且随会话持久化（重启可见）。语义是「每会话一份、整体覆盖」（last-write-wins），
-- 与 DSH todo/write 一致；模型调用时给出完整列表。
CREATE TABLE IF NOT EXISTS todos (
    session_id TEXT PRIMARY KEY,
    items_json TEXT NOT NULL DEFAULT '[]',   -- JSON 数组：[{text, status}]
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS scheduled_jobs (
    id              TEXT PRIMARY KEY,
    owner_session_id TEXT NOT NULL,
    name            TEXT NOT NULL DEFAULT '',
    prompt          TEXT NOT NULL,
    kind            TEXT NOT NULL,
    hour            INTEGER,
    minute          INTEGER,
    interval_minutes INTEGER,
    run_at_ms       INTEGER,
    last_run_ms     INTEGER NOT NULL DEFAULT 0,
    next_run_ms     INTEGER NOT NULL,
    enabled         INTEGER NOT NULL DEFAULT 1,
    run_count       INTEGER NOT NULL DEFAULT 0,
    max_runs        INTEGER,
    created_at      INTEGER NOT NULL
);
-- 定时任务（B4 / GAP_PLAN）：作业必须重启后仍生效（与 subagent/team 相反：
-- 定时任务的全部意义就是「人不在时也跑」）。kind: once | daily | interval。

-- 会话目标（D1 / DSH_ALIGNMENT_RC3，schema v16，对齐 DSH 的 dsh-goal 模块）：
-- 每会话最多一个当前目标（unfinished 必须先 edit/pause/block/clear 才能换新；
-- completed 可直接被替换）。compare-and-set 用 revision 拒绝过期视图；
-- phase: active | paused | blocked | complete。blocked 携带稳定策略码
-- （provider-limit | budget-exhausted | execution-error | input-needed 等小写 kebab）
-- + 自由文本解释。armed 是**进程本地**标志（续跑许可不持久）——DSH 同款语义。
CREATE TABLE IF NOT EXISTS session_goals (
    session_id    TEXT PRIMARY KEY,
    goal_id       TEXT NOT NULL,
    objective     TEXT NOT NULL,
    phase         TEXT NOT NULL DEFAULT 'active',
    blocked_code  TEXT,
    blocked_reason TEXT,
    revision      INTEGER NOT NULL DEFAULT 1,
    rounds_done   INTEGER NOT NULL DEFAULT 0,
    max_rounds    INTEGER NOT NULL DEFAULT 256,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

-- 交付物声明（D7 / DSH_ALIGNMENT_RC3，对齐 DSH tool-present）：
-- present 工具显式声明的最终交付文件（路径 + 描述，不复制内容）。
-- 每会话一份、整体覆盖（最后一次声明是当前交付集）；随会话删除级联。
CREATE TABLE IF NOT EXISTS session_deliverables (
    session_id    TEXT PRIMARY KEY,
    items_json    TEXT NOT NULL DEFAULT '[]',
    updated_at    INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

`

// sessionRevisionTriggersSQL 会话乐观并发版本触发器（v17）：
// 任何直连 SQL 或漏改路径只要改动会话元数据、消息增删，revision 必增、nonce 必刷新。
// 触发器内 UPDATE 显式递增 revision，因此 WHEN 条件 NEW.revision = OLD.revision 阻断自触发，
// 不依赖 PRAGMA recursive_triggers 的开关状态。
const sessionRevisionTriggersSQL = `
CREATE TRIGGER IF NOT EXISTS trg_sessions_insert_nonce
AFTER INSERT ON sessions
FOR EACH ROW
WHEN NEW.nonce = ''
BEGIN
    UPDATE sessions SET nonce = lower(hex(randomblob(16))) WHERE id = NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS trg_sessions_meta_revision
AFTER UPDATE ON sessions
FOR EACH ROW
WHEN NEW.revision = OLD.revision AND (
    NEW.title IS NOT OLD.title OR
    NEW.pinned IS NOT OLD.pinned OR
    NEW.workspace_id IS NOT OLD.workspace_id OR
    NEW.archived IS NOT OLD.archived OR
    NEW.active_leaf_uid IS NOT OLD.active_leaf_uid OR
    NEW.plan_mode IS NOT OLD.plan_mode OR
    NEW.parent_session_id IS NOT OLD.parent_session_id
)
BEGIN
    UPDATE sessions SET revision = OLD.revision + 1, nonce = lower(hex(randomblob(16))) WHERE id = NEW.id;
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_insert_session_revision
AFTER INSERT ON messages
FOR EACH ROW
BEGIN
    UPDATE sessions SET revision = revision + 1, nonce = lower(hex(randomblob(16))) WHERE id = NEW.session_id;
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_delete_session_revision
AFTER DELETE ON messages
FOR EACH ROW
BEGIN
    UPDATE sessions SET revision = revision + 1, nonce = lower(hex(randomblob(16))) WHERE id = OLD.session_id;
END;
`

// currentSchemaVersion 当前数据库架构版本。未来结构变更时递增，并在此处添加对应的迁移逻辑。
//   - v5（2026-11-09，ROADMAP P0-1）：messages 增加树字段 uid/parent_id/entry_type/target_id/replacement，
//     支持会话分支与 append-only 的 context_edit 上下文改写。
//   - v6（2026-11-09，ROADMAP P0-2）：messages 增加 first_kept_uid/tokens_before，支持上下文压缩条目。
//   - v7（2026-11-09，ROADMAP P1-4）：messages 增加 diffs_json，随 assistant 消息持久化工具改动 diff，
//     使「可 diff 评审」在重启后仍成立。
//   - v8（2026-11-09，ROADMAP P2-2）：新增 snapshots/snapshot_files/redos 表，支持文件快照与 /undo /redo。
//   - v9（2026-11-10，ROADMAP P0-4）：messages 增加 usage_json，随 assistant 消息持久化每请求 token 计量。
//   - v16（2026-11-17，D1 / DSH_ALIGNMENT_RC3）：新增 session_goals 表——每会话一个
//     持久目标（objective/phase/blocked_code/blocked_reason/revision/rounds_done/max_rounds），
//     对齐 DSH `dsh-goal`：跨 turn/resume/重启的记忆 + revision CAS + blocked 阶段。
//     armed（自动续跑许可）是进程本地标志，不持久。
//   - v17（乐观并发控制）：sessions 增加 revision（单调递增）与 nonce（每次变更随机刷新），
//     并建立 sessions 元数据与 messages 增删触发器自动维护版本；CAS 失败返回 SessionConflictError。
const currentSchemaVersion = 17

// ftsCreateSQL FTS5 全文搜索表（trigram 分词器，支持中英文子串搜索）。
// 迁移时用于重建 FTS 表（v1→v2：unicode61 → trigram）。
const ftsCreateSQL = `CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, session_id, role, tokenize='trigram');`

// configurePool 配置连接池上限（对应 ch02 进程池模型、ch05 缓冲池/存储管理）。
// SQLite 为单写者 WAL：并发读 + 串行写。限制并发连接数可避免高并发下的无界连接
// 创建（资源消耗与锁竞争）；嵌入库连接可长期复用，不设生命周期超时。
func configurePool(db *sql.DB) {
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0) // 0 = 不超时（嵌入库连接复用）
	db.SetConnMaxIdleTime(0) // 0 = 空闲连接不回收（嵌入库）
}

// sqliteDSN 返回「逐连接 PRAGMA 齐全」的 DSN（审计 A2，2026-11-13）。
// 所有 PRAGMA 必须经 DSN 的 `_pragma` 参数（驱动在每条连接建立时逐条执行，
// sqlite.go:474-493）而不是 db.Exec——后者只打在池中的一条连接上，其余连接
// 带驱动默认值运行（foreign_keys 曾因此静默失效）。新库与 reopen 共用，
// 保证两条打开路径的连接参数一致。journal_mode=WAL 是文件持久属性，
// 由调用方单独 db.Exec 保留启动期快速失败语义。
//
// cache_size=-16000（16MB/连接）：原 64MB 是「只有一条连接带 PRAGMA」时代的
// 设计值；改为逐连接生效后，每个打开的库 × 每条连接都会分配同额缓存
// （全量测试序列 ~40 个库的实测教训：64MB×N 造成 GB 级提交内存压力）。
// 桌面应用的库体量（10 万条消息 ≈ 50MB，见 PERFORMANCE.md）下 16MB 充裕，
// 且把最坏情况的提交内存压到有界。
func sqliteDSN(path string) string {
	return path + "?_busy_timeout=5000&_txlock=immediate" +
		"&_pragma=foreign_keys(1)&_pragma=cache_size(-16000)&_pragma=synchronous(1)" +
		"&_pragma=wal_autocheckpoint(1000)&_pragma=temp_store(2)"
}

// NewSessionStore 打开（或创建）SQLite 数据库并初始化架构。
// 若检测到旧版 JSON 文件（<id>.json）且数据库为空，会自动一次性迁移。
func NewSessionStore() (*SessionStore, error) {
	dir, err := appDir()
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录 %s（请检查该目录权限，或删除 %s 后重试）: %w", dir, filepath.Dir(dir), err)
	}
	dbPath := filepath.Join(dir, "sessions.db")
	// DSN 参数见 sqliteDSN 的说明（审计 A2：PRAGMA 逐连接生效）。
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 数据库失败: %w", err)
	}
	// 配置连接池上限（对应 ch02 进程池模型）：SQLite 为单写者 WAL，
	// 限制并发连接数可避免高并发下的无界连接创建与锁竞争。
	configurePool(db)
	// WAL 模式：崩溃恢复与并发读写（对应 ch06 WAL；对应 ch02 缓冲池/日志尾）。
	// journal_mode 是**文件持久属性**（设一次全局生效），单独 db.Exec 保留启动期
	// 快速失败语义（sql.Open 是惰性的，DSN 里的 pragma 错误要到首次取连接才浮现）。

	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 启动时执行数据库完整性快速检查（对应 ch06 恢复/一致性）。
	// quick_check 比 integrity_check 更快，足以发现大部分损坏（如索引损坏、页头损坏）。
	var integrity string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("数据库完整性检查失败: %w", err)
	}
	if integrity != "ok" {
		_ = db.Close()
		return nil, fmt.Errorf("数据库完整性检查未通过: %s", integrity)
	}
	s := &SessionStore{db: db, dir: dir}

	if err := s.migrateLegacyJSON(); err != nil {
		_ = s.Close()
		return nil, err
	}
	// 初始化或校验 schema 版本（对应 ch07 目录管理/架构演进）。
	if err := s.initSchemaVersion(); err != nil {
		_ = s.Close()
		return nil, err
	}
	// v17 触发器必须在 revision/nonce 列就位后创建（旧库在 migrateSchema 中补列）。
	if _, err := s.db.Exec(sessionRevisionTriggersSQL); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("创建会话乐观并发触发器失败: %w", err)
	}
	// 为历史条目补全树字段（幂等）。放在 initSchemaVersion 之后，
	// 以覆盖「旧版 JSON 迁移写入的行没有 uid」这条路径（见 sessiontree.go）。
	if err := backfillEntryTree(db); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("回填会话树字段失败: %w", err)
	}
	// 树字段索引必须在列存在之后创建（旧库升级路径）。
	if err := ensureEntryIndexes(db); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("创建会话树索引失败: %w", err)
	}
	// 确保默认工作区始终存在（参考 DSH defaultWorkspaceId；迁移/新库均保证至少一个工作区）。
	if err := s.ensureWorkspace(defaultWorkspaceID); err != nil {
		_ = s.Close()
		return nil, err
	}
	// 从数据库加载自动备份配置（对应 ch07 共享组件/目录管理）。
	// 若数据库中无配置，则使用默认值。
	if err := s.loadAutoBackupConfigFromDB(); err != nil {
		_ = s.Close()
		return nil, err
	}
	// 启动自动备份定时任务（对应 ch07 备份/实用工具能力）。
	s.startAutoBackup()
	return s, nil
}

// Close 关闭数据库连接并停止自动备份定时任务。应用退出时应调用（main.go 已 defer）。
func (s *SessionStore) Close() error {
	s.stopAutoBackup()
	return s.db.Close()
}

// normalizeBackupConfig 把非法配置钳制为安全值。
// IntervalHours<=0 会让 time.NewTicker(0) 直接 panic 整个应用；
// MaxBackups<=0 会让 cleanupOldBackups 从 backups[0] 开始删光或越界（见 ANALYSIS.md §2 A3）。
func normalizeBackupConfig(cfg AutoBackupConfig) AutoBackupConfig {
	if cfg.IntervalHours <= 0 {
		cfg.IntervalHours = 24
	}
	if cfg.IntervalHours > 24*30 {
		cfg.IntervalHours = 24 * 30
	}
	if cfg.MaxBackups <= 0 {
		cfg.MaxBackups = 10
	}
	if cfg.MaxBackups > 1000 {
		cfg.MaxBackups = 1000
	}
	return cfg
}

// startAutoBackup 启动自动备份定时任务（须持有 backupMu 或在构造期调用）。
// 定时任务在后台 goroutine 中运行，不会阻塞主流程。
func (s *SessionStore) startAutoBackupLocked() {
	if s.autoBackupTicker != nil {
		return // 已在运行，避免重复启 goroutine
	}
	cfg := normalizeBackupConfig(s.autoBackupConfig)
	if !cfg.Enabled {
		return
	}
	s.autoBackupConfig = cfg
	stop := make(chan struct{})
	ticker := time.NewTicker(time.Duration(cfg.IntervalHours) * time.Hour)
	s.autoBackupStop = stop
	s.autoBackupTicker = ticker

	// 局部变量捕获，避免 stopAutoBackup 置 nil 后 goroutine 访问已释放字段。
	go func() {
		for {
			select {
			case <-ticker.C:
				if err := s.runAutoBackup(); err != nil {
					log.Printf("自动备份失败（不影响主流程）: %v", err)
				}
			case <-stop:
				return
			}
		}
	}()
}

// stopAutoBackup 停止自动备份定时任务（持锁，幂等，防 double close）。
func (s *SessionStore) stopAutoBackup() {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	s.stopAutoBackupLocked()
}

// stopAutoBackupLocked 实际停止逻辑；调用方须持有 backupMu。
func (s *SessionStore) stopAutoBackupLocked() {
	if s.autoBackupStop != nil {
		close(s.autoBackupStop)
		s.autoBackupStop = nil
	}
	if s.autoBackupTicker != nil {
		s.autoBackupTicker.Stop()
		s.autoBackupTicker = nil
	}
}

// startAutoBackup 启动（供 reopen/构造期外部调用的加锁版本）。
func (s *SessionStore) startAutoBackup() {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	s.startAutoBackupLocked()
}

// runAutoBackup 执行一次自动备份，并清理过期备份。
func (s *SessionStore) runAutoBackup() error {
	backupDir := filepath.Join(s.dir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	destPath := filepath.Join(backupDir, fmt.Sprintf("sessions-auto-%d.db", time.Now().UnixMilli()))
	if err := s.backupDatabase(destPath); err != nil {
		return err
	}
	s.backupMu.Lock()
	keep := normalizeBackupConfig(s.autoBackupConfig).MaxBackups
	s.backupMu.Unlock()
	return s.cleanupOldBackups(keep)
}

// cleanupOldBackups 清理过期备份，仅保留最新的 keep 个备份文件。
func (s *SessionStore) cleanupOldBackups(keep int) error {
	if keep < 1 {
		return fmt.Errorf("保留备份数量必须 >= 1，实际 %d", keep)
	}
	backupDir := filepath.Join(s.dir, "backups")
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var backups []BackupInfo
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".db" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, BackupInfo{
			Path:    filepath.Join(backupDir, entry.Name()),
			Name:    entry.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	sort.SliceStable(backups, func(i, j int) bool {
		return backups[i].ModTime > backups[j].ModTime
	})
	for i := keep; i < len(backups); i++ {
		_ = os.Remove(backups[i].Path)
	}
	return nil
}

// ListSessions 返回会话列表（含归档），按非归档优先、置顶优先、更新时间倒序、创建时间倒序、ID 倒序。
// 排序由 SQLite ORDER BY 完成（B+ 索引），替代原先的内存 sortSessions。
func (s *SessionStore) ListSessions() ([]Session, error) {
	rows, err := s.db.Query(`
		SELECT id, title, pinned, workspace_id, archived, plan_mode, parent_session_id, created_at, updated_at, revision, nonce
		FROM sessions
		ORDER BY archived ASC, pinned DESC, updated_at DESC, created_at DESC, id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		ses, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, ses)
	}
	return sessions, rows.Err()
}

// ListSessionsByWorkspace 返回指定工作区的会话列表。
// includeArchived 为 false 时仅返回未归档会话（默认视图）；为 true 时包含归档会话。
func (s *SessionStore) ListSessionsByWorkspace(workspaceID string, includeArchived bool) ([]Session, error) {
	query := `
		SELECT id, title, pinned, workspace_id, archived, plan_mode, parent_session_id, created_at, updated_at, revision, nonce
		FROM sessions
		WHERE workspace_id=?
		ORDER BY archived ASC, pinned DESC, updated_at DESC, created_at DESC, id DESC
	`
	if !includeArchived {
		query = `
			SELECT id, title, pinned, workspace_id, archived, plan_mode, parent_session_id, created_at, updated_at, revision, nonce
			FROM sessions
			WHERE workspace_id=? AND archived=0
			ORDER BY pinned DESC, updated_at DESC, created_at DESC, id DESC
		`
	}
	rows, err := s.db.Query(query, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		ses, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, ses)
	}
	return sessions, rows.Err()
}

// scanSession 扫描一行会话（列顺序固定：id, title, pinned, workspace_id, archived, plan_mode, parent_session_id, created_at, updated_at, revision, nonce）。
func scanSession(rows *sql.Rows) (Session, error) {
	var ses Session
	var pinned, archived, planMode int
	var wsID, parentID sql.NullString
	if err := rows.Scan(&ses.ID, &ses.Title, &pinned, &wsID, &archived, &planMode, &parentID, &ses.CreatedAt, &ses.UpdatedAt, &ses.Revision, &ses.Nonce); err != nil {
		return ses, err
	}
	ses.Pinned = pinned == 1
	ses.Archived = archived == 1
	ses.PlanMode = planMode == 1
	if parentID.Valid {
		ses.ParentSessionID = parentID.String
	}
	if wsID.Valid {
		ses.WorkspaceID = wsID.String
	}
	return ses, nil
}

// CreateSession 新建会话（放入默认工作区），返回其 ID。
func (s *SessionStore) CreateSession() (string, error) {
	return s.CreateSessionInWorkspace(defaultWorkspaceID)
}

// CreateSessionInWorkspace 新建会话并放入指定工作区，返回其 ID。
func (s *SessionStore) CreateSessionInWorkspace(workspaceID string) (string, error) {
	if workspaceID == "" {
		workspaceID = defaultWorkspaceID
	}
	// 确保工作区存在（默认工作区兜底）
	if err := s.ensureWorkspace(workspaceID); err != nil {
		return "", err
	}
	id, err := genID()
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.Exec(
		"INSERT INTO sessions (id, title, pinned, workspace_id, archived, nonce, created_at, updated_at) VALUES (?, ?, 0, ?, 0, lower(hex(randomblob(16))), ?, ?)",
		id, "新对话", workspaceID, now, now,
	); err != nil {
		return "", err
	}
	// 刷新工作区更新时间
	_, _ = s.db.Exec("UPDATE workspaces SET updated_at=? WHERE id=?", now, workspaceID)
	return id, nil
}

// ensureWorkspace 确保工作区存在；不存在时创建默认工作区（若 id 为默认）或返回错误。
func (s *SessionStore) ensureWorkspace(workspaceID string) error {
	if workspaceID == defaultWorkspaceID {
		_, err := s.db.Exec(
			"INSERT OR IGNORE INTO workspaces (id, name, path, created_at, updated_at) VALUES (?, '默认工作区', '', ?, ?)",
			defaultWorkspaceID, time.Now().UnixMilli(), time.Now().UnixMilli(),
		)
		return err
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM workspaces WHERE id=?", workspaceID).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("工作区 %s 不存在", workspaceID)
	}
	return nil
}

// DeleteSession 删除会话及其所有消息（通过 FOREIGN KEY ON DELETE CASCADE 级联）。
// 先清理全文索引中该会话的所有行，再删除会话（消息会被级联删除）。
func (s *SessionStore) DeleteSession(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM messages_fts WHERE session_id=?", id); err != nil {
		return err
	}
	// B4：会话删除时连带删掉名下的定时任务（owner 没了，作业只会永远失败）。
	if _, err := tx.Exec("DELETE FROM scheduled_jobs WHERE owner_session_id=?", id); err != nil {
		return err
	}
	// I1：显式清理 goal 与 deliverables——新库有 FK 级联，但**已建的 v16 库**
	// 无法 ALTER 加约束（SQLite 限制）；显式 DELETE 保证两种库一致，不残留孤儿行。
	if _, err := tx.Exec("DELETE FROM session_goals WHERE session_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM session_deliverables WHERE session_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.maybeAutoVacuum()
}

// DeleteMessage 从会话的**上下文**中移除指定索引（0-based）的消息。
//
// P0-1 语义变更：不再物理删除，而是追加一条 `context_edit`（replacement=NULL）把该消息
// 从未来上下文与投影视图中省略。原始条目保留，因此：
//   - GetMessages（投影）看不到该消息（用户以为"已删除"）
//   - GetMessagesRaw 仍能读到（审计/将来 undo 可恢复）
//   - 该消息从 FTS 移除（搜索不再命中）
//
// 索引按**投影列表**解析（与 GetMessages 顺序一致），不能用表 OFFSET——
// 因为 context_edit 条目也在表中且被省略的消息不占下标。
func (s *SessionStore) DeleteMessage(sessionID string, index int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 索引解析与写入同一事务，避免并发下 TOCTOU。
	target, err := resolveProjectedEntry(tx, sessionID, index)
	if err != nil {
		return err
	}
	if err := appendContextEdit(tx, sessionID, target.UID, nil); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", time.Now().UnixMilli(), sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.maybeAutoVacuum()
}

// EditMessage 编辑会话中指定索引（0-based）的消息内容。
//
// P0-1 语义变更：不再 UPDATE 原始行，而是追加一条 `context_edit`（replacement=新内容）。
// 原始 content 永久保留在 raw 历史中；投影视图与 FTS 使用新内容。
// 同一目标多次编辑时以最后一条 context_edit 为准（append-only 的"最新胜出"）。
func (s *SessionStore) EditMessage(sessionID string, index int, newContent string) error {
	if newContent == "" {
		return fmt.Errorf("消息内容不能为空")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	target, err := resolveProjectedEntry(tx, sessionID, index)
	if err != nil {
		return err
	}
	// 无实质变化则不追加噪声条目（编辑后内容与原始内容相同）。
	if target.Content == newContent {
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	if err := appendContextEdit(tx, sessionID, target.UID, &newContent); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", time.Now().UnixMilli(), sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.maybeAutoVacuum()
}

// TrimMessages 仅保留会话**投影视图**的前 keep 条消息，其余从上下文省略。用于"重新生成"。
//
// P0-1 两处修正：
//  1. 旧实现按 messages 表的行数裁剪（`ORDER BY id LIMIT keep`）。表中现在混有
//     context_edit 条目，按行数裁会**过量裁剪**（编辑 3 次后只保留 5 行 = 2 条真实消息）。
//     现按投影计数。
//  2. 旧实现**物理删除**。线性 parent 链上删掉中间条目会让其后所有条目（包括
//     已做的 context_edit）变成孤儿，投影直接变空。现改为追加 omission 条目
//     （与 DeleteMessage 同源）：链保持完整、原始历史可审计、P2-2 的 undo 可恢复。
func (s *SessionStore) TrimMessages(sessionID string, keep int) error {
	if keep < 0 {
		keep = 0
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	entries, err := loadEntriesFrom(tx, sessionID)
	if err != nil {
		return err
	}
	leaf, err := activeLeafUID(tx, sessionID)
	if err != nil {
		return err
	}
	branch := activeBranch(entries, leaf)
	visible := visibleMessages(branch)
	if keep >= len(visible) {
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	for _, e := range visible[keep:] {
		if err := appendContextEdit(tx, sessionID, e.UID, nil); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", time.Now().UnixMilli(), sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.maybeAutoVacuum()
}

// RenameSession 修改会话标题。
func (s *SessionStore) RenameSession(id, title string) error {
	return s.RenameSessionIfRevision(id, title, nil, nil)
}

// RenameSessionIfRevision 带乐观并发 CAS 的重命名：expectedRevision / expectedNonce 为 nil
// 时不校验该项（兼容旧调用），非 nil 时在单事务内比对当前版本，不符返回 SessionConflictError。
func (s *SessionStore) RenameSessionIfRevision(id, title string, expectedRevision *int64, expectedNonce *string) error {
	return s.withBusyRetry(func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var curRev int64
		var curNonce string
		if err := tx.QueryRow("SELECT revision, nonce FROM sessions WHERE id=?", id).Scan(&curRev, &curNonce); err != nil {
			return err
		}
		if err := checkSessionCAS(id, curRev, curNonce, expectedRevision, expectedNonce); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE sessions SET title=?, updated_at=? WHERE id=?", title, time.Now().UnixMilli(), id); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// checkSessionCAS 在事务/写临界区内比对期望版本；不符返回 *SessionConflictError。
func checkSessionCAS(sessionID string, curRev int64, curNonce string, expectedRevision *int64, expectedNonce *string) error {
	if expectedRevision != nil && *expectedRevision != curRev {
		return &SessionConflictError{
			SessionID: sessionID, ExpectedRevision: *expectedRevision, CurrentRevision: curRev,
			ExpectedNonce: derefStr(expectedNonce), CurrentNonce: curNonce,
		}
	}
	if expectedNonce != nil && *expectedNonce != "" && *expectedNonce != curNonce {
		return &SessionConflictError{
			SessionID: sessionID, ExpectedRevision: curRev, CurrentRevision: curRev,
			ExpectedNonce: *expectedNonce, CurrentNonce: curNonce,
		}
	}
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SessionCASMeta 会话当前乐观并发版本（供 RPC / 调用方读取基线）。
type SessionCASMeta struct {
	Revision int64  `json:"revision"`
	Nonce    string `json:"nonce"`
}

// GetSessionRevision 读取会话当前 revision 与 nonce。
func (s *SessionStore) GetSessionRevision(sessionID string) (SessionCASMeta, error) {
	var m SessionCASMeta
	err := s.db.QueryRow("SELECT revision, nonce FROM sessions WHERE id=?", sessionID).Scan(&m.Revision, &m.Nonce)
	return m, err
}

// SetPinned 切换会话的置顶状态。
func (s *SessionStore) SetPinned(id string, pinned bool) error {
	var p int
	if pinned {
		p = 1
	}
	_, err := s.db.Exec("UPDATE sessions SET pinned=? WHERE id=?", p, id)
	return err
}

// GetMessages / GetMessagesRaw / 树与上下文投影逻辑见 sessiontree.go（P0-1）。

// backupDatabase 将数据库以一致性快照方式备份到指定路径。
// 使用 SQLite VACUUM INTO，在不中断读写的情况下产生一个原子、一致的副本。
//
// 故意**不导出**：它是 `CreateBackup` 的内部实现细节（用户可见的入口是
// `CreateBackup`/`DeleteBackup`/`ListBackups` 那一组带时间戳的备份 API）。
// 此前它被导出，结果 Wails 也把它当成一个绑定方法暴露给前端——而前端
// 从未调用（另有 CreateBackup）。导出只会让 API 面变大且语义重叠。
func (s *SessionStore) backupDatabase(destPath string) error {
	if _, err := s.db.Exec("VACUUM INTO ?", destPath); err != nil {
		return fmt.Errorf("备份数据库失败: %w", err)
	}
	return nil
}

// CreateBackup 在 backups/ 子目录中创建带时间戳的数据库备份，返回备份文件路径。
// 前端无需知晓数据目录，直接调用即可（对应 ch07 备份/实用工具能力）。
func (s *SessionStore) CreateBackup() (string, error) {
	backupDir := filepath.Join(s.dir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", err
	}
	// 在备份前强制检查点，确保 WAL 中的所有数据都写入主数据库文件，
	// 这样 VACUUM INTO 创建的备份才是完整的一致快照（对应 ch06 WAL）。
	_, _ = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	destPath := filepath.Join(backupDir, fmt.Sprintf("sessions-%d.db", time.Now().UnixMilli()))
	if err := s.backupDatabase(destPath); err != nil {
		return "", err
	}
	return destPath, nil
}

// autoVacuumThreshold 是自动触发 VACUUM 的删除页数阈值。
// 当删除操作释放的页面超过此阈值，后台执行 VACUUM 回收碎片空间（对应 ch05 存储管理/空间控制）。
const autoVacuumThreshold = 1000

// maybeAutoVacuum 在删除操作后检查是否需要自动 VACUUM。
// VACUUM 无法在事务内执行，且会独占数据库，因此仅在删除页数超过阈值时才触发。
//
// 重要：此方法在业务事务**已提交之后**调用，属于「尽力而为」的维护动作。
// 其失败绝不能让已成功提交的删除/编辑向前端报错（旧实现返回 error，
// 造成「数据已删但 UI 显示失败」——见 ANALYSIS.md §2 C5）。
func (s *SessionStore) maybeAutoVacuum() error {
	var pages int
	if err := s.db.QueryRow("PRAGMA freelist_count").Scan(&pages); err != nil {
		log.Printf("自动 VACUUM 跳过（读取 freelist_count 失败）: %v", err)
		return nil
	}
	if pages < autoVacuumThreshold {
		return nil
	}
	if _, err := s.db.Exec("VACUUM"); err != nil {
		log.Printf("自动 VACUUM 跳过（数据库忙或不可执行）: %v", err)
	}
	return nil
}

// VacuumDatabase 执行 SQLite VACUUM，重写整个数据库文件，回收所有空闲页并重新平衡 B+ 树。
// 用于手动触发碎片回收（对应 ch05 存储管理/空间控制）。
// VACUUM 无法在事务内执行，且会独占数据库，执行期间读写会被阻塞。
func (s *SessionStore) VacuumDatabase() error {
	_, err := s.db.Exec("VACUUM")
	if err != nil {
		return fmt.Errorf("执行 VACUUM 失败: %w", err)
	}
	return nil
}

// DatabaseSize 返回数据库文件的大小（字节）和页数，用于前端显示存储监控（对应 ch07 监控）。
func (s *SessionStore) DatabaseSize() (int64, int64, error) {
	info, err := os.Stat(filepath.Join(s.dir, "sessions.db"))
	if err != nil {
		return 0, 0, err
	}
	var pages int64
	if err := s.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		return info.Size(), 0, err
	}
	return info.Size(), pages, nil
}

// SessionUsageSummary 会话的 token 累计（P0-4 补遗：会话级聚合）+ 估算金额累计。
type SessionUsageSummary struct {
	PromptTokens     int64 `json:"promptTokens"`
	CompletionTokens int64 `json:"completionTokens"`
	TotalTokens      int64 `json:"totalTokens"`
	CachedTokens     int64 `json:"cachedTokens"`
	ReasoningTokens  int64 `json:"reasoningTokens"`
	Messages         int64 `json:"messages"` // 带计量的消息数

	// Cost 会话累计**估算**金额；PricedMessages 是其中带价格的条数。
	// 两者分开是必需的：会话里可能混用「有价格」「无价格」的模型，
	// 只显示一个总数会让人误以为全部都被计入。
	Cost           float64 `json:"cost,omitempty"`
	Currency       string  `json:"currency,omitempty"`
	PricedMessages int64   `json:"pricedMessages"`
}

// GetSessionUsageSummary 按会话聚合 usage_json（逐行 JSON 解析；
// 会话内消息量级为百~千，一次全扫可接受；避免依赖 SQLite 的 JSON1 扩展可用性）。
func (s *SessionStore) GetSessionUsageSummary(sessionID string) (SessionUsageSummary, error) {
	var out SessionUsageSummary
	rows, err := s.db.Query(
		`SELECT usage_json FROM messages WHERE session_id=? AND usage_json IS NOT NULL`, sessionID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return out, err
		}
		var u usageInfo
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			continue // 单条损坏不影响整体
		}
		if isZeroUsage(&u) {
			continue // 网关全零占位不计入累计（实测 miaoshou/LongCat-2.5）
		}
		out.PromptTokens += int64(u.PromptTokens)
		out.CompletionTokens += int64(u.CompletionTokens)
		out.TotalTokens += int64(u.TotalTokens)
		out.CachedTokens += int64(u.CachedTokens)
		out.ReasoningTokens += int64(u.ReasoningTokens)
		out.Messages++
		// 金额累计：只累加**当时算出了价格**的条目（cost>0 且币种已知）。
		// 币种不同时不混加——否则 $ 与 ¥ 相加会得到一个无意义的数字，
		// 因此以第一条带价格的条目币种为准，后续不同币种直接跳过。
		if u.Cost > 0 {
			cur := normalizeCurrency(u.Currency)
			if out.Currency == "" {
				out.Currency = cur
			}
			if out.Currency == cur {
				out.Cost += u.Cost
				out.PricedMessages++
			}
		}
	}
	return out, rows.Err()
}

// WalCheckpointInfo 记录 WAL 检查点状态，用于前端显示 WAL 日志监控（对应 ch06 WAL、ch07 监控）。
type WalCheckpointInfo struct {
	Busy       int `json:"busy"`       // 0=检查点未忙碌，1=忙碌
	LogFrames  int `json:"logFrames"`  // WAL 日志中未检查点的帧数
	Checkpoint int `json:"checkpoint"` // 已检查点的帧数
}

// DBStatsInfo 记录数据库连接池统计信息，用于前端显示连接池监控（对应 ch02 并发控制、ch07 监控）。
type DBStatsInfo struct {
	MaxOpenConnections int   `json:"maxOpenConnections"` // 最大打开连接数
	OpenConnections    int   `json:"openConnections"`    // 当前打开连接数
	InUse              int   `json:"inUse"`              // 当前使用中的连接数
	Idle               int   `json:"idle"`               // 空闲连接数
	WaitCount          int64 `json:"waitCount"`          // 等待连接的总次数
	WaitDuration       int64 `json:"waitDuration"`       // 等待连接的总持续时间（纳秒）
	MaxIdleClosed      int64 `json:"maxIdleClosed"`      // 因达到 MaxIdleConns 而关闭的空闲连接总数
	MaxIdleTimeClosed  int64 `json:"maxIdleTimeClosed"`  // 因超过 MaxIdleTime 而关闭的空闲连接总数
	MaxLifetimeClosed  int64 `json:"maxLifetimeClosed"`  // 因超过 MaxLifetime 而关闭的连接总数
}

// DBStats 返回数据库连接池统计信息（对应 ch02 并发控制、ch07 监控）。
func (s *SessionStore) DBStats() (DBStatsInfo, error) {
	stats := s.db.Stats()
	return DBStatsInfo{
		MaxOpenConnections: stats.MaxOpenConnections,
		OpenConnections:    stats.OpenConnections,
		InUse:              stats.InUse,
		Idle:               stats.Idle,
		WaitCount:          stats.WaitCount,
		WaitDuration:       stats.WaitDuration.Nanoseconds(),
		MaxIdleClosed:      stats.MaxIdleClosed,
		MaxIdleTimeClosed:  stats.MaxIdleTimeClosed,
		MaxLifetimeClosed:  stats.MaxLifetimeClosed,
	}, nil
}

// WalStatus 返回 WAL 检查点状态（PRAGMA wal_checkpoint(PASSIVE) 不阻塞，仅探测）。
func (s *SessionStore) WalStatus() (WalCheckpointInfo, error) {
	var info WalCheckpointInfo
	// PRAGMA wal_checkpoint(PASSIVE) 返回三列：busy, log_frames, checkpointed_frames
	row := s.db.QueryRow("PRAGMA wal_checkpoint(PASSIVE)")
	if err := row.Scan(&info.Busy, &info.LogFrames, &info.Checkpoint); err != nil {
		return info, err
	}
	return info, nil
}

// BackupInfo 记录单个备份文件的元信息（对应 ch07 备份/实用工具）。
type BackupInfo struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
}

// ListBackups 列出 backups/ 目录下的所有备份文件，按修改时间倒序。
func (s *SessionStore) ListBackups() ([]BackupInfo, error) {
	backupDir := filepath.Join(s.dir, "backups")
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var backups []BackupInfo
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".db" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, BackupInfo{
			Path:    filepath.Join(backupDir, entry.Name()),
			Name:    entry.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	// 按修改时间倒序
	sort.SliceStable(backups, func(i, j int) bool {
		return backups[i].ModTime > backups[j].ModTime
	})
	return backups, nil
}

// RestoreFromBackup 从指定备份文件恢复数据库（覆盖当前 sessions.db）。
// 恢复前会先关闭当前连接、清理 WAL 边车文件、替换主库，再重新打开。
//
// 关键：SQLite WAL 模式下若当前库仍有未 checkpoint 的 -wal/-shm，直接替换主库后
// 重开会把陈旧 WAL 回放到已恢复的数据上，造成数据损坏（见 ANALYSIS.md §2 C1）。
//
// 最小安全纪律（审计 A8，2026-11-13）：**先验证、先留退路、再破坏**。
//  1. 备份先经只读 quick_check 验证——失败即返回，当前数据库分毫未动；
//  2. 当前库在被覆盖前**复制**保留为 `sessions.db.pre-restore-<ms>`（不删除）——
//     恢复了一个坏备份或用户后悔时可手工还原。注意是 copy 不是 rename：
//     批量把数据文件改名成新扩展名会触发安全软件的勒索行为启发式
//     （火绒 ADV:Ransom/Genalocker.A 实测误报，见 §8.3）；
//  3. 恢复完成后 reopen 内部再跑一次 quick_check 兜底。
func (s *SessionStore) RestoreFromBackup(backupPath string) error {
	// 校验备份：必须是数据目录 backups/ 下的真实文件，拒绝任意路径读取/覆盖。
	info, err := os.Stat(backupPath)
	if err != nil || info.IsDir() {
		return fmt.Errorf("备份文件不存在或不是文件: %s", backupPath)
	}
	backupDir := filepath.Join(s.dir, "backups")
	if filepath.Dir(filepath.Clean(backupPath)) != filepath.Clean(backupDir) {
		return fmt.Errorf("备份文件必须位于 %s 目录内", backupDir)
	}
	// A8-1：验证备份是合法且完整的 SQLite 库（只读打开 + quick_check）。
	// 在关闭当前连接**之前**做——校验失败时应用状态零改动。
	if err := validateSQLiteFile(backupPath); err != nil {
		return fmt.Errorf("备份文件校验失败，当前数据库未做任何改动: %w", err)
	}

	s.stopAutoBackup() // 停掉 ticker，避免它在替换期间写库
	if err := s.db.Close(); err != nil {
		return err
	}
	dbPath := filepath.Join(s.dir, "sessions.db")
	// 清理 WAL 边车（db 已关闭，可安全删除）
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(dbPath + suffix)
	}
	// A8-2：留退路——当前库**复制**保留（时间戳防覆盖），再恢复。
	// 注意是 copy 而不是 rename（2026-11-13 火绒误报实测）：「把数据文件批量改名
	// 成新扩展名」是勒索软件行为启发式（ADV:Ransom/Genalocker.A）的经典特征，
	// 会触发安全软件的恶意行为监控并终止进程。恢复前 db 已关闭，copy 的内容
	// 与 rename 一致；且 copy 语义更稳——原文件原地保留，恢复中途失败也不丢。
	if _, err := os.Stat(dbPath); err == nil {
		keepPath := fmt.Sprintf("%s.pre-restore-%d", dbPath, time.Now().UnixMilli())
		if err := copyFile(dbPath, keepPath); err != nil {
			_ = s.reopen()
			return fmt.Errorf("无法保留当前数据库副本（已放弃恢复）: %w", err)
		}
	}
	tmpPath := dbPath + ".restoretmp"
	if err := copyFile(backupPath, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		_ = s.reopen()
		return err
	}
	if err := os.Rename(tmpPath, dbPath); err != nil {
		_ = os.Remove(tmpPath)
		_ = s.reopen()
		return err
	}
	return s.reopen()
}

// validateSQLiteFile 只读验证 path 是合法且完整的 SQLite 库（审计 A8）。
// immutable=1 + mode=ro：不建 -wal/-shm 边车、不写文件；非 SQLite 文件在
// 首次查询时由驱动报「file is not a database」，quick_check 发现页级损坏。
func validateSQLiteFile(path string) error {
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&immutable=1"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		return fmt.Errorf("不是有效的 SQLite 数据库: %w", err)
	}
	if res != "ok" {
		return fmt.Errorf("数据库完整性检查未通过: %s", res)
	}
	return nil
}

// reopen 重新打开数据库连接并重新初始化架构（恢复后调用）。
// 若中途失败，保持 s.db 为可用句柄（优先新库，其次尽力重开旧库），
// 避免留下「指向已关闭连接」的静默坏状态（见 ANALYSIS.md §2 C2）。
func (s *SessionStore) reopen() error {
	dbPath := filepath.Join(s.dir, "sessions.db")
	// DSN 见 sqliteDSN（审计 A2：reopen 原先也用 db.Exec 打 PRAGMA，同样的逐连接漂移）。
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return err
	}
	configurePool(db)
	// journal_mode 是文件持久属性：单独执行保留启动期快速失败语义。

	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		_ = db.Close()
		return err
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return err
	}
	// 审计 A8：恢复后的库再跑一次 quick_check——「校验备份 → 复制」之间损坏的兜底。
	var integrity string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
		_ = db.Close()
		return fmt.Errorf("恢复后的数据库完整性检查失败: %w", err)
	}
	if integrity != "ok" {
		_ = db.Close()
		return fmt.Errorf("恢复后的数据库完整性检查未通过: %s", integrity)
	}
	oldDB := s.db
	s.db = db
	// 初始化或校验 schema 版本（恢复的备份可能是旧版本，需渐进迁移）
	if err := s.initSchemaVersion(); err != nil {
		return err
	}
	// v17 乐观并发触发器同样需在恢复的备份上建立（备份内 DROP/重建表不会带出触发器）。
	if _, err := s.db.Exec(sessionRevisionTriggersSQL); err != nil {
		return fmt.Errorf("恢复后重建会话乐观并发触发器失败: %w", err)
	}
	// 恢复的备份可能来自 v4：补全树字段（幂等，见 sessiontree.go）。
	if err := backfillEntryTree(db); err != nil {
		return err
	}
	if err := ensureEntryIndexes(db); err != nil {
		return err
	}
	if err := s.ensureWorkspace(defaultWorkspaceID); err != nil {
		return err
	}
	if err := s.loadAutoBackupConfigFromDB(); err != nil {
		return err
	}
	_ = oldDB // 旧句柄已在 RestoreFromBackup 中 Close，此处仅保留引用说明
	// 重启自动备份（旧实现遗漏，恢复后备份永久停摆）。
	s.startAutoBackup()
	return nil
}

// DeleteBackup 删除 backups/ 目录下指定的备份文件（供前端「删除备份」按钮调用）。
// 仅接受文件名而非路径，杜绝路径穿越。
func (s *SessionStore) DeleteBackup(name string) error {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		return errors.New("非法的备份文件名")
	}
	if filepath.Ext(name) != ".db" {
		return errors.New("备份文件必须以 .db 结尾")
	}
	path := filepath.Join(s.dir, "backups", name)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fmt.Errorf("备份不存在: %s", name)
	}
	return os.Remove(path)
}

// copyFile 将 src 文件内容完整复制到 dst。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// isBusyError 判断错误是否为 SQLite 忙碌锁定错误（SQLITE_BUSY）。
func isBusyError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "database is locked")
}

// execWithRetry 在遇到 SQLITE_BUSY 时重试，最多 10 次，每次间隔 50ms。
// 用于并发写入场景，避免 SQLite 锁冲突导致写入失败（对应 ch02 并发控制）。
func execWithRetry(db *sql.DB, query string, args ...any) (sql.Result, error) {
	var result sql.Result
	var err error
	for i := 0; i < 10; i++ {
		result, err = db.Exec(query, args...)
		if err == nil || !isBusyError(err) {
			return result, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return result, err
}

// withBusyRetry 在 fn 返回 SQLITE_BUSY 时重试整个操作，最多 20 次。
// 用于事务性写入操作，确保并发写入不会因锁冲突而失败（对应 ch02 并发控制、ch06 事务隔离）。
func (s *SessionStore) withBusyRetry(fn func() error) error {
	var err error
	for i := 0; i < 20; i++ {
		err = fn()
		if err == nil || !isBusyError(err) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

// exportedMessage 是导出/导入共享的**条目**结构（SICP「数据由其操作定义」：
// 单一结构避免导出端与 Import 端字段漂移——旧实现各写一份，新增 attachments 时漏改导出）。
//
// P0-1 起导出的是**原始条目**（含 context_edit），因此带上树字段，
// 这样导入后会话树与上下文改写关系完整保真，而不是被"压平"成消息列表。
type exportedMessage struct {
	UID         string              `json:"uid,omitempty"`
	ParentID    string              `json:"parentId,omitempty"`
	EntryType   string              `json:"entryType,omitempty"`
	TargetID    string              `json:"targetId,omitempty"`
	Replacement *string             `json:"replacement,omitempty"`
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Reasoning   string              `json:"reasoning"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	Diffs       []ToolDiff          `json:"diffs,omitempty"`
	Usage       *usageInfo          `json:"usage,omitempty"`
	CreatedAt   int64               `json:"createdAt,omitempty"`
}

type exportedSession struct {
	Session  Session           `json:"session"`
	Messages []exportedMessage `json:"messages"`
	// D1：会话目标（可选，旧导出无此字段 → 导入按无目标处理）
	Goal *Goal `json:"goal,omitempty"`
	// D7：交付物声明（可选）
	Deliverables []Deliverable `json:"deliverables,omitempty"`
}

// messagesWithMeta 读取会话的**原始条目**并补齐导出字段（导出保真用）。
// 含 context_edit 条目与树字段，保证「导出→导入」不丢失分支与上下文改写。
func (s *SessionStore) messagesWithMeta(sessionID string) ([]exportedMessage, error) {
	rows, err := s.db.Query(
		`SELECT COALESCE(uid,''), COALESCE(parent_id,''), COALESCE(entry_type,'message'),
		        COALESCE(target_id,''), replacement, role, content,
		        reasoning, attachments, diffs_json, usage_json, created_at
		 FROM messages WHERE session_id=? ORDER BY id`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []exportedMessage
	for rows.Next() {
		var m exportedMessage
		var attJSON, reasoning, repl, diffsJSON, usageJSON sql.NullString
		if err := rows.Scan(&m.UID, &m.ParentID, &m.EntryType, &m.TargetID, &repl,
			&m.Role, &m.Content, &reasoning, &attJSON, &diffsJSON, &usageJSON, &m.CreatedAt); err != nil {
			return nil, err
		}
		if repl.Valid {
			r := repl.String
			m.Replacement = &r
		}
		if reasoning.Valid {
			m.Reasoning = reasoning.String
		}
		if attJSON.Valid && attJSON.String != "" {
			_ = json.Unmarshal([]byte(attJSON.String), &m.Attachments)
		}
		if diffsJSON.Valid && diffsJSON.String != "" {
			_ = json.Unmarshal([]byte(diffsJSON.String), &m.Diffs)
		}
		if usageJSON.Valid && usageJSON.String != "" {
			_ = json.Unmarshal([]byte(usageJSON.String), &m.Usage)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ExportSessionsJSON 将所有会话及其消息导出为 JSON 字节，便于用户自行备份/迁移（对应 ch07 实用工具）。
// 注意：Wails v3 会把 []byte 序列化为 base64 字符串传给前端，前端须先解码再下载（见 App.tsx）。
//
// 活动叶子（P6 分支）随会话一起导出：ListSessions 不查该列，
// 这里对每个会话单独补一次查询——导出不是热路径，正确性优先。
func (s *SessionStore) ExportSessionsJSON() ([]byte, error) {
	sessions, err := s.ListSessions()
	if err != nil {
		return nil, err
	}
	result := make([]exportedSession, 0, len(sessions))
	for _, ses := range sessions {
		leaf, err := activeLeafUID(s.db, ses.ID)
		if err != nil {
			return nil, err
		}
		ses.ActiveLeafUID = leaf
		msgs, err := s.messagesWithMeta(ses.ID)
		if err != nil {
			return nil, err
		}
		// D1/D7：目标与交付物随会话导出（审计 G1：此前未导出 = 迁移丢目标状态）
		goal, gerr := s.GetGoal(ses.ID)
		if gerr != nil {
			return nil, gerr
		}
		deliverables, derr := s.GetDeliverables(ses.ID)
		if derr != nil {
			return nil, derr
		}
		result = append(result, exportedSession{Session: ses, Messages: msgs, Goal: goal, Deliverables: deliverables})
	}
	return json.MarshalIndent(result, "", "  ")
}

// ExportSessionJSON 将指定会话及其消息导出为 JSON 字节，便于用户导出单个会话（对应 ch07 实用工具）。
func (s *SessionStore) ExportSessionJSON(sessionID string) ([]byte, error) {
	ses, err := s.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	msgs, err := s.messagesWithMeta(sessionID)
	if err != nil {
		return nil, err
	}
	goal, gerr := s.GetGoal(sessionID)
	if gerr != nil {
		return nil, gerr
	}
	deliverables, derr := s.GetDeliverables(sessionID)
	if derr != nil {
		return nil, derr
	}
	result := []exportedSession{{Session: *ses, Messages: msgs, Goal: goal, Deliverables: deliverables}}
	return json.MarshalIndent(result, "", "  ")
}

// GetSession 查询单个会话的元信息。
func (s *SessionStore) GetSession(sessionID string) (*Session, error) {
	var ses Session
	var pinned, archived, planMode int
	var wsID, parentID, leafUID sql.NullString
	err := s.db.QueryRow(
		"SELECT id, title, pinned, workspace_id, archived, plan_mode, parent_session_id, created_at, updated_at, active_leaf_uid, revision, nonce FROM sessions WHERE id=?",
		sessionID,
	).Scan(&ses.ID, &ses.Title, &pinned, &wsID, &archived, &planMode, &parentID, &ses.CreatedAt, &ses.UpdatedAt, &leafUID, &ses.Revision, &ses.Nonce)
	if err != nil {
		return nil, err
	}
	ses.Pinned = pinned == 1
	ses.Archived = archived == 1
	ses.PlanMode = planMode == 1
	if parentID.Valid {
		ses.ParentSessionID = parentID.String
	}
	if wsID.Valid {
		ses.WorkspaceID = wsID.String
	}
	// 活动叶子：导出保真用（P6 分支）。NULL = 未指定 → 保持零值，
	// 导入后由 activeLeafUID() 的回退语义兜底。
	if leafUID.Valid {
		ses.ActiveLeafUID = leafUID.String
	}
	return &ses, nil
}

// ArchiveSession 归档/取消归档会话（参考 DSH archivedSessionIds 语义）。
// 归档后会话从默认视图隐藏，可在"归档"视图查看/恢复。
func (s *SessionStore) ArchiveSession(id string, archived bool) error {
	_, err := s.db.Exec("UPDATE sessions SET archived=?, updated_at=? WHERE id=?", boolToInt(archived), time.Now().UnixMilli(), id)
	return err
}

// ListWorkspaces 返回全部工作区及各自会话计数，按创建时间倒序。
func (s *SessionStore) ListWorkspaces() ([]Workspace, error) {
	rows, err := s.db.Query(`
		SELECT w.id, w.name, w.path, w.created_at, w.updated_at,
		       (SELECT COUNT(*) FROM sessions s WHERE s.workspace_id = w.id AND s.archived = 0) AS session_count
		FROM workspaces w
		ORDER BY w.created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var workspaces []Workspace
	for rows.Next() {
		var ws Workspace
		if err := rows.Scan(&ws.ID, &ws.Name, &ws.Path, &ws.CreatedAt, &ws.UpdatedAt, &ws.SessionCount); err != nil {
			return nil, err
		}
		workspaces = append(workspaces, ws)
	}
	return workspaces, rows.Err()
}

// CreateWorkspace 新建工作区（可绑定磁盘目录 path），返回其 ID。
func (s *SessionStore) CreateWorkspace(name, path string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("工作区名称不能为空")
	}
	id, err := genID()
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.Exec(
		"INSERT INTO workspaces (id, name, path, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		id, strings.TrimSpace(name), strings.TrimSpace(path), now, now,
	); err != nil {
		return "", err
	}
	return id, nil
}

// RenameWorkspace 修改工作区名称。
func (s *SessionStore) RenameWorkspace(id, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("工作区名称不能为空")
	}
	_, err := s.db.Exec("UPDATE workspaces SET name=?, updated_at=? WHERE id=?", strings.TrimSpace(name), time.Now().UnixMilli(), id)
	return err
}

// DeleteWorkspace 删除工作区及其所有会话（级联删除消息与全文索引）。
// 至少保留一个工作区（拒绝删除最后一个）。
func (s *SessionStore) DeleteWorkspace(id string) error {
	if id == defaultWorkspaceID {
		// 默认工作区可删除（若存在其它），但保留该 ID 兜底由 ensureWorkspace 重建。
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM workspaces").Scan(&count); err != nil {
		return err
	}
	if count <= 1 {
		return fmt.Errorf("至少保留一个工作区")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 先清理该工作区所有会话的全文索引
	if _, err := tx.Exec(
		"DELETE FROM messages_fts WHERE session_id IN (SELECT id FROM sessions WHERE workspace_id=?)", id,
	); err != nil {
		return err
	}
	// 删除会话（消息经 FOREIGN KEY ON DELETE CASCADE 级联）
	if _, err := tx.Exec("DELETE FROM sessions WHERE workspace_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM workspaces WHERE id=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.maybeAutoVacuum()
}

// GetAutoBackupConfig 返回当前自动备份配置（加锁读）。
func (s *SessionStore) GetAutoBackupConfig() AutoBackupConfig {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	return s.autoBackupConfig
}

// SetAutoBackupConfig 更新自动备份配置，并重启定时任务（对应 ch07 备份/实用工具能力）。
// 配置会持久化到数据库，支持应用重启后保留用户设置。
// 返回 error 让 UI 可感知持久化失败（旧实现 void + 静默吞错）。
func (s *SessionStore) SetAutoBackupConfig(cfg AutoBackupConfig) error {
	cfg = normalizeBackupConfig(cfg)
	s.backupMu.Lock()
	s.stopAutoBackupLocked()
	s.autoBackupConfig = cfg
	if err := s.saveAutoBackupConfigToDB(cfg); err != nil {
		log.Printf("保存自动备份配置失败: %v", err)
		s.backupMu.Unlock()
		return err
	}
	s.startAutoBackupLocked()
	s.backupMu.Unlock()
	return nil
}

// loadAutoBackupConfigFromDB 从数据库加载自动备份配置。
// 若数据库中无配置，则使用默认值（启用、24小时、10个备份）。
func (s *SessionStore) loadAutoBackupConfigFromDB() error {
	cfg := AutoBackupConfig{
		Enabled:       true,
		IntervalHours: 24,
		MaxBackups:    10,
	}
	rows, err := s.db.Query("SELECT key, value FROM app_config WHERE key IN (?, ?, ?)",
		"autobackup_enabled", "autobackup_interval_hours", "autobackup_max_backups")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		switch key {
		case "autobackup_enabled":
			if value == "1" || value == "true" {
				cfg.Enabled = true
			} else {
				cfg.Enabled = false
			}
		case "autobackup_interval_hours":
			if n, err := fmt.Sscanf(value, "%d", &cfg.IntervalHours); err == nil && n == 1 && cfg.IntervalHours > 0 {
				// 解析成功
			}
		case "autobackup_max_backups":
			if n, err := fmt.Sscanf(value, "%d", &cfg.MaxBackups); err == nil && n == 1 && cfg.MaxBackups > 0 {
				// 解析成功
			}
		}
	}
	s.backupMu.Lock()
	s.autoBackupConfig = cfg
	s.backupMu.Unlock()
	return nil
}

// saveAutoBackupConfigToDB 将自动备份配置持久化到数据库。
// cfg 由调用方在持有 backupMu 时传入，避免函数内部再去读共享字段。
func (s *SessionStore) saveAutoBackupConfigToDB(cfg AutoBackupConfig) error {
	items := []struct {
		key   string
		value string
	}{
		{"autobackup_enabled", boolToStr(cfg.Enabled)},
		{"autobackup_interval_hours", fmt.Sprintf("%d", cfg.IntervalHours)},
		{"autobackup_max_backups", fmt.Sprintf("%d", cfg.MaxBackups)},
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range items {
		if _, err := tx.Exec(
			"INSERT INTO app_config (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
			item.key, item.value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// boolToStr 将 bool 转为 "1"/"0" 字符串。
func boolToStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// initSchemaVersion 初始化或校验数据库架构版本。
// 若版本表为空，插入当前版本；若已有版本且低于当前版本，执行渐进式迁移。
func (s *SessionStore) initSchemaVersion() error {
	var current int
	if err := s.db.QueryRow("SELECT version FROM schema_version LIMIT 1").Scan(&current); err != nil {
		if err == sql.ErrNoRows {
			// 版本表为空，初始化为当前版本。
			_, err := s.db.Exec("INSERT INTO schema_version (version) VALUES (?)", currentSchemaVersion)
			return err
		}
		return err
	}
	if current > currentSchemaVersion {
		return fmt.Errorf("数据库架构版本 %d 高于当前版本 %d，需升级应用", current, currentSchemaVersion)
	}
	if current < currentSchemaVersion {
		// 渐进式迁移：current → currentSchemaVersion
		if err := s.migrateSchema(current); err != nil {
			return fmt.Errorf("数据库架构迁移 %d→%d 失败: %w", current, currentSchemaVersion, err)
		}
		if _, err := s.db.Exec("UPDATE schema_version SET version=? WHERE version=?", currentSchemaVersion, current); err != nil {
			return err
		}
	}
	return nil
}

// migrateSchema 执行渐进式架构迁移（对应 ch07 目录管理/架构演进）。
//   - v1→v2：FTS5 分词器 unicode61 → trigram（支持中文子串搜索），重建并重灌 FTS 表。
//   - v2→v3：引入工作区（workspaces 表）+ 会话归档（sessions.workspace_id/archived）。
//     旧会话全部归入默认工作区（ws-default），保证既有数据不丢失。
//
// **外层事务**（审计 E1，2026-11-17）：修复前各步独立自动提交——失败中间态
// （如列加了一半）会存活到下次启动，靠幂等守卫勉强可重跑但从未真正回滚。
// 现在整个迁移在单事务内执行，任一步失败整体回滚，库保持迁移前状态。
// 注意：columnExistsInTx 必须用**事务内**查询——否则看不到本事务已加的列，
// 幂等守卫会失效并触发「duplicate column」。
func (s *SessionStore) migrateSchema(current int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrateSchemaTx(tx, current); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateSchemaTx 迁移主体（调用方提供外层事务；失败由调用方回滚）。
func migrateSchemaTx(tx *sql.Tx, current int) error {
	if current < 2 {
		if _, err := tx.Exec("DROP TABLE IF EXISTS messages_fts"); err != nil {
			return err
		}
		if _, err := tx.Exec(ftsCreateSQL); err != nil {
			return err
		}
		// 从 messages 重灌 FTS（保持 rowid 与 messages.id 对齐）
		if _, err := tx.Exec(
			"INSERT INTO messages_fts(rowid, content, session_id, role) SELECT id, content, session_id, role FROM messages",
		); err != nil {
			return err
		}
	}
	if current < 3 {
		// workspaces 表已由 schema 常量创建（CREATE TABLE IF NOT EXISTS）。
		// 为旧库补充 sessions 新列（新库 schema 常量已含这些列，跳过）。
		if !columnExistsInTx(tx, "sessions", "workspace_id") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN workspace_id TEXT"); err != nil {
				return err
			}
		}
		if !columnExistsInTx(tx, "sessions", "archived") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		// 创建默认工作区（容纳旧会话）。固定 ID ws-default，名称"默认工作区"。
		now := time.Now().UnixMilli()
		if _, err := tx.Exec(
			"INSERT OR IGNORE INTO workspaces (id, name, path, created_at, updated_at) VALUES (?, ?, '', ?, ?)",
			defaultWorkspaceID, "默认工作区", now, now,
		); err != nil {
			return err
		}
		// 旧会话（workspace_id 为空）归入默认工作区
		if _, err := tx.Exec(
			"UPDATE sessions SET workspace_id=? WHERE workspace_id IS NULL OR workspace_id=''",
			defaultWorkspaceID,
		); err != nil {
			return err
		}
	}
	if current < 4 {
		// v3→v4：messages 增加 attachments 列（多模态附件 JSON，NULL=无附件）
		if !columnExistsInTx(tx, "messages", "attachments") {
			if _, err := tx.Exec("ALTER TABLE messages ADD COLUMN attachments TEXT"); err != nil {
				return err
			}
		}
	}
	if current < 5 {
		// v4→v5：messages 增加树字段（ROADMAP P0-1 会话树 + context_edit）。
		// 新库由 schema 常量直接创建这些列；这里只处理旧库。
		for _, col := range []struct{ name, ddl string }{
			{"uid", "ALTER TABLE messages ADD COLUMN uid TEXT"},
			{"parent_id", "ALTER TABLE messages ADD COLUMN parent_id TEXT"},
			{"entry_type", "ALTER TABLE messages ADD COLUMN entry_type TEXT NOT NULL DEFAULT 'message'"},
			{"target_id", "ALTER TABLE messages ADD COLUMN target_id TEXT"},
			{"replacement", "ALTER TABLE messages ADD COLUMN replacement TEXT"},
		} {
			if !columnExistsInTx(tx, "messages", col.name) {
				if _, err := tx.Exec(col.ddl); err != nil {
					return err
				}
			}
		}
		// 旧消息按 id 线性串联成单链（uid 稳定，可重复执行）。
		if err := backfillEntryTreeTx(tx); err != nil {
			return err
		}
	}
	if current < 6 {
		// v5→v6：压缩条目字段（ROADMAP P0-2）。
		for _, col := range []struct{ name, ddl string }{
			{"first_kept_uid", "ALTER TABLE messages ADD COLUMN first_kept_uid TEXT"},
			{"tokens_before", "ALTER TABLE messages ADD COLUMN tokens_before INTEGER"},
		} {
			if !columnExistsInTx(tx, "messages", col.name) {
				if _, err := tx.Exec(col.ddl); err != nil {
					return err
				}
			}
		}
	}
	if current < 7 {
		// v6→v7：工具改动 diff（ROADMAP P1-4）。
		if !columnExistsInTx(tx, "messages", "diffs_json") {
			if _, err := tx.Exec("ALTER TABLE messages ADD COLUMN diffs_json TEXT"); err != nil {
				return err
			}
		}
	}
	if current < 8 {
		// v7→v8：snapshots / snapshot_files / redos 三张表由 schema 常量创建
		// （CREATE TABLE IF NOT EXISTS），旧库在 db.Exec(schema) 时已建好，无需额外迁移。
	}
	if current < 9 {
		// v8→v9：每请求 usage（ROADMAP P0-4）。
		if !columnExistsInTx(tx, "messages", "usage_json") {
			if _, err := tx.Exec("ALTER TABLE messages ADD COLUMN usage_json TEXT"); err != nil {
				return err
			}
		}
	}
	if current < 10 {
		// v9→v10：会话活动叶子（Pi /tree + /fork，ROADMAP P1 遗留项）。
		// NULL = 未指定 → 回退到最后一条条目，历史会话行为不变。
		if !columnExistsInTx(tx, "sessions", "active_leaf_uid") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN active_leaf_uid TEXT"); err != nil {
				return err
			}
		}
	}
	if current < 11 {
		// v10→v11：待办清单表（todo 工具，GAP_PLAN A5）。
		// 表由 schema 常量创建（CREATE TABLE IF NOT EXISTS）；此处只需补
		// 可能缺失的列——但 v11 无列变更，仅作显式迁移点。
	}
	if current < 12 {
		// v11→v12：会话计划模式（GAP_PLAN A6）。
		// 0 = 关闭（历史会话的默认行为），1 = 开启。
		if !columnExistsInTx(tx, "sessions", "plan_mode") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN plan_mode INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	if current < 13 {
		// v12→v13：subagent 父子关系（GAP_PLAN B2a）。NULL = 顶层会话。
		if !columnExistsInTx(tx, "sessions", "parent_session_id") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN parent_session_id TEXT"); err != nil {
				return err
			}
		}
	}
	if current < 16 {
		// v13→v15（B4）：scheduled_jobs 表由 schema 常量 CREATE TABLE IF NOT EXISTS 创建，
		// 无列变更；迁移点显式保留（与 v10→v11 todos 同一处理），版本直接从 ≤13 跳到 15。
		// v15→v16（D1）：session_goals 表由 schema 常量 CREATE TABLE IF NOT EXISTS 创建，
		// 无列变更；显式迁移点。
	}
	if current < 17 {
		if !columnExistsInTx(tx, "sessions", "revision") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN revision INTEGER NOT NULL DEFAULT 1"); err != nil {
				return err
			}
		}
		if !columnExistsInTx(tx, "sessions", "nonce") {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN nonce TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE sessions SET nonce=lower(hex(randomblob(16))) WHERE nonce=''"); err != nil {
			return err
		}
	}
	return nil
}

// columnExists 检查表中是否存在指定列。
func columnExists(db *sql.DB, table, col string) bool {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			continue
		}
		if name == col {
			return true
		}
	}
	return false
}

// columnExistsInTx 事务内版本的列存在检查（审计 E1）：迁移在单事务内执行时，
// 本事务已 ALTER 的列必须被看到，否则幂等守卫失效触发 duplicate column。
// PRAGMA table_info 在事务内返回的是**未提交**的 schema 状态，满足要求。
func columnExistsInTx(tx *sql.Tx, table, col string) bool {
	rows, err := tx.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			continue
		}
		if name == col {
			return true
		}
	}
	return false
}

// ImportSessionsJSON 从导出的 JSON 字节恢复所有会话及其消息（配合 ExportSessionsJSON）。
// 导入前会清空当前数据库，因此仅在首次使用或用户明确确认时调用（对应 ch07 实用工具）。
// 前端需把明文 JSON 编码为 base64 再传入（Wails v3 []byte 绑定语义）。
func (s *SessionStore) ImportSessionsJSON(jsonData []byte) error {
	var imported []exportedSession
	if err := json.Unmarshal(jsonData, &imported); err != nil {
		return fmt.Errorf("解析导入 JSON 失败: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 清空现有数据（FTS 表、消息表、会话表）
	for _, q := range []string{"DELETE FROM messages_fts", "DELETE FROM messages", "DELETE FROM sessions"} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	// 保留工作区表；确保默认工作区存在。
	now := time.Now().UnixMilli()
	if _, err := tx.Exec(
		"INSERT OR IGNORE INTO workspaces (id, name, path, created_at, updated_at) VALUES (?, '默认工作区', '', ?, ?)",
		defaultWorkspaceID, now, now,
	); err != nil {
		return err
	}

	for _, ses := range imported {
		wsID := ses.Session.WorkspaceID
		if wsID == "" {
			wsID = defaultWorkspaceID
		}
		// 导入的会话可能归属当前库不存在的工作区：补建占位工作区，
		// 否则按工作区过滤的 UI 永远看不到这些会话（见 ANALYSIS.md §2 C3）。
		if wsID != defaultWorkspaceID {
			if _, err := tx.Exec(
				"INSERT OR IGNORE INTO workspaces (id, name, path, created_at, updated_at) VALUES (?, ?, '', ?, ?)",
				wsID, "导入工作区 "+wsID, now, now,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(
			"INSERT INTO sessions (id, title, pinned, workspace_id, archived, active_leaf_uid, plan_mode, parent_session_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			ses.Session.ID, ses.Session.Title, boolToInt(ses.Session.Pinned), wsID, boolToInt(ses.Session.Archived),
			// 活动叶子随导入恢复（P6 分支保真）：NULL 时回退线性行为。
			// 校验留空：引用不存在的 uid 会在 activeLeafUID 读出后被
			// activeBranch 的悬空叶子兜底（退回最后一条），不会崩。
			sql.NullString{String: ses.Session.ActiveLeafUID, Valid: ses.Session.ActiveLeafUID != ""},
			// 计划模式随导入恢复（A6）。P36 的教训：新增会话级状态必须
			// 同步导出/导入，否则状态静默丢失。
			boolToInt(ses.Session.PlanMode),
			// 父子关系随导入恢复（B2a）。
			sql.NullString{String: ses.Session.ParentSessionID, Valid: ses.Session.ParentSessionID != ""},
			ses.Session.CreatedAt, ses.Session.UpdatedAt,
		); err != nil {
			return err
		}
		for _, m := range ses.Messages {
			var attJSON any
			if len(m.Attachments) > 0 {
				if b, err := json.Marshal(m.Attachments); err == nil {
					attJSON = string(b)
				}
			}
			createdAt := m.CreatedAt
			if createdAt <= 0 {
				createdAt = now
			}
			// 树字段：导入的条目保留原 uid/parent/entry_type；
			// 旧版导出（无这些字段）时由 backfillEntryTree 在导入后线性补链。
			entryType := m.EntryType
			if entryType == "" {
				entryType = EntryMessage
			}
			var uid, parent any
			if m.UID != "" {
				uid = m.UID
			}
			if m.ParentID != "" {
				parent = m.ParentID
			}
			var repl any
			var targetID any
			if m.TargetID != "" {
				targetID = m.TargetID
			}
			if m.Replacement != nil {
				repl = *m.Replacement
			}
			// 工具改动 diff（P1-4）随消息保真导入。
			var diffsJSON any
			if len(m.Diffs) > 0 {
				if b, merr := json.Marshal(m.Diffs); merr == nil {
					diffsJSON = string(b)
				}
			}
			// token 计量（P0-4）随消息保真导入。
			var usageJSON any
			if m.Usage != nil {
				if b, uerr := json.Marshal(m.Usage); uerr == nil {
					usageJSON = string(b)
				}
			}
			res, err := tx.Exec(
				`INSERT INTO messages (session_id, uid, parent_id, entry_type, target_id, replacement,
				                       role, content, reasoning, attachments, diffs_json, usage_json, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				ses.Session.ID, uid, parent, entryType, targetID, repl,
				m.Role, m.Content, m.Reasoning, attJSON, diffsJSON, usageJSON, createdAt,
			)
			if err != nil {
				return err
			}
			// context_edit 条目自身不进入全文索引：它只改写**目标**在上下文中的内容，
			// 由 appendContextEdit 负责同步目标行的 FTS。导入时也按同样规则处理。
			if entryType == EntryContextEdit {
				continue
			}
			msgID, _ := res.LastInsertId()
			if _, err := tx.Exec(
				"INSERT INTO messages_fts(rowid, content, session_id, role) VALUES (?, ?, ?, ?)",
				msgID, m.Content, ses.Session.ID, m.Role,
			); err != nil {
				return err
			}
		}
		// D1：目标随导入恢复（审计 G1：与 plan_mode/parent_session_id 同一保真规则）。
		// armed 不恢复（进程本地——resume 动作重 arm，与 DSH 一致）。
		if ses.Goal != nil && ses.Goal.Objective != "" {
			maxRounds := ses.Goal.MaxRounds
			if maxRounds <= 0 {
				maxRounds = defaultMaxGoalRounds
			}
			if _, err := tx.Exec(
				`INSERT INTO session_goals (session_id, goal_id, objective, phase, blocked_code, blocked_reason, revision, rounds_done, max_rounds, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(session_id) DO UPDATE SET
				   goal_id=excluded.goal_id, objective=excluded.objective, phase=excluded.phase,
				   blocked_code=excluded.blocked_code, blocked_reason=excluded.blocked_reason,
				   revision=excluded.revision, rounds_done=excluded.rounds_done,
				   max_rounds=excluded.max_rounds, updated_at=excluded.updated_at`,
				ses.Session.ID, ses.Goal.GoalID, ses.Goal.Objective, ses.Goal.Phase,
				sql.NullString{String: ses.Goal.BlockedCode, Valid: ses.Goal.BlockedCode != ""},
				sql.NullString{String: ses.Goal.BlockedReason, Valid: ses.Goal.BlockedReason != ""},
				ses.Goal.Revision, ses.Goal.RoundsDone, maxRounds, now, now,
			); err != nil {
				return err
			}
		}
		// D7：交付物随导入恢复。
		if len(ses.Deliverables) > 0 {
			if b, derr := json.Marshal(ses.Deliverables); derr == nil {
				if _, err := tx.Exec(
					`INSERT INTO session_deliverables (session_id, items_json, updated_at) VALUES (?, ?, ?)
					 ON CONFLICT(session_id) DO UPDATE SET items_json=excluded.items_json, updated_at=excluded.updated_at`,
					ses.Session.ID, string(b), now,
				); err != nil {
					return err
				}
			}
		}
	}
	// 导入完成后统一重建 FTS 中「被 context_edit 改写/省略」的目标，
	// 并保证没有 uid 的旧数据被补链（与 NewSessionStore 同一套逻辑）。
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := backfillEntryTree(s.db); err != nil {
		return err
	}
	return s.resyncFTSFromEdits()
}

// AppendMessage 向会话追加一条消息，并刷新会话更新时间（用于侧边栏排序）。
// autoTitle：当为 true 且当前标题为默认值时，用内容前若干字自动命名。
//
// 插入消息与更新会表在同一事务（BEGIN/COMMIT）中完成，保证原子性；
// WAL 日志确保崩溃后数据可恢复。B+ 索引使消息查询从 O(N) 降至 O(log N)。
// 遇到 SQLITE_BUSY 时自动重试整个事务（对应 ch02 并发控制、ch06 事务隔离）。
func (s *SessionStore) AppendMessage(sessionID, role, content, reasoning string, autoTitle bool) error {
	return s.AppendMessageWithAttachments(sessionID, role, content, reasoning, nil, autoTitle)
}

// AppendMessageWithAttachments 追加一条带附件（多模态）的消息。
func (s *SessionStore) AppendMessageWithAttachments(sessionID, role, content, reasoning string, attachments []MessageAttachment, autoTitle bool) error {
	return s.AppendMessageFull(sessionID, role, content, reasoning, attachments, nil, nil, autoTitle)
}

// AppendMessageFull 追加一条完整消息：附件 + 工具改动 diff + token 计量（P1-4/P0-4）。
// 空的 attachments/diffs/usage 会被存为 NULL，不额外占用空间。
func (s *SessionStore) AppendMessageFull(sessionID, role, content, reasoning string, attachments []MessageAttachment, diffs []ToolDiff, usage *usageInfo, autoTitle bool) error {
	return s.withBusyRetry(func() error {
		return s.appendMessageTx(sessionID, role, content, reasoning, attachments, diffs, usage, autoTitle)
	})
}

// AppendMessageWithDiffs 追加一条带 diff（无附件）的消息（Wails 绑定用）。
func (s *SessionStore) AppendMessageWithDiffs(sessionID, role, content, reasoning string, diffs []ToolDiff, autoTitle bool) error {
	return s.AppendMessageFull(sessionID, role, content, reasoning, nil, diffs, nil, autoTitle)
}

// AppendMessageWithUsage 追加一条带 token 计量的助手消息（P0-4）。
func (s *SessionStore) AppendMessageWithUsage(sessionID, role, content, reasoning string, usage *usageInfo, autoTitle bool) error {
	return s.AppendMessageFull(sessionID, role, content, reasoning, nil, nil, usage, autoTitle)
}

func (s *SessionStore) appendMessageTx(sessionID, role, content, reasoning string, attachments []MessageAttachment, diffs []ToolDiff, usage *usageInfo, autoTitle bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	err = s.doAppendMessage(tx, sessionID, role, content, reasoning, attachments, diffs, usage, autoTitle)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SessionStore) doAppendMessage(tx *sql.Tx, sessionID, role, content, reasoning string, attachments []MessageAttachment, diffs []ToolDiff, usage *usageInfo, autoTitle bool) error {
	// 读取当前标题，决定是否自动命名
	var title string
	if err := tx.QueryRow("SELECT title FROM sessions WHERE id=?", sessionID).Scan(&title); err != nil {
		return err
	}

	now := time.Now().UnixMilli()
	newTitle := title
	if autoTitle && (title == "新对话" || title == "") {
		newTitle = content
		r := []rune(newTitle)
		if len(r) > 18 {
			newTitle = string(r[:18]) + "…"
		}
	}

	var attJSON any
	if len(attachments) > 0 {
		b, err := json.Marshal(attachments)
		if err != nil {
			return err
		}
		attJSON = string(b)
	}
	// 工具改动 diff（P1-4）：随消息持久化，重启后仍可评审。
	var diffsJSON any
	if len(diffs) > 0 {
		b, err := json.Marshal(diffs)
		if err != nil {
			return err
		}
		diffsJSON = string(b)
	}
	// 每请求 token 计量（P0-4）：随消息持久化。
	var usageJSON any
	if usage != nil {
		if b, err := json.Marshal(usage); err == nil {
			usageJSON = string(b)
		}
	}
	// 树字段：uid 为条目标识，parent 指向当前**活动叶子**（分支后即所选叶子）。
	uid, err := genID()
	if err != nil {
		return err
	}
	parent, err := activeLeafUID(tx, sessionID)
	if err != nil {
		return err
	}
	res, err := tx.Exec(
		`INSERT INTO messages (session_id, uid, parent_id, entry_type, role, content, reasoning, attachments, diffs_json, usage_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, uid, parent, EntryMessage, role, content, reasoning, attJSON, diffsJSON, usageJSON, now,
	)
	if err != nil {
		return err
	}
	msgID, _ := res.LastInsertId()
	if _, err := tx.Exec(
		"INSERT INTO messages_fts(rowid, content, session_id, role) VALUES (?, ?, ?, ?)",
		msgID, content, sessionID, role,
	); err != nil {
		return err
	}
	// 活动叶子随消息推进（P6 分支）：否则下一条消息会挂在同一个父上，
	// 把「继续对话」变成「制造兄弟节点」。
	if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=? WHERE id=?", uid, sessionID); err != nil {
		return err
	}
	if newTitle != title {
		if _, err := tx.Exec("UPDATE sessions SET title=?, updated_at=? WHERE id=?", newTitle, now, sessionID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", now, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// BatchAppendMessage 批量向会话追加多条消息，在单个事务中完成。
// 相比单条 AppendMessage 的 N 次事务，批量写入仅需 1 次事务提交，
// 显著减少 fsync 和事务开销（对应 ch06 事务/并发控制、ch05 存储管理）。
// messages 元素为 (role, content, reasoning, autoTitle) 元组。
func (s *SessionStore) BatchAppendMessage(sessionID string, messages [][4]string) error {
	return s.withBusyRetry(func() error {
		return s.batchAppendMessageTx(sessionID, messages)
	})
}

func (s *SessionStore) batchAppendMessageTx(sessionID string, messages [][4]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	err = s.doBatchAppendMessage(tx, sessionID, messages)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SessionStore) doBatchAppendMessage(tx *sql.Tx, sessionID string, messages [][4]string) error {
	// 读取当前标题，决定是否自动命名（仅首条消息可能触发）
	var title string
	if err := tx.QueryRow("SELECT title FROM sessions WHERE id=?", sessionID).Scan(&title); err != nil {
		return err
	}

	now := time.Now().UnixMilli()
	newTitle := title
	first := true
	// 批量写入的活动叶子推进：逐条挂在前一条之下，最后一条成为新的活动叶子。
	lastUID := ""

	// 预编译插入语句，减少解析开销。
	// P0-1：带树字段（uid/parent_id/entry_type），保证批量写入也维持 parent 链。
	msgStmt, err := tx.Prepare(
		`INSERT INTO messages (session_id, uid, parent_id, entry_type, role, content, reasoning, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return err
	}
	defer msgStmt.Close()

	ftsStmt, err := tx.Prepare(
		"INSERT INTO messages_fts(rowid, content, session_id, role) VALUES (?, ?, ?, ?)",
	)
	if err != nil {
		return err
	}
	defer ftsStmt.Close()

	for _, m := range messages {
		role, content, reasoning, autoTitle := m[0], m[1], m[2], m[3]

		// 仅首条消息且 autoTitle 时自动命名
		if first && autoTitle == "true" && (title == "新对话" || title == "") {
			newTitle = content
			r := []rune(newTitle)
			if len(r) > 18 {
				newTitle = string(r[:18]) + "…"
			}
		}
		first = false

		uid, err := genID()
		if err != nil {
			return err
		}
		parent, err := activeLeafUID(tx, sessionID)
		if err != nil {
			return err
		}
		res, err := msgStmt.Exec(sessionID, uid, parent, EntryMessage, role, content, reasoning, now)
		if err != nil {
			return err
		}
		msgID, _ := res.LastInsertId()
		if _, err := ftsStmt.Exec(msgID, content, sessionID, role); err != nil {
			return err
		}
		lastUID = uid
	}

	// 活动叶子随消息推进（P6 分支）——批量写入同理，否则后续消息全挂在同一父上。
	if lastUID != "" {
		if _, err := tx.Exec("UPDATE sessions SET active_leaf_uid=? WHERE id=?", lastUID, sessionID); err != nil {
			return err
		}
	}

	// 仅更新一次会话元信息（标题和更新时间）
	if newTitle != title {
		if _, err := tx.Exec("UPDATE sessions SET title=?, updated_at=? WHERE id=?", newTitle, now, sessionID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec("UPDATE sessions SET updated_at=? WHERE id=?", now, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// SearchResult 跨会话全文搜索的单条结果。
type SearchResult struct {
	SessionID    string  `json:"sessionId"`
	SessionTitle string  `json:"sessionTitle"`
	Role         string  `json:"role"`
	Content      string  `json:"content"`
	Reasoning    string  `json:"reasoning"`
	Snippet      string  `json:"snippet"` // 搜索关键词上下文片段
	Rank         float64 `json:"rank"`    // bm25 相关性分数，越小越相关
}

// SearchMessages 在所有会话的消息正文中全文检索，返回按相关性排序的结果。
// 查询 >= 3 字符（按 rune）走 FTS5 trigram 索引（支持中英文子串匹配，对应 ch04 索引化搜索）；
// 更短查询（如中文 2 字词"模型"）无法形成 trigram，回退 LIKE 全扫（桌面数据量小，仍快）。
// limit 限制返回条数；offset 跳过条数，用于分页。
func (s *SessionStore) SearchMessages(query string, limit, offset int) ([]SearchResult, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(trimmed) < 3 {
		return s.searchMessagesLike(trimmed, limit, offset)
	}
	return s.searchMessagesFTS(trimmed, limit, offset)
}

// ftsQuery 把用户输入转义为合法的 FTS5 MATCH 字符串。
// FTS5 的 MATCH 语法里 `"`、`*`、`AND`、`OR`、`-`、`(` 都是元字符，
// 直接拼用户查询会触发 "fts5: syntax error"，前端随即静默降级为本地搜索，
// 用户看到不完整结果却不知情（见 ANALYSIS.md §2 C4）。
// 方案：整体加双引号作短语查询，内部双引号双写转义，保留 trigram 子串能力。
func ftsQuery(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

// likePattern 转义 LIKE 的 % 与 _ 通配符（配合 ESCAPE '\'）。
func likePattern(q string) string {
	q = strings.ReplaceAll(q, `\`, `\\`)
	q = strings.ReplaceAll(q, `%`, `\%`)
	q = strings.ReplaceAll(q, `_`, `\_`)
	return "%" + q + "%"
}

// searchMessagesFTS 走 FTS5 trigram 索引（>= 3 字符）。
//
// content 取自投影（projectSessionContent）而非 m.content：编辑过的消息
// 在 FTS 里是**新内容**，但原始行仍是旧内容，直接 SELECT m.content 会返回旧文本。
func (s *SessionStore) searchMessagesFTS(query string, limit, offset int) ([]SearchResult, error) {
	rows, err := s.db.Query(`
		SELECT m.session_id, s.title, m.role, m.id, m.reasoning,
		       bm25(messages_fts) AS rank
		FROM messages_fts
		JOIN messages m ON m.id = messages_fts.rowid
		JOIN sessions s ON s.id = m.session_id AND s.archived = 0
		WHERE messages_fts MATCH ?
		ORDER BY rank
		LIMIT ? OFFSET ?
	`, ftsQuery(query), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rawHit struct {
		sessionID string
		title     string
		role      string
		id        int64
		reasoning string
		rank      float64
	}
	var hits []rawHit
	for rows.Next() {
		var h rawHit
		if err := rows.Scan(&h.sessionID, &h.title, &h.role, &h.id, &h.reasoning, &h.rank); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 会话级投影缓存，避免同一会话的多条命中重复加载条目。
	type proj struct {
		content map[int64]string
		visible map[int64]bool
	}
	cache := make(map[string]proj)
	results := make([]SearchResult, 0, len(hits))
	for _, h := range hits {
		p, ok := cache[h.sessionID]
		if !ok {
			content, visible, err := s.projectSessionContent(h.sessionID)
			if err != nil {
				return nil, err
			}
			p = proj{content: content, visible: visible}
			cache[h.sessionID] = p
		}
		if !p.visible[h.id] {
			continue
		}
		eff := p.content[h.id]
		// 投影复检（审计 B7，2026-11-16）：FTS 命中的是**原始内容**——跨分支编辑后
		// 该消息在当前分支的投影可能已不含查询词（FTS 索引不随 SetActiveLeaf 重同步）。
		// 与 LIKE 路径同源：投影不含查询词 → 不算命中；snippet 也基于投影内容生成。
		if !strings.Contains(strings.ToLower(eff), strings.ToLower(query)) {
			continue
		}
		results = append(results, SearchResult{
			SessionID:    h.sessionID,
			SessionTitle: h.title,
			Role:         h.role,
			Content:      eff,
			Reasoning:    h.reasoning,
			Snippet:      makeSnippet(eff, query),
			Rank:         h.rank,
		})
	}
	return results, nil
}

// searchMessagesLike 回退 LIKE 全扫（< 3 字符），支持任意长度与 ASCII 大小写不敏感。
// 无 FTS bm25 排序，按消息 id 倒序（最新优先），Rank 置 0。
//
// 与 FTS 路径同源：SQL 只做「原始内容」的粗筛，随后按投影**重新判定**
// （被省略的消息剔除、内容用替换后的文本、snippet 也基于投影内容生成）。
func (s *SessionStore) searchMessagesLike(query string, limit, offset int) ([]SearchResult, error) {
	rows, err := s.db.Query(`
		SELECT m.session_id, s.title, m.role, m.id, m.reasoning
		FROM messages m
		JOIN sessions s ON s.id = m.session_id AND s.archived = 0
		WHERE m.entry_type='message' AND m.content LIKE ? ESCAPE '\'
		ORDER BY m.id DESC
		LIMIT ? OFFSET ?
	`, likePattern(query), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rawHit struct {
		sessionID string
		title     string
		role      string
		id        int64
		reasoning string
	}
	var hits []rawHit
	for rows.Next() {
		var h rawHit
		if err := rows.Scan(&h.sessionID, &h.title, &h.role, &h.id, &h.reasoning); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	lower := strings.ToLower(query)
	results := make([]SearchResult, 0, len(hits))
	for _, h := range hits {
		content, visible, err := s.projectSessionContent(h.sessionID)
		if err != nil {
			return nil, err
		}
		if !visible[h.id] {
			continue
		}
		eff := content[h.id]
		// 投影后可能已不含查询词（例如被替换成别的内容）→ 不算命中。
		if !strings.Contains(strings.ToLower(eff), lower) {
			continue
		}
		results = append(results, SearchResult{
			SessionID:    h.sessionID,
			SessionTitle: h.title,
			Role:         h.role,
			Content:      eff,
			Reasoning:    h.reasoning,
			Snippet:      makeSnippet(eff, query),
			Rank:         0,
		})
	}
	return results, nil
}

// makeSnippet 生成关键词上下文片段并高亮匹配词（LIKE 路径无 FTS snippet，手工提取）。
// 大小写不敏感匹配，与 SQLite LIKE 的 ASCII 大小写不敏感语义一致。
func makeSnippet(content, query string) string {
	idx := strings.Index(strings.ToLower(content), strings.ToLower(query))
	if idx < 0 {
		return content
	}
	start := idx - 20
	if start < 0 {
		start = 0
	}
	end := idx + len(query) + 40
	if end > len(content) {
		end = len(content)
	}
	s := content[start:end]
	s = strings.Replace(s, query, "<b>"+query+"</b>", 1)
	if start > 0 {
		return "…" + s + "…"
	}
	return s + "…"
}

// SearchMessagesCount 返回匹配查询的消息总数，用于前端分页 UI。
//
// 两条路径都必须与**投影**一致，否则分页总数与实际结果条数不符：
//   - >=3 字符：FTS 索引已按投影维护，直接计数即可
//   - <3 字符：SQL 只粗筛，随后按投影重新判定（剔除省略、内容用替换后的文本）
func (s *SessionStore) SearchMessagesCount(query string) (int, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return 0, nil
	}
	if utf8.RuneCountInString(trimmed) < 3 {
		rows, err := s.db.Query(`
			SELECT m.session_id, m.id
			FROM messages m
			JOIN sessions s ON s.id = m.session_id AND s.archived = 0
			WHERE m.entry_type='message' AND m.content LIKE ? ESCAPE '\'`,
			likePattern(trimmed))
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		lower := strings.ToLower(trimmed)
		cache := make(map[string]map[int64]string)
		visibleCache := make(map[string]map[int64]bool)
		count := 0
		for rows.Next() {
			var sid string
			var id int64
			if err := rows.Scan(&sid, &id); err != nil {
				return 0, err
			}
			content, ok := cache[sid]
			if !ok {
				c, v, err := s.projectSessionContent(sid)
				if err != nil {
					return 0, err
				}
				cache[sid] = c
				visibleCache[sid] = v
				content = c
			}
			if !visibleCache[sid][id] {
				continue
			}
			if strings.Contains(strings.ToLower(content[id]), lower) {
				count++
			}
		}
		return count, rows.Err()
	}
	var count int
	// >=3 字符：FTS 粗筛 + 投影复检（审计 B7，2026-11-16，与 searchMessagesFTS 同源）：
	// FTS 索引不随 SetActiveLeaf 重同步，跨分支编辑后索引内容可能与投影不一致，
	// 直接 COUNT 会让分页总数虚高。
	rows, err := s.db.Query(`
		SELECT m.session_id, m.id
		FROM messages_fts
		JOIN messages m ON m.id = messages_fts.rowid
		JOIN sessions s ON s.id = m.session_id AND s.archived = 0
		WHERE messages_fts MATCH ?`,
		ftsQuery(trimmed))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	lower := strings.ToLower(trimmed)
	cache := make(map[string]map[int64]string)
	visibleCache := make(map[string]map[int64]bool)
	for rows.Next() {
		var sid string
		var id int64
		if err := rows.Scan(&sid, &id); err != nil {
			return 0, err
		}
		content, ok := cache[sid]
		if !ok {
			c, v, err := s.projectSessionContent(sid)
			if err != nil {
				return 0, err
			}
			cache[sid] = c
			visibleCache[sid] = v
			content = c
		}
		if !visibleCache[sid][id] {
			continue
		}
		if strings.Contains(strings.ToLower(content[id]), lower) {
			count++
		}
	}
	return count, rows.Err()
}

// genID 生成进程内唯一的会话 ID。
func genID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%x", time.Now().UnixNano(), buf), nil
}

// readLegacySession 读取旧格式会话文件（<id>.json），用于一次性迁移。
func readLegacySession(path string) (sessionFile, error) {
	var sf sessionFile
	data, err := os.ReadFile(path)
	if err != nil {
		return sf, err
	}
	if err := json.Unmarshal(data, &sf); err != nil {
		return sf, err
	}
	return sf, nil
}

// sessionFile 旧格式会话结构（迁移时使用）。
type sessionFile struct {
	Session  Session         `json:"session"`
	Messages []StoredMessage `json:"messages"`
}

// migrateLegacyJSON 将旧版 JSON 格式（<id>.json）一次性迁移到 SQLite。
// 仅在 sessions 表为空且存在旧 JSON 文件时执行，避免重复迁移。
//
// 破坏顺序（审计 A6，2026-11-13）：**先提交、后删源文件，逐文件原子**。
// 旧实现在事务内逐文件 os.Remove 且吞掉插入错误——commit 失败时源文件已删、
// 数据未落（纯数据丢失）；插入失败也会继续走到 os.Remove（同样丢失）。
// 现在：**每个文件一个事务**——该文件要么整体入库、要么整体跳过（源文件保留）；
// **commit 成功后才 os.Remove 源文件**。
//
// 注意「成功后删除」而不是「成功后改名 .migrated」（2026-11-13 火绒误报实测）：
// 批量把数据文件改名成新扩展名是勒索行为启发式的经典特征（会触发
// ADV:Ransom/Genalocker.A 并终止进程）；删除语义与修复前的产品行为一致。
// 单文件失败（如会话 ID 重复、约束冲突）不阻断其它文件的迁移，只记日志。
func (s *SessionStore) migrateLegacyJSON() error {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil // 已有数据，无需迁移
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		p := filepath.Join(s.dir, entry.Name())
		sf, err := readLegacySession(p)
		if err != nil {
			// 损坏文件跳过并留档——源文件不动，可人工排查。
			log.Printf("旧版 JSON 迁移：跳过无法解析的文件 %s: %v", entry.Name(), err)
			continue
		}
		if err := s.migrateOneLegacyJSON(p, sf); err != nil {
			log.Printf("旧版 JSON 迁移：%s 未迁入，源文件保留待人工处理: %v", entry.Name(), err)
		}
	}
	return nil
}

// migrateOneLegacyJSON 单个旧格式文件的事务化迁移（审计 A6）。
// 任一插入错误 → 整体回滚 → 源文件原样保留；commit 成功后才删除源文件。
func (s *SessionStore) migrateOneLegacyJSON(path string, sf sessionFile) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		"INSERT INTO sessions (id, title, pinned, workspace_id, archived, created_at, updated_at) VALUES (?, ?, ?, ?, 0, ?, ?)",
		sf.Session.ID, sf.Session.Title, boolToInt(sf.Session.Pinned), defaultWorkspaceID, sf.Session.CreatedAt, sf.Session.UpdatedAt,
	); err != nil {
		return fmt.Errorf("写入会话行 %s: %w", sf.Session.ID, err)
	}
	for _, m := range sf.Messages {
		if _, err := tx.Exec(
			"INSERT INTO messages (session_id, role, content, reasoning, created_at) VALUES (?, ?, ?, ?, ?)",
			sf.Session.ID, m.Role, m.Content, m.Reasoning, time.Now().UnixMilli(),
		); err != nil {
			return fmt.Errorf("写入消息行: %w", err)
		}
	}
	// 将该会话的消息同步到全文索引（与主表写入同事务，见 DATABASE.md 事务原子性）。
	if _, err := tx.Exec(
		"INSERT INTO messages_fts(rowid, content, session_id, role) SELECT id, content, session_id, role FROM messages WHERE session_id = ?",
		sf.Session.ID,
	); err != nil {
		return fmt.Errorf("同步全文索引: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// commit 成功后才动源文件：删除（数据已在库中；下次启动 sessions 非空
	// 会跳过迁移，不会重复导入）。
	if err := os.Remove(path); err != nil {
		log.Printf("旧版 JSON 迁移：源文件删除失败（数据已入库，文件保留原处）%s: %v", filepath.Base(path), err)
	}
	return nil
}

// boolToInt 将 bool 转为 SQLite 存储的 0/1。
func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sortSessions 已由 SQLite ORDER BY 完成，保留为空函数以避免其他引用编译错误。
func sortSessions(sessions []Session) {
	sort.SliceStable(sessions, func(i, j int) bool {
		if sessions[i].Pinned != sessions[j].Pinned {
			return sessions[i].Pinned
		}
		if sessions[i].UpdatedAt != sessions[j].UpdatedAt {
			return sessions[i].UpdatedAt > sessions[j].UpdatedAt
		}
		if sessions[i].CreatedAt != sessions[j].CreatedAt {
			return sessions[i].CreatedAt > sessions[j].CreatedAt
		}
		return sessions[i].ID > sessions[j].ID
	})
}
