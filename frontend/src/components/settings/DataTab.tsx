import type { AutoBackupConfigUI } from '../../types'
import DshImportPanel from './DshImportPanel'

export interface DataTabProps {
  backingUp: boolean
  onBackup: () => void
  backupResult: string | null
  backupError: string | null
  restoring: boolean
  onOpenBackupDialog: () => void

  exporting: boolean
  onExport: () => void
  exportResult: string | null
  exportError: string | null

  importing: boolean
  onImport: (file: File) => void
  importResult: string | null
  importError: string | null

  autoBackupConfig: AutoBackupConfigUI | null
  autoBackupLoading: boolean
  autoBackupSaving: boolean
  onAutoBackupChange: (config: AutoBackupConfigUI) => void
}

// DataTab 设置·数据：备份/恢复、导入导出与自动备份。
export default function DataTab({
  backingUp,
  onBackup,
  backupResult,
  backupError,
  restoring,
  onOpenBackupDialog,
  exporting,
  onExport,
  exportResult,
  exportError,
  importing,
  onImport,
  importResult,
  importError,
  autoBackupConfig,
  autoBackupLoading,
  autoBackupSaving,
  onAutoBackupChange,
}: DataTabProps) {
  return (
    <>
      {/* S 组：DSH 会话导入（首个 AI 平台会话导入源） */}
      <DshImportPanel onNotify={(m) => console.warn('[dsh-import]', m)} onImported={() => {}} />
      <div className="field section">
        <span>数据库备份</span>
        <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
          <button className="btn-ghost" onClick={onBackup} disabled={backingUp}>
            {backingUp ? '备份中…' : '创建备份'}
          </button>
          {backupResult && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>已保存至：{backupResult}</span>
          )}
          {backupError && (
            <span style={{ color: 'var(--error)', fontSize: '12px' }}>{backupError}</span>
          )}
        </div>
        <small>使用 VACUUM INTO 创建一致性快照，备份至数据目录的 backups/ 子目录。</small>
      </div>
      <div className="field section">
        <span>备份管理</span>
        <div style={{ display: 'flex', gap: '8px', alignItems: 'center', marginBottom: '8px' }}>
          <button className="btn-ghost" onClick={onOpenBackupDialog} disabled={restoring}>
            {restoring ? '恢复中…' : '管理备份'}
          </button>
          {backupResult && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>{backupResult}</span>
          )}
          {backupError && (
            <span style={{ color: 'var(--error)', fontSize: '12px' }}>{backupError}</span>
          )}
        </div>
        <small>创建一致性快照备份，支持从备份恢复或删除旧备份。</small>
      </div>
      <div className="field section">
        <span>数据导出</span>
        <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
          <button className="btn-ghost" onClick={onExport} disabled={exporting}>
            {exporting ? '导出中…' : '导出全部 JSON'}
          </button>
          {exportResult && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>{exportResult}</span>
          )}
          {exportError && (
            <span style={{ color: 'var(--error)', fontSize: '12px' }}>{exportError}</span>
          )}
        </div>
        <small>将所有会话及其消息导出为 JSON 文件，便于自行备份或迁移。</small>
      </div>
      <div className="field section">
        <span>数据导入</span>
        <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
          <input
            type="file"
            accept=".json"
            onChange={(e) => {
              const file = e.target.files?.[0]
              if (file) onImport(file)
              e.target.value = ''
            }}
            disabled={importing}
            style={{ fontSize: '12px', color: 'var(--text-dim)' }}
          />
          {importing && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>导入中…</span>
          )}
          {importResult && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>{importResult}</span>
          )}
          {importError && (
            <span style={{ color: 'var(--error)', fontSize: '12px' }}>{importError}</span>
          )}
        </div>
        <small>从之前导出的 JSON 文件恢复所有会话及其消息。导入会覆盖当前数据。</small>
      </div>
      <div className="field section">
        <span>自动备份</span>
        <div style={{ display: 'flex', gap: '16px', alignItems: 'center' }}>
          <label style={{ display: 'flex', alignItems: 'center', gap: '8px', cursor: 'pointer' }}>
            <input
              type="checkbox"
              checked={autoBackupConfig?.enabled ?? false}
              onChange={(e) => {
                onAutoBackupChange({
                  ...(autoBackupConfig ?? { enabled: true, intervalHours: 24, maxBackups: 10 }),
                  enabled: e.target.checked,
                })
              }}
              disabled={autoBackupLoading || autoBackupSaving}
            />
            <span>启用自动备份{autoBackupConfig?.enabled ? '（已启用）' : '（未启用）'}</span>
          </label>
          <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
            <span>间隔：</span>
            <input
              type="number"
              min="1"
              max="168"
              value={autoBackupConfig?.intervalHours ?? 24}
              onChange={(e) => {
                const val = parseInt(e.target.value, 10) || 1
                onAutoBackupChange({
                  ...(autoBackupConfig ?? { enabled: true, intervalHours: 24, maxBackups: 10 }),
                  intervalHours: val,
                })
              }}
              disabled={!autoBackupConfig?.enabled || autoBackupLoading || autoBackupSaving}
              style={{ width: '60px' }}
            />
            <span>小时</span>
          </div>
          <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
            <span>保留：</span>
            <input
              type="number"
              min="1"
              max="100"
              value={autoBackupConfig?.maxBackups ?? 10}
              onChange={(e) => {
                const val = parseInt(e.target.value, 10) || 1
                onAutoBackupChange({
                  ...(autoBackupConfig ?? { enabled: true, intervalHours: 24, maxBackups: 10 }),
                  maxBackups: val,
                })
              }}
              disabled={!autoBackupConfig?.enabled || autoBackupLoading || autoBackupSaving}
              style={{ width: '60px' }}
            />
            <span>个</span>
          </div>
          {autoBackupSaving && <span style={{ fontSize: '12px', color: 'var(--text-dim)' }}>保存中…</span>}
          {autoBackupLoading && <span style={{ fontSize: '12px', color: 'var(--text-dim)' }}>加载中…</span>}
        </div>
        <small>启用后，数据库将按设定的间隔自动备份到 backups/ 子目录，并自动清理超出保留数量的旧备份（对应 ch07 备份/实用工具能力）。</small>
      </div>
    </>
  )
}
