import { useState } from 'react'

// PlanReviewDialog 计划审阅（A6，对齐 DSH `exit_plan_mode` 的 review 语义）。
//
// 模型在计划模式下用 exit_plan_mode 提交计划 → 本弹窗渲染计划全文 →
// 用户选择「批准」或「继续规划」。
//   · 批准：前端调用 SetPlanMode(false) 退出计划模式，工具结果提示模型开始执行；
//   · 继续规划：可附反馈，工具结果把反馈带回模型（DSH：revise and present again）。
export interface PlanReviewRequestView {
  id: string
  plan: string
  heading?: string
  // 会话 ID（审计 C2：settle 时按会话清孤儿模态队列项需要它）
  sessionID?: string
}

interface PlanReviewDialogProps {
  request: PlanReviewRequestView
  onRespond: (id: string, approved: boolean, feedback: string) => void
}

export default function PlanReviewDialog({ request, onRespond }: PlanReviewDialogProps) {
  const [feedback, setFeedback] = useState('')
  const title = request.heading || '计划审阅'

  return (
    <div className="modal-mask" role="presentation">
      <div
        className="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="计划审阅"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-head">
          <h2>📋 {title}</h2>
          <span className="plan-mode-badge">计划模式</span>
        </div>
        <div className="modal-body">
          {/* 计划正文：等宽字体 + 保留换行；长计划自行滚动 */}
          <pre className="plan-body">{request.plan}</pre>
          <label className="field" style={{ marginTop: 12 }}>
            <span>反馈（选「继续规划」时可选填）</span>
            <textarea
              className="question-input"
              rows={2}
              placeholder="例如：第 2 步的迁移顺序需要调整 / 补充回滚方案…"
              value={feedback}
              onChange={(e) => setFeedback(e.target.value)}
            />
          </label>
        </div>
        <div className="modal-actions">
          <button
            className="btn-ghost"
            onClick={() => onRespond(request.id, false, feedback)}
            title="保持计划模式；反馈会回给模型，它会修订后再次提交"
          >
            继续规划
          </button>
          <button
            className="btn-primary"
            onClick={() => onRespond(request.id, true, '')}
            title="退出计划模式；模型从下一步开始执行该计划"
          >
            批准并执行
          </button>
        </div>
      </div>
    </div>
  )
}
