interface TopbarProps {
  model: string
  modelLabel?: string
  onOpenSettings: () => void
  onOpenTimeline: () => void
  onOpenBranch: () => void
  onOpenWorktree: () => void
}

// Topbar 顶部品牌栏：显示当前模型并提供设置 / 撤销栈 / 分支 / worktree 隔离入口。
// modelLabel 由 App 依据网关目录/直连选项解析，避免顶栏与 composer 显示不一致。
export default function Topbar({
  model,
  modelLabel,
  onOpenSettings,
  onOpenTimeline,
  onOpenBranch,
  onOpenWorktree,
}: TopbarProps) {
  return (
    <header className="topbar">
      <div className="brand">
        <span className="brand-dot" />
        <span className="brand-name">DeepSeek Desktop</span>
        <span className="brand-model" title={model}>{modelLabel || model}</span>
      </div>
      <div className="topbar-actions">
        <button className="icon-btn" title="Worktree 隔离（并行会话文件隔离）" aria-label="Worktree 隔离" onClick={onOpenWorktree}>⑂</button>
        <button className="icon-btn" title="会话分支（切分支 / 分叉新会话）" aria-label="会话分支" onClick={onOpenBranch}>⎇</button>
        <button className="icon-btn" title="撤销栈（文件改动历史）" aria-label="撤销栈" onClick={onOpenTimeline}>⟳</button>
        <button className="icon-btn" title="设置 (Ctrl+,)" aria-label="设置" onClick={onOpenSettings}>⚙</button>
      </div>
    </header>
  )
}
