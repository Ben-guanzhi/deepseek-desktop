import { useEffect, useState } from 'react'

// QuestionDialog 模型向用户提问的弹窗（A1，对齐 DSH `ask_user_question`）。
//
// 与 ConfirmDialog 的区别：ConfirmDialog 问的是**许可**（允许/拒绝这次工具执行），
// 本组件问的是**信息**（模型的开放问题或选择题）——答案作为工具结果返回给模型，
// 轮次继续。选择走按钮组（给了 choices 时），开放问题走文本框。
//
// 与 confirm 共用 FIFO 队列串行（App.tsx questionQueueRef），一次只显示一个。
export interface QuestionChoiceRequest {
  id: string
  // 后端负载里 sessionID 是 omitempty（可选）——类型必须如实反映（审计 C5）
  sessionID?: string
  question: string
  choices?: string[]
  timeout: number
}

interface QuestionDialogProps {
  request: QuestionChoiceRequest
  remaining: number
  onAnswer: (id: string, answer: string) => void
  onDismiss: (id: string) => void
}

export default function QuestionDialog({ request, remaining, onAnswer, onDismiss }: QuestionDialogProps) {
  const [text, setText] = useState('')
  const choices = request.choices ?? []
  const hasChoices = choices.length > 0

  // timeout > 0 时显示剩余秒数（粗粒度，只在文案上提示）
  const [left, setLeft] = useState(request.timeout)
  useEffect(() => {
    if (request.timeout <= 0) return
    const t = setInterval(() => setLeft((s) => Math.max(0, s - 1)), 1000)
    return () => clearInterval(t)
  }, [request.timeout])

  const submit = (answer: string) => {
    const a = answer.trim()
    if (!a) return
    onAnswer(request.id, a)
  }

  return (
    <div className="modal-mask" role="presentation">
      <div
        className="modal"
        role="dialog"
        aria-modal="true"
        aria-label="模型提问"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-head">
          <h2>🤖 模型提问</h2>
          {remaining > 0 && <span className="confirm-remaining">还有 {remaining} 个待回答</span>}
        </div>
        <div className="modal-body">
          <div className="question-text">{request.question}</div>
          {hasChoices ? (
            <div className="question-choices">
              {choices.map((c, i) => (
                <button key={`${i}-${c}`} className="btn-small question-choice" onClick={() => submit(c)}>
                  {c}
                </button>
              ))}
              <input
                className="question-input"
                placeholder="或输入其它答案…"
                value={text}
                onChange={(e) => setText(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); submit(text) }
                }}
              />
            </div>
          ) : (
            <textarea
              className="question-input"
              placeholder="输入你的回答（Enter 提交，Shift+Enter 换行）"
              value={text}
              rows={3}
              onChange={(e) => setText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); submit(text) }
              }}
            />
          )}
          {request.timeout > 0 && (
            <div className="question-timeout">
              {left > 0 ? `${left}s 内未回答将自动跳过（模型会继续用已有信息）` : '即将自动跳过…'}
            </div>
          )}
        </div>
        <div className="modal-actions">
          <button
            className="btn-ghost"
            onClick={() => onDismiss(request.id)}
            title="跳过此问题（模型会收到「用户没有回答」并自行继续）"
          >
            跳过
          </button>
          <button
            className="btn-small"
            disabled={!text.trim()}
            onClick={() => submit(text)}
          >
            回答
          </button>
        </div>
      </div>
    </div>
  )
}
