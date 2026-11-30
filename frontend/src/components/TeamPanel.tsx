// TeamPanel agent 团队进度面板（B2b）。
//
// 数据来源：Go 端内存注册表（ChatService.ListTeams / TeamStatus）。
// 打开会话时拉取，team:settled 事件到达时刷新（与 TodoPanel 同一模式）。
//
// 设计要点：
//   - 只读展示：团队由模型创建/取消，用户不改（改了会与模型认知不一致）。
//   - **bounded**：只列最近 3 个团队、每队最多显示成员状态摘要，不塞全文。
//   - 空列表不渲染（避免长期占屏）。
export interface TeamView {
  teamId: string
  goal: string
  state: string
  memberCount: number
  createdAt: number
  settledAt: number
}

const STATE_META: Record<string, { mark: string; label: string }> = {
  running: { mark: '◐', label: '运行中' },
  done: { mark: '☑', label: '全部完成' },
  partial: { mark: '⚠', label: '部分完成' },
  cancelled: { mark: '✕', label: '已取消' },
}

interface TeamPanelProps {
  teams: TeamView[]
}

export default function TeamPanel({ teams }: TeamPanelProps) {
  if (!teams || teams.length === 0) return null
  // 最近 3 个（ListTeams 已按创建顺序，取末尾并反转）
  const recent = [...teams].slice(-3).reverse()

  return (
    <div className="team-panel" role="region" aria-label="Agent 团队">
      <div className="team-head">
        <span className="team-title">⧉ Agent 团队</span>
        <span className="team-count">{teams.length} 个</span>
      </div>
      <ul className="team-list">
        {recent.map((t) => {
          const meta = STATE_META[t.state] ?? STATE_META.running
          return (
            <li key={t.teamId} className={`team-item ${t.state}`}>
              <span className="team-mark">{meta.mark}</span>
              <span className="team-goal" title={t.goal}>{t.goal || '(无目标)'}</span>
              <span className="team-meta">
                {t.memberCount} 人 · {meta.label}
              </span>
            </li>
          )
        })}
      </ul>
    </div>
  )
}
