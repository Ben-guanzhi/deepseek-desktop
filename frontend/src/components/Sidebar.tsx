import type { UISession, UIWorkspace } from '../types'

interface SidebarProps {
  sessions: UISession[]
  currentID: string | null
  // 正在后台生成的会话 ID（P4 并行多会话）
  runningSessions?: string[]
  workspaces: UIWorkspace[]
  currentWorkspaceID: string | null
  showArchived: boolean
  searchTerm: string
  editingId: string | null
  editText: string
  exportingSession: string | null
  streaming: boolean

  onNewChat: () => void
  onSearchTermChange: (value: string) => void
  onSwitchWorkspace: (id: string) => void
  onCreateWorkspace: () => void
  onRenameWorkspace: () => void
  onDeleteWorkspace: () => void
  onToggleArchived: () => void
  onSelectSession: (id: string) => void
  onStartEdit: (session: UISession) => void
  onEditTextChange: (value: string) => void
  onCommitEdit: () => void
  onCancelEdit: () => void
  onSetPinned: (id: string, pinned: boolean) => void
  onArchiveSession: (id: string, archived: boolean) => void
  onExportSession: (id: string, title: string) => void
  onDeleteSession: (id: string) => void
}

// Sidebar 左侧栏：工作区切换 + 会话列表 + 会话级操作。
export default function Sidebar({
  sessions,
  currentID,
  runningSessions,
  workspaces,
  currentWorkspaceID,
  showArchived,
  searchTerm,
  editingId,
  editText,
  exportingSession,
  streaming,
  onNewChat,
  onSearchTermChange,
  onSwitchWorkspace,
  onCreateWorkspace,
  onRenameWorkspace,
  onDeleteWorkspace,
  onToggleArchived,
  onSelectSession,
  onStartEdit,
  onEditTextChange,
  onCommitEdit,
  onCancelEdit,
  onSetPinned,
  onArchiveSession,
  onExportSession,
  onDeleteSession,
}: SidebarProps) {
  return (
    <aside className="sidebar">
      <div className="sidebar-head">
        {/*
          P4：流式中**允许**新建会话（后端 RunRegistry 按会话隔离，前端 streamsRef
          按会话缓冲）。此前这里是 disabled={streaming}，与已去掉守卫的 newChat
          处理器自相矛盾——UI 层仍然堵死「A 运行中开 B」这条 P4 核心能力。
        */}
        <button className="new-chat-btn" onClick={onNewChat}>+ 新建对话</button>
        <input
          className="search-input"
          placeholder="搜索会话… (Ctrl+K)"
          aria-label="搜索会话"
          value={searchTerm}
          onChange={(e) => onSearchTermChange(e.target.value)}
        />
      </div>
      {/* ── 工作区导航（参考 DSH workspace 模型）── */}
      <div className="workspace-bar">
        <select
          className="workspace-select"
          value={currentWorkspaceID ?? ''}
          onChange={(e) => onSwitchWorkspace(e.target.value)}
          title="切换工作区"
        >
          {workspaces.map((w) => (
            <option key={w.id} value={w.id}>{w.name}{w.path ? `（${w.path}）` : ''}（{w.sessionCount}）</option>
          ))}
        </select>
        <button className="session-btn" title="新建工作区" aria-label="新建工作区" onClick={onCreateWorkspace}>＋</button>
        <button className="session-btn" title="重命名工作区" aria-label="重命名工作区" onClick={onRenameWorkspace}>✎</button>
        <button className="session-btn" title="删除工作区" aria-label="删除工作区" onClick={onDeleteWorkspace}>🗑</button>
        <button
          className={`session-btn ${showArchived ? 'active' : ''}`}
          title={showArchived ? '显示活动会话' : '查看归档会话'}
          aria-label={showArchived ? '显示活动会话' : '查看归档会话'}
          onClick={onToggleArchived}
        >📁</button>
      </div>
      <div className="session-list">
        {sessions.map((s) => (
          <div
            key={s.id}
            className={`session-item ${s.id === currentID ? 'active' : ''} ${s.pinned ? 'pinned' : ''} ${s.archived ? 'archived' : ''}`}
            onClick={() => editingId !== s.id && onSelectSession(s.id)}
          >
            {editingId === s.id ? (
              <input
                className="rename-input"
                autoFocus
                value={editText}
                onChange={(e) => onEditTextChange(e.target.value)}
                onBlur={onCommitEdit}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') onCommitEdit()
                  if (e.key === 'Escape') onCancelEdit()
                }}
                onClick={(e) => e.stopPropagation()}
              />
            ) : (
              <span
                className="session-title"
                onDoubleClick={(e) => { e.stopPropagation(); onStartEdit(s) }}
              >{s.title || '新对话'}</span>
            )}
            {/* B2a：后台子代理会话带 ↳ 徽标，父会话 ID 见 title 提示 */}
            {s.parentSessionId && (
              <span className="session-subagent-badge" title={`后台子代理 · 父会话 ${s.parentSessionId}`}>↳</span>
            )}
            {/* P4：后台仍在生成的会话显示「运行中」徽标 */}
            {runningSessions?.includes(s.id) && (
              <span className="session-running" title="该会话正在后台生成回复">运行中</span>
            )}
            <div className="session-actions">
              <button
                className={`session-btn ${s.pinned ? 'active' : ''}`}
                title={s.pinned ? '取消置顶' : '置顶'}
                onClick={(e) => { e.stopPropagation(); onSetPinned(s.id, !s.pinned) }}
              >📌</button>
              <button
                className={`session-btn ${s.archived ? 'active' : ''}`}
                title={s.archived ? '取消归档' : '归档'}
                onClick={(e) => { e.stopPropagation(); onArchiveSession(s.id, !s.archived) }}
              >🗃</button>
              <button
                className="session-btn"
                title="重命名"
                onClick={(e) => { e.stopPropagation(); onStartEdit(s) }}
              >✎</button>
              <button
                className="session-btn"
                title="导出会话"
                onClick={(e) => { e.stopPropagation(); onExportSession(s.id, s.title) }}
                disabled={exportingSession === s.id}
              >
                {exportingSession === s.id ? '导出中…' : '↓'}
              </button>
              <button
                className="session-del"
                title="删除会话"
                onClick={(e) => { e.stopPropagation(); onDeleteSession(s.id) }}
              >×</button>
            </div>
          </div>
        ))}
        {sessions.length === 0 && (
          <div className="session-empty">{searchTerm ? '无匹配会话' : showArchived ? '没有归档会话' : '还没有会话，点上方新建'}</div>
        )}
      </div>
    </aside>
  )
}
