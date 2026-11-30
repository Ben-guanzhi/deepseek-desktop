import type { BackupEntry } from '../types'
import useEscapeClose from '../useEscapeClose'

interface BackupDialogProps {
  backups: BackupEntry[]
  restoring: boolean
  backupError: string | null
  onRestore: (path: string) => void
  onRequestDelete: (name: string) => void
  onClose: () => void
}

// BackupDialog 备份管理弹窗：列出备份、恢复与删除提示。
export default function BackupDialog({
  backups,
  restoring,
  backupError,
  onRestore,
  onRequestDelete,
  onClose,
}: BackupDialogProps) {
  // Esc 关闭（与其它模态对齐）。
  useEscapeClose(onClose)
  return (
    <div className="modal-mask" onClick={onClose} role="presentation">
      <div className="modal" role="dialog" aria-modal="true" aria-label="备份管理" onClick={(e) => e.stopPropagation()}>
        <h3>备份管理</h3>
        <button
          className="icon-btn"
          style={{ position: 'absolute', top: '12px', right: '12px' }}
          onClick={onClose}
        >✕</button>
        {backups.length === 0 && (
          <div style={{ padding: '20px', color: 'var(--text-dim)', textAlign: 'center' }}>
            暂无备份文件。点击设置页的「创建备份」生成第一个备份。
          </div>
        )}
        {backups.length > 0 && (
          <div style={{ maxHeight: '300px', overflowY: 'auto', border: '1px solid var(--border)', borderRadius: '8px', marginBottom: '12px' }}>
            {backups.map((b) => (
              <div
                key={b.path}
                style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', padding: '10px 14px', borderBottom: '1px solid var(--border)' }}
              >
                <div>
                  <div style={{ fontSize: '13px', color: 'var(--text)' }}>{b.name}</div>
                  <div style={{ fontSize: '11px', color: 'var(--text-dim)' }}>
                    {new Date(b.modTime).toLocaleString()} · {(b.size / 1024 / 1024).toFixed(2)} MB
                  </div>
                </div>
                <div style={{ display: 'flex', gap: '6px' }}>
                  <button
                    className="btn-ghost"
                    onClick={() => onRestore(b.path)}
                    disabled={restoring}
                    style={{ fontSize: '11px', padding: '4px 8px' }}
                  >
                    {restoring ? '恢复中…' : '恢复'}
                  </button>
                  <button
                    className="session-del"
                    onClick={() => onRequestDelete(b.name)}
                    style={{ fontSize: '11px', padding: '4px 8px' }}
                  >
                    删除
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}
        {backupError && (
          <div className="modal-error">{backupError}</div>
        )}
        <div className="modal-actions">
          <button className="btn-ghost" onClick={onClose}>关闭</button>
        </div>
      </div>
    </div>
  )
}
