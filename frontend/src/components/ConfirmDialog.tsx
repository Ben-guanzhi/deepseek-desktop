import { useEffect, useRef } from 'react'
// 审计 C5：小写（Go 侧未导出）类型从 models.js 直取
import type { toolConfirmRequest } from '../../bindings/deepseek-desktop/models'

// ConfirmDialog 工具执行的三态审批（P3-1）。
//
// 为什么不用 window.confirm：
//  1. 原生 confirm 只有两态，无法表达「总是允许」——它会把 allow 规则持久化，
//     这正是 P3-1 规则表的核心价值，旧实现里 'always' 是不可达死代码。
//  2. 原生 confirm 是**阻塞**模态：它会冻住整个渲染进程，流式输出与工具进度全停。
//  3. 无法展示 action/resource（规则将存成什么）与即将写入的规则形态。
//
// 该组件非阻塞（React 渲染），并支持队列：并行工具可能同时发多个确认请求，
// App 侧按 FIFO 逐个展示，用户逐个裁决。
export type ConfirmChoice = 'once' | 'always' | 'reject'

interface ConfirmDialogProps {
  request: toolConfirmRequest
  /** 队列中剩余待确认数量（并行工具时 >0） */
  remaining: number
  onChoice: (choice: ConfirmChoice) => void
}

export default function ConfirmDialog({ request, remaining, onChoice }: ConfirmDialogProps) {
  const onceRef = useRef<HTMLButtonElement>(null)

  // 键盘：Enter = 仅本次（默认动作），Esc = 拒绝。
  // 焦点默认落在「仅本次」——最保守的非破坏性选项，避免误触「总是允许」。
  useEffect(() => {
    onceRef.current?.focus()
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        onChoice('reject')
      } else if (e.key === 'Enter') {
        e.preventDefault()
        onChoice('once')
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onChoice])

  const action = request.action || 'tool'
  const resource = request.resource || request.detail
  // 展示「总是允许」将写入的规则形态，让用户明确自己授权了什么
  const rulePreview = `${action} / ${resource || '*'}`
  const highRisk = action === 'shell'

  return (
    <div className="modal-mask confirm-mask" role="presentation">
      <div
        className="modal confirm-modal"
        role="alertdialog"
        aria-modal="true"
        aria-labelledby="confirm-title"
        aria-describedby="confirm-detail"
      >
        <h3 id="confirm-title">
          模型请求调用工具
          {remaining > 0 && <span className="confirm-queue">还有 {remaining} 个待确认</span>}
        </h3>

        <div className="confirm-tool">
          <code className="confirm-tool-name">{request.tool}</code>
          {highRisk && <span className="confirm-risk">高风险</span>}
        </div>

        <div className="confirm-detail" id="confirm-detail">{request.detail || '（无参数摘要）'}</div>

        <div className="confirm-rule">
          <span className="confirm-rule-label">选「总是允许」将新增规则</span>
          <code>{rulePreview}</code>
        </div>

        <div className="confirm-actions">
          <button className="btn-ghost" onClick={() => onChoice('reject')}>
            拒绝<span className="confirm-kbd">Esc</span>
          </button>
          <button className="btn-ghost" onClick={() => onChoice('always')}>
            总是允许
          </button>
          <button ref={onceRef} className="btn-primary" onClick={() => onChoice('once')}>
            仅本次<span className="confirm-kbd">Enter</span>
          </button>
        </div>

        <small className="confirm-note">
          「总是允许」会写入权限规则（设置 → 权限可修改）；拒绝会连带取消本轮其它待确认。
        </small>
      </div>
    </div>
  )
}
