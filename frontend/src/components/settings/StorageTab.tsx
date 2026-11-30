import type { DBStatsUI } from '../../types'

export interface StorageTabProps {
  walBusy: number | null
  walLogFrames: number | null
  walCheckpoint: number | null

  vacuuming: boolean
  onVacuum: () => void
  vacuumResult: string | null
  vacuumError: string | null

  dbSize: number | null
  dbPages: number | null
  dbStats: DBStatsUI | null
}

// StorageTab 设置·存储：WAL 状态、VACUUM、数据库与连接池监控。
export default function StorageTab({
  walBusy,
  walLogFrames,
  walCheckpoint,
  vacuuming,
  onVacuum,
  vacuumResult,
  vacuumError,
  dbSize,
  dbPages,
  dbStats,
}: StorageTabProps) {
  return (
    <>
      <div className="field section">
        <span>WAL 日志状态</span>
        <div style={{ display: 'flex', gap: '16px', alignItems: 'center', fontSize: '12px', color: 'var(--text-dim)' }}>
          <span>未检查点帧：{walLogFrames !== null ? walLogFrames : '–'}</span>
          <span>已检查点帧：{walCheckpoint !== null ? walCheckpoint : '–'}</span>
          <span>{walBusy === 1 ? '状态：忙碌' : '状态：空闲'}</span>
        </div>
        <small>WAL（预写日志）确保崩溃后数据可恢复。未检查点帧越多，WAL 文件越大。</small>
      </div>
      <div className="field section">
        <span>存储整理</span>
        <div style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
          <button className="btn-ghost" onClick={onVacuum} disabled={vacuuming}>
            {vacuuming ? '整理中…' : '执行 VACUUM'}
          </button>
          {vacuumResult && (
            <span style={{ color: 'var(--text-dim)', fontSize: '12px' }}>{vacuumResult}</span>
          )}
          {vacuumError && (
            <span style={{ color: 'var(--error)', fontSize: '12px' }}>{vacuumError}</span>
          )}
        </div>
        <small>执行 SQLite VACUUM 回收碎片空间并重新平衡 B+ 树，执行期间数据库将短暂独占。</small>
      </div>
      <div className="field section">
        <span>存储监控</span>
        <div style={{ display: 'flex', gap: '16px', alignItems: 'center', fontSize: '12px', color: 'var(--text-dim)' }}>
          <span>数据库大小：{dbSize !== null ? (dbSize / 1024 / 1024).toFixed(2) + ' MB' : '–'}</span>
          <span>数据页数：{dbPages !== null ? dbPages : '–'}</span>
        </div>
        <small>数据库采用 WAL 模式，删除操作超出阈值后自动 VACUUM 回收碎片空间。</small>
      </div>
      <div className="field section">
        <span>连接池监控</span>
        {dbStats ? (
          <div style={{ display: 'flex', gap: '16px', flexWrap: 'wrap', fontSize: '12px', color: 'var(--text-dim)' }}>
            <span>最大连接：{dbStats.maxOpenConnections}</span>
            <span>打开连接：{dbStats.openConnections}</span>
            <span>使用中：{dbStats.inUse}</span>
            <span>空闲：{dbStats.idle}</span>
            <span>等待次数：{dbStats.waitCount}</span>
            <span>等待时长：{(dbStats.waitDuration / 1e6).toFixed(2)} ms</span>
            <span>最大空闲关闭：{dbStats.maxIdleClosed}</span>
            <span>超时关闭：{dbStats.maxIdleTimeClosed}</span>
            <span>生命周期关闭：{dbStats.maxLifetimeClosed}</span>
          </div>
        ) : (
          <span>加载中…</span>
        )}
        <small>数据库连接池统计信息，用于监控并发读写情况（对应 ch02 并发控制）。</small>
      </div>
    </>
  )
}
