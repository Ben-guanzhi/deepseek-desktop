// GoalBar 目标横条（D1，对齐 DSH `dsh-client-ui-goal` 的 GoalBar 形态）：
// 目标 active 时停靠在 composer 上方，显示目标内容、轮次进度与操作按钮。
//
// 数据来源：session_goals 表（后端 SessionStore.GetGoal / UpdateGoal）。
// 操作语义（对齐 DSH）：pause 暂停续跑、resume 恢复、clear 删除；
// complete/blocked 由**模型**驱动（用户只读）——与 todo 的「模型独占」同理。
//
// revision CAS：每次操作前用当前显示的 goal.revision——过期会被后端拒绝，
// 用户重开面板即拿到最新值。

import { useEffect, useState } from 'react'
// 审计 C5：小写（Go 侧未导出）类型从 models.js 直取
import { SessionStore } from '../../bindings/deepseek-desktop'
import type { Goal } from '../../bindings/deepseek-desktop/models'

interface GoalBarProps {
  sessionID: string
  // 会话切换 / settled 后由 App 触发刷新
  refreshKey: number
}

const PHASE_META: Record<string, { mark: string; label: string }> = {
  active: { mark: '🎯', label: '目标进行中' },
  paused: { mark: '⏸', label: '已暂停' },
  blocked: { mark: '⛔', label: '已阻塞' },
  complete: { mark: '✅', label: '已完成' },
}

export default function GoalBar({ sessionID, refreshKey }: GoalBarProps) {
  const [goal, setGoal] = useState<Goal | null>(null)
  const [busy, setBusy] = useState(false)
  const [expanded, setExpanded] = useState(false)

  useEffect(() => {
    if (!sessionID) { setGoal(null); return }
    let alive = true
    SessionStore.GetGoal(sessionID)
      .then((g) => { if (alive) setGoal((g ?? null) as Goal | null) })
      .catch(() => { if (alive) setGoal(null) })
    return () => { alive = false }
  }, [sessionID, refreshKey])

  if (!goal || !sessionID) return null

  const act = async (action: string) => {
    if (busy) return
    setBusy(true)
    try {
      await SessionStore.UpdateGoal(
        sessionID, goal.goalId, action, goal.revision,
        '', 0, goal.blockedCode ?? '', goal.blockedReason ?? '',
      )
      const g = await SessionStore.GetGoal(sessionID)
      setGoal((g ?? null) as Goal | null)
    } catch (e) {
      console.error('goal action failed', e)
    } finally {
      setBusy(false)
    }
  }

  const meta = PHASE_META[goal.phase] ?? PHASE_META.active
  const pct = goal.maxRounds > 0 ? Math.min(100, Math.round((goal.roundsDone / goal.maxRounds) * 100)) : 0

  return (
    <div className="goal-bar" role="region" aria-label="会话目标">
      <div className="goal-head">
        <span className="goal-mark" aria-hidden="true">{meta.mark}</span>
        <button
          className="goal-objective"
          title={goal.phase === 'blocked' ? `${goal.blockedCode}: ${goal.blockedReason}` : goal.objective}
          onClick={() => setExpanded((v) => !v)}
        >
          <span className="goal-label">{meta.label}</span>
          <span className="goal-text">{goal.objective}</span>
          <span className="goal-rounds">{goal.roundsDone}/{goal.maxRounds} 轮</span>
        </button>
        <div className="goal-actions">
          {goal.phase === 'active' && (
            <button className="goal-act" disabled={busy} onClick={() => act('pause')} title="暂停自动续跑">⏸</button>
          )}
          {(goal.phase === 'paused' || goal.phase === 'blocked') && (
            <button className="goal-act" disabled={busy} onClick={() => act('resume')} title="恢复自动续跑（上限有余量时）">▶</button>
          )}
          <button className="goal-act goal-act-danger" disabled={busy} onClick={() => act('clear')} title="删除目标">✕</button>
        </div>
      </div>
      {goal.phase === 'active' && (
        <div className="goal-progress" aria-hidden="true">
          <div className="goal-progress-fill" style={{ width: `${pct}%` }} />
        </div>
      )}
      {expanded && (
        <div className="goal-detail">
          <div>状态：{meta.label}（revision {goal.revision}）</div>
          {goal.phase === 'blocked' && (
            <div className="goal-blocked">阻塞码 {goal.blockedCode || '（未指定）'}：{goal.blockedReason}</div>
          )}
          <div className="goal-hint">目标由模型维护：完成时模型会调用 update_goal(complete)；阻塞时显示阻塞原因。你可暂停/恢复/删除。</div>
        </div>
      )}
    </div>
  )
}
