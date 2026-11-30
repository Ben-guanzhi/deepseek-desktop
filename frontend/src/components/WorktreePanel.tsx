import { useCallback, useEffect, useState } from 'react'
import { ChatService } from '../../bindings/deepseek-desktop'
import type { WorktreeInfo, WorktreeChanges, WorktreeStatus } from '../../bindings/deepseek-desktop'
import useEscapeClose from '../useEscapeClose'

// WorktreePanel Git worktree 隔离面板（ROADMAP P5-4）。
//
// 语义（对齐 OpenCode 的 worktree 隔离）：
//   - 启用后，当前会话的**工具工作根**切换到该会话独占的 Git worktree，
//     与其它并行会话的改动物理隔离，互不覆盖；
//   - agent 在隔离区里的改动**不会**出现在用户的工作区目录里，
//     必须经用户审阅 → 提交 → 合并三步才回到基线分支；
//   - 未启用 / 非 Git 仓库 / 空仓库时**自动降级**为「不隔离」，
//     行为与 P5-4 之前完全一致（面板会说明原因）。
export interface WorktreePanelProps {
  sessionID: string
  workspacePath: string
  onNotify: (msg: string) => void
  onClose: () => void
}

export default function WorktreePanel({
  sessionID,
  workspacePath,
  onNotify,
  onClose,
}: WorktreePanelProps) {
  const [status, setStatus] = useState<WorktreeStatus | null>(null)
  const [info, setInfo] = useState<WorktreeInfo | null>(null)
  const [changes, setChanges] = useState<WorktreeChanges | null>(null)
  const [busy, setBusy] = useState(false)
  const [loading, setLoading] = useState(true)

  const refresh = useCallback(async () => {
    setLoading(true)
    try {
      const st = await ChatService.WorktreeStatus(workspacePath)
      setStatus(st ?? null)
      const list = (await ChatService.ListWorktrees()) ?? []
      const mine = (list as WorktreeInfo[]).find((w) => w.sessionId === sessionID) ?? null
      setInfo(mine)
      if (mine) {
        const ch = await ChatService.WorktreeChanges(sessionID)
        setChanges(ch ?? null)
      } else {
        setChanges(null)
      }
    } catch (e: any) {
      onNotify(`加载 worktree 状态失败：${String(e?.message ?? e)}`)
    } finally {
      setLoading(false)
    }
  }, [sessionID, workspacePath, onNotify])

  useEffect(() => {
    void refresh()
  }, [refresh])

  // Esc 关闭（与 ConfirmDialog / TimelineModal 对齐）。
  useEscapeClose(onClose)

  const enable = async () => {
    setBusy(true)
    try {
      const res = await ChatService.CreateWorktree(sessionID, workspacePath)
      if (res?.created) {
        onNotify('已为本会话启用 worktree 隔离：工具改动落在独立工作区')
      } else {
        onNotify(res?.reason || '未启用 worktree 隔离')
      }
      await refresh()
    } catch (e: any) {
      onNotify(`创建 worktree 失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy(false)
    }
  }

  const disable = async () => {
    setBusy(true)
    try {
      await ChatService.RemoveWorktree(sessionID)
      onNotify('已移除本会话的 worktree')
      await refresh()
    } catch (e: any) {
      onNotify(`移除 worktree 失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy(false)
    }
  }

  const commit = async () => {
    setBusy(true)
    try {
      const sha = await ChatService.CommitWorktree(sessionID, 'agent: worktree 改动')
      onNotify(`已提交到隔离分支：${sha}`)
      await refresh()
    } catch (e: any) {
      onNotify(`提交失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy(false)
    }
  }

  const merge = async () => {
    setBusy(true)
    try {
      await ChatService.MergeWorktree(sessionID)
      onNotify('已合并回基线分支')
      await refresh()
    } catch (e: any) {
      onNotify(`合并失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="modal-mask" onClick={onClose} role="presentation">
      <div
        className="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="worktree 隔离"
        onClick={(e) => e.stopPropagation()}
      >
        <h3>Worktree 隔离</h3>
        <p className="modal-hint">
          启用后本会话的工具改动落在独立的 Git worktree 里，与其它<strong>已启用隔离</strong>的会话互不覆盖；
          改动需经你提交并合并后才会回到基线分支。未启用隔离的会话仍直接写工作区（行为与本功能加入前一致）。
        </p>

        {loading ? (
          <div className="timeline-empty">检测中…</div>
        ) : !status?.available ? (
          <div className="wt-blocked">
            <div className="wt-blocked-title">当前环境不支持 worktree 隔离</div>
            <div className="wt-blocked-reason">
              {status?.reason || '未知原因'}
              {status?.gitAvailable === false && '（未检测到 Git）'}
            </div>
            <div className="wt-blocked-hint">
              此时工具仍直接作用于工作区目录，行为与启用隔离前一致。
            </div>
          </div>
        ) : (
          <>
            {!info ? (
              <div className="wt-off">
                <div className="wt-off-title">本会话未启用隔离</div>
                <div className="wt-blocked-hint">
                  启用后会创建独占分支 <code>dsd/&lt;session&gt;</code> 与对应 worktree 目录
                  （位于应用数据目录下，不污染你的仓库）。
                </div>
                <button className="btn-primary" disabled={busy} onClick={() => void enable()}>
                  {busy ? '创建中…' : '启用隔离'}
                </button>
              </div>
            ) : (
              <>
                <div className="wt-info">
                  <div className="wt-info-row">
                    <span className="wt-info-key">隔离分支</span>
                    <code className="wt-info-val">{info.branch}</code>
                  </div>
                  <div className="wt-info-row">
                    <span className="wt-info-key">基线分支</span>
                    <code className="wt-info-val">{info.baseBranch || '（无）'}</code>
                  </div>
                  <div className="wt-info-row">
                    <span className="wt-info-key">worktree 目录</span>
                    <code className="wt-info-val wt-path" title={info.path}>{info.path}</code>
                  </div>
                </div>

                <div className="wt-files-head">
                  改动文件（{changes?.files?.length ?? 0}）
                  {changes && changes.commitsAhead > 0 && (
                    <span className="wt-commits">
                      领先基线 {changes.commitsAhead} 个提交
                    </span>
                  )}
                  <button className="btn-ghost wt-refresh" onClick={() => void refresh()} disabled={loading}>
                    刷新
                  </button>
                </div>
                {changes && changes.files && changes.files.length > 0 ? (
                  <ul className="wt-files">
                    {changes.files.map((f, i) => (
                      <li key={`${f.path}-${i}`}>
                        <span className="wt-status" data-status={f.status[0]}>{f.status}</span>
                        <span className="wt-fpath" title={f.path}>{f.path}</span>
                        {f.staged && <span className="wt-staged">已暂存</span>}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <div className="wt-empty">隔离区暂无改动。</div>
                )}

                <div className="wt-actions">
                  <button
                    className="btn-primary"
                    disabled={busy || !(changes && changes.dirty)}
                    onClick={() => void commit()}
                    title="把隔离区的改动提交到独占分支"
                  >
                    提交到隔离分支
                  </button>                  <button
                    className="btn-ghost"
                    disabled={busy || !(changes && changes.commitsAhead > 0)}
                    onClick={() => void merge()}
                    title="把隔离分支合并回基线分支（冲突时需手动处理）"
                  >
                    合并回基线
                  </button>
                  <button
                    className="btn-ghost wt-danger"
                    disabled={busy}
                    onClick={() => void disable()}
                    title="移除 worktree（隔离区有未提交改动时会被拒绝）"
                  >
                    移除隔离
                  </button>
                </div>
              </>
            )}
          </>
        )}

        <div className="modal-actions">
          <button className="btn-ghost" onClick={onClose}>关闭</button>
        </div>
      </div>
    </div>
  )
}
