import { useCallback, useEffect, useState } from 'react'
import { SessionStore } from '../../bindings/deepseek-desktop'
import type { BranchNode } from '../../bindings/deepseek-desktop'
import useEscapeClose from '../useEscapeClose'

// BranchModal 会话分支导航（ROADMAP P1 遗留项 / Pi 的 /tree + /fork）。
//
// 数据模型早在 P0-1 就有（parent_id / context_edit / entry_type），缺的是
// 「以哪个条目为活动叶子」的持久化与导航。现在 sessions.active_leaf_uid
// 记录叶子：切到任意条目 = 切到对应分支，从该点继续 = 产生真正的兄弟分支，
// /fork 则把活动分支复制到新会话。
//
// 语义边界与 Pi 一致：分支**不复制数据**（原始历史一条不删），
// fork 只复制「根 → 指定叶子」，不带兄弟分支过去。
export interface BranchModalProps {
  sessionID: string
  streaming: boolean
  onNotify: (msg: string) => void
  onSelectLeaf: (uid: string) => Promise<void> | void
  onFork: (uid: string) => Promise<void> | void
  onClone: () => Promise<void> | void
  onSummarize: (uid: string) => Promise<string | undefined> | Promise<void> | void
  onClose: () => void
}

// fmtTime 把毫秒时间戳渲染为本地时间（与 TimelineModal 同口径）。
function fmtTime(ms: number): string {
  if (!ms) return '—'
  try {
    const d = new Date(ms)
    const p = (x: number) => String(x).padStart(2, '0')
    return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
  } catch {
    return '—'
  }
}

export default function BranchModal({
  sessionID,
  streaming,
  onNotify,
  onSelectLeaf,
  onFork,
  onClone,
  onSummarize,
  onClose,
}: BranchModalProps) {
  const [nodes, setNodes] = useState<BranchNode[]>([])
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState('')
  const [selected, setSelected] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const r = await SessionStore.BranchTree(sessionID)
      setNodes((r ?? []) as BranchNode[])
    } catch (e: any) {
      onNotify(`加载分支树失败：${String(e?.message ?? e)}`)
    } finally {
      setLoading(false)
    }
  }, [sessionID, onNotify])

  useEffect(() => {
    void load()
  }, [load])

  useEscapeClose(onClose)

  const handleSelect = async (uid: string) => {
    if (streaming || busy) return
    setBusy(uid)
    try {
      await onSelectLeaf(uid)
      onClose()
    } catch (e: any) {
      onNotify(`切换分支失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy('')
    }
  }

  // 克隆当前活动分支（Pi 的 /clone）：复制「根 → 当前叶子」到新会话。
  const handleClone = async () => {
    if (streaming || busy) return
    setBusy('__clone')
    try {
      await onClone()
      onClose()
    } catch (e: any) {
      onNotify(`克隆失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy('')
    }
  }

  const handleFork = async (uid: string) => {
    if (streaming || busy) return
    setBusy(uid)
    try {
      await onFork(uid)
      onClose()
    } catch (e: any) {
      onNotify(`分叉失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy('')
    }
  }

  // 为指定分支生成 LLM 说明（Pi 的 branch summary）。
  // 不关闭面板：摘要挂在节点上，用户还想继续操作。
  const handleSummarize = async (uid: string) => {
    if (busy) return
    setBusy(uid)
    try {
      await onSummarize(uid)
      await load()
      onNotify('已生成分支说明（切回该分支时会注入模型上下文）')
    } catch (e: any) {
      onNotify(`生成分支说明失败：${String(e?.message ?? e)}`)
    } finally {
      setBusy('')
    }
  }

  return (
    <div className="modal-mask" onClick={onClose} role="presentation">
      <div
        className="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="会话分支"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-head">
          <h2>会话分支</h2>
          <button className="icon-btn" onClick={onClose} aria-label="关闭">✕</button>
        </div>
        <div className="modal-body">
          <p className="branch-hint">
            点击任意条目即可<strong>从那里继续</strong>（新消息挂在它下面，形成新分支）；
            原始历史一条不删，随时可以切回来。「分叉」则把<strong>根 → 该条目</strong>复制到一个新会话，
            不带其它分支过去。
          </p>
          {loading ? (
            <div className="timeline-empty">加载中…</div>
          ) : nodes.length === 0 ? (
            <div className="timeline-empty">该会话还没有消息。</div>
          ) : (
            <ol className="branch-tree" aria-label="分支树">
              {nodes.map((n) => (
                <li
                  key={n.uid}
                  className={[
                    'branch-node',
                    n.isActiveLeaf ? 'branch-active' : '',
                    n.onActiveBranch ? 'branch-on-path' : 'branch-off-path',
                    selected === n.uid ? 'branch-selected' : '',
                  ].filter(Boolean).join(' ')}
                  style={{ paddingLeft: `${(n.depth >= 0 ? n.depth : 0) * 14 + 8}px` }}
                  onClick={() => setSelected(n.uid)}
                >
                  <div className="branch-row">
                    <span className={`branch-role branch-role-${n.role}`}>
                      {n.role === 'user' ? '我' : 'DS'}
                    </span>
                    <span className="branch-line" title={n.headline}>
                      {n.headline || '（空内容）'}
                    </span>
                    {n.isActiveLeaf && <span className="branch-badge">当前</span>}
                    {n.children > 1 && (
                      <span className="branch-badge branch-badge-fork" title="此处分叉">
                        ⑂{n.children}
                      </span>
                    )}
                    <span className="branch-time">{fmtTime(n.createdAt)}</span>
                  </div>
                  <div className="branch-actions">
                    {n.isActiveLeaf ? (
                      <span className="branch-current-hint">正在这里继续</span>
                    ) : (
                      <button
                        className="btn-small"
                        disabled={streaming || busy === n.uid}
                        onClick={(e) => { e.stopPropagation(); void handleSelect(n.uid) }}
                      >
                        {busy === n.uid ? '切换中…' : '从这里继续'}
                      </button>
                    )}
                    <button
                      className="btn-small btn-ghost"
                      disabled={streaming || busy === n.uid}
                      onClick={(e) => { e.stopPropagation(); void handleFork(n.uid) }}
                    >
                      {busy === n.uid ? '分叉中…' : '分叉到此'}
                    </button>
                    <button
                      className="btn-small btn-ghost"
                      disabled={busy === n.uid}
                      title="为这条分支生成一句说明（LLM），切回时帮模型恢复语境"
                      onClick={(e) => { e.stopPropagation(); void handleSummarize(n.uid) }}
                    >
                      {busy === n.uid ? '生成中…' : '生成分支说明'}
                    </button>
                  </div>
                </li>
              ))}
            </ol>
          )}
        </div>
        <div className="modal-actions">
          <button
            className="btn-small"
            disabled={streaming}
            onClick={() => { void handleClone() }}
            title="复制当前活动分支（根 → 当前叶子）到新会话"
          >
            {busy === '__clone' ? '克隆中…' : '克隆当前分支'}
          </button>
          <button className="btn-ghost" onClick={onClose}>关闭</button>
        </div>
      </div>
    </div>
  )
}
