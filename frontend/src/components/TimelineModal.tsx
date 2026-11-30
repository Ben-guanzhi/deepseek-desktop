import { useCallback, useEffect, useState } from 'react'
import { ChatService } from '../../bindings/deepseek-desktop'
import type { UndoTimelineNode } from '../../bindings/deepseek-desktop'
import useEscapeClose from '../useEscapeClose'

// TimelineModal 撤销栈可视化（ROADMAP P5-3）。
//
// 对齐 Context Paradigm 的「可逆效应」视角：时间线把 history 中的每个检查点
// 渲染成可回退的节点。snapshot 节点是正向文件改动（可一键回滚），
// redo 节点是撤销栈上的可重做点（只读标记）。
//
// 只读优先：本组件不直接改文件，回滚动作交给父组件复用既有 confirm + UndoTo 流程。
export interface TimelineModalProps {
  sessionID: string
  streaming: boolean
  onRollback: (keep: number) => Promise<void> | void
  onNotify: (msg: string) => void
  onClose: () => void
}

// fmtBytes 把字节数格式化为 1.2 kB / 3.4 MB。
function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} kB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

// fmtTime 把毫秒时间戳渲染为本地时间。
function fmtTime(ms: number): string {
  if (!ms) return '—'
  try {
    const d = new Date(ms)
    const p = (x: number) => String(x).padStart(2, '0')
    return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
  } catch {
    return '—'
  }
}

export default function TimelineModal({
  sessionID,
  streaming,
  onRollback,
  onNotify,
  onClose,
}: TimelineModalProps) {
  const [nodes, setNodes] = useState<UndoTimelineNode[]>([])
  const [loading, setLoading] = useState(true)

  const load = useCallback(async () => {
    setLoading(true)
    try {
      const r = await ChatService.UndoTimeline(sessionID)
      setNodes((r ?? []) as UndoTimelineNode[])
    } catch (e: any) {
      onNotify(`加载撤销栈失败：${String(e?.message ?? e)}`)
    } finally {
      setLoading(false)
    }
  }, [sessionID, onNotify])

  useEffect(() => {
    void load()
  }, [load])

  // Esc 关闭（与 ConfirmDialog 行为对齐；P5-3 实测中点遮罩易因焦点丢失失效）。
  useEscapeClose(onClose)

  const totalFiles = nodes.reduce((a, n) => a + n.fileCount, 0)
  const totalBytes = nodes.reduce((a, n) => a + n.totalBytes, 0)

  return (
    <div className="modal-mask" onClick={onClose} role="presentation">
      <div
        className="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="撤销栈"
        onClick={(e) => e.stopPropagation()}
      >
        <h3>撤销栈</h3>
        <p className="modal-hint">
          会话的文件改动历史。快照节点可一键回滚；重做节点是撤销栈上的可重做点。
          {streaming ? ' （生成中无法回滚）' : ''}
        </p>
        <div className="modal-toolbar">
          <span className="timeline-summary">
            {nodes.length} 个节点 · {totalFiles} 个文件 · {fmtBytes(totalBytes)}
          </span>
          <button className="btn-ghost" onClick={() => void load()} disabled={loading}>
            {loading ? '加载中…' : '刷新'}
          </button>
        </div>
        {nodes.length === 0 && !loading ? (
          <div className="timeline-empty">该会话暂无文件改动记录。</div>
        ) : (
          <ol className="timeline" aria-label="改动时间线">
            {nodes.map((n) => (
              <li
                key={`${n.kind}-${n.turn}-${n.seq}-${n.createdAtMs}`}
                className={`timeline-node timeline-${n.kind}`}
              >
                <div className="timeline-marker" aria-hidden="true">
                  {n.kind === 'redo' ? '↩' : '●'}
                </div>
                <div className="timeline-body">
                  <div className="timeline-head">
                    <span className="timeline-kind">{n.kind === 'redo' ? '重做点' : '快照'}</span>
                    <span className="timeline-seq">#{n.seq}</span>
                    {n.kind === 'snapshot' && <span className="timeline-turn">turn {n.turn}</span>}
                    <span className="timeline-time" title={new Date(n.createdAtMs).toLocaleString()}>
                      {fmtTime(n.createdAtMs)}
                    </span>
                  </div>
                  {n.kind === 'snapshot' && n.title && (
                    <div className="timeline-title" title={n.title}>{n.title}</div>
                  )}
                  {n.kind === 'snapshot' && n.messageSnippet && (
                    <div className="timeline-snippet" title={n.messageSnippet}>
                      {n.messageSnippet}
                    </div>
                  )}
                  <div className="timeline-files">
                    {n.fileCount === 0 ? (
                      <span className="timeline-nofiles">无文件</span>
                    ) : (
                      <>
                        {n.files.map((f, i) => (
                          <span key={`${f.path}-${i}`} className={`file-chip file-${f.action}`} title={f.path}>
                            {f.action === 'delete' ? '删除' : '还原'} {f.path}
                          </span>
                        ))}
                        {n.fileCount > n.files.length && (
                          <span className="file-chip file-more">… 共 {n.fileCount} 个</span>
                        )}
                      </>
                    )}
                  </div>
                  <div className="timeline-meta">
                    <span>{n.fileCount} 个文件 · {fmtBytes(n.totalBytes)}</span>
                    {n.kind === 'redo' && n.reviveMessages > 0 && (
                      <span>复活 {n.reviveMessages} 条消息</span>
                    )}
                    {n.rollbackable && (
                      <button
                        className="btn-small"
                        disabled={streaming}
                        onClick={() => onRollback(n.keep)}
                      >
                        回滚到此点
                      </button>
                    )}
                  </div>
                </div>
              </li>
            ))}
          </ol>
        )}
        <div className="modal-actions">
          <button className="btn-ghost" onClick={onClose}>关闭</button>
        </div>
      </div>
    </div>
  )
}
