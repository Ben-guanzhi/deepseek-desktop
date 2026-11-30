import { useState } from 'react'
import type { ToolDiff, DiffHunk } from '../../bindings/deepseek-desktop'

// DiffView 渲染一次回复期间工具造成的文件改动（P1-4）。
//
// 对齐 OpenCode desktop 的 diff review 视觉：按文件分组、可折叠、红/绿行 + 行号。
// 与 OpenCode 的差异：本组件只做评审展示（不可逐行评论/应用单个 hunk），
// 因为本项目的改动已经写入磁盘，diff 用于「事后看改了什么」。

interface DiffViewProps {
  diffs: ToolDiff[]
}

// changeLabel 把 change 枚举翻成中文徽标。
function changeLabel(change: string): string {
  switch (change) {
    case 'add':
      return '新建'
    case 'delete':
      return '删除'
    default:
      return '修改'
  }
}

// hunkHeader 生成 hunk 的定位行（简化版 unified diff 头）。
function hunkHeader(h: DiffHunk): string {
  return `@@ -${h.oldStart},${h.oldLines} +${h.newStart},${h.newLines} @@`
}

// DiffCard 单个文件的改动卡片（默认折叠，避免长回复被 diff 淹没）。
function DiffCard({ diff }: { diff: ToolDiff }) {
  const [open, setOpen] = useState(false)
  const hasHunks = (diff.hunks?.length ?? 0) > 0
  return (
    <div className="diff-card">
      <button
        className="diff-head"
        onClick={() => setOpen((o) => !o)}
        aria-expanded={open}
        aria-label={`${diff.path} 改动详情`}
        title={diff.path}
      >
        <span className="diff-caret">{open ? '▾' : '▸'}</span>
        <span className={`diff-change diff-change-${diff.change}`}>{changeLabel(diff.change)}</span>
        <span className="diff-path">{diff.path}</span>
        <span className="diff-stats">
          {diff.added > 0 && <em className="diff-add-n">+{diff.added}</em>}
          {diff.removed > 0 && <em className="diff-del-n">−{diff.removed}</em>}
        </span>
      </button>
      {open && (
        <div className="diff-body">
          {diff.binary && <div className="diff-note">二进制文件，无法显示逐行差异</div>}
          {!diff.binary && diff.tooLarge && (
            <div className="diff-note">改动过大（{diff.added} 增 / {diff.removed} 删），仅显示统计</div>
          )}
          {!diff.binary && !diff.tooLarge && !hasHunks && (
            <div className="diff-note">无逐行差异（可能仅换行风格/空白变化）</div>
          )}
          {hasHunks && (diff.hunks ?? []).map((h, hi) => (
            <div className="diff-hunk" key={hi}>
              <div className="diff-hunk-head">{hunkHeader(h)}</div>
              {h.lines.map((l, li) => (
                <div className={`diff-line diff-${l.kind}`} key={li}>
                  <span className="diff-gutter">{l.kind === 'add' ? '' : (l.oldNo ?? '')}</span>
                  <span className="diff-gutter">{l.kind === 'del' ? '' : (l.newNo ?? '')}</span>
                  <span className="diff-sign">{l.kind === 'add' ? '+' : l.kind === 'del' ? '−' : ' '}</span>
                  <span className="diff-text">{l.text || ' '}</span>
                </div>
              ))}
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

// DiffView 一组改动（通常来自一条 assistant 消息）。
export default function DiffView({ diffs }: DiffViewProps) {
  if (!diffs || diffs.length === 0) return null
  const totalAdded = diffs.reduce((s, d) => s + (d.added || 0), 0)
  const totalRemoved = diffs.reduce((s, d) => s + (d.removed || 0), 0)
  return (
    <div className="diff-view">
      <div className="diff-view-head">
        本次改动 {diffs.length} 个文件
        <span className="diff-stats">
          {totalAdded > 0 && <em className="diff-add-n">+{totalAdded}</em>}
          {totalRemoved > 0 && <em className="diff-del-n">−{totalRemoved}</em>}
        </span>
      </div>
      {diffs.map((d, i) => (
        <DiffCard key={`${d.path}-${i}`} diff={d} />
      ))}
    </div>
  )
}