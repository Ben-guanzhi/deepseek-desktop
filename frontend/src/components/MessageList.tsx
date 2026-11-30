import type { RefObject, UIEvent } from 'react'
import MarkdownView from '../MarkdownView'
import DiffView from './DiffView'
import type { UIMessage } from '../types'
import type { ToolDiff } from '../../bindings/deepseek-desktop'
import { fmtCost } from '../cost'

interface MessageListProps {
  containerRef: RefObject<HTMLDivElement>
  messages: UIMessage[]
  virtualMessages: UIMessage[]
  virtualOffsetTop: number
  virtualOffsetBottom: number
  onScroll: (e: UIEvent<HTMLDivElement>) => void
  onScrollCapture: () => void
  measureMessageHeight: (messageId: string, element: HTMLDivElement | null) => void

  streaming: boolean
  streamText: string
  streamReason: string
  // 流式期间已产生的工具改动（P1-4）
  streamDiffs: ToolDiff[]
  error: string
  onDismissError: () => void

  editingMessageId: string | null
  editMessageText: string
  editingMessageSaving: boolean
  editingMessageError: string | null
  onEditMessageTextChange: (value: string) => void
  onSaveEditMessage: (messageId: string, text: string) => void
  onCancelEditMessage: () => void
  onStartEditMessage: (messageId: string, content: string) => void

  onCopy: (content: string) => void
  onRegenerate: (index: number) => void
  onDelete: (index: number) => void
  // 回滚到指定消息（文件 + 对话一起回滚，P2-2）
  onRollbackTo: (index: number) => void
}

// MessageList 聊天主区域：虚拟滚动消息列表、消息编辑/操作、流式输出与错误提示。
export default function MessageList({
  containerRef,
  messages,
  virtualMessages,
  virtualOffsetTop,
  virtualOffsetBottom,
  onScroll,
  onScrollCapture,
  measureMessageHeight,
  streaming,
  streamText,
  streamReason,
  streamDiffs,
  error,
  onDismissError,
  editingMessageId,
  editMessageText,
  editingMessageSaving,
  editingMessageError,
  onEditMessageTextChange,
  onSaveEditMessage,
  onCancelEditMessage,
  onStartEditMessage,
  onCopy,
  onRegenerate,
  onDelete,
  onRollbackTo,
}: MessageListProps) {
  return (
    <main
      className="chat-list"
      ref={containerRef}
      onScroll={onScroll}
      onScrollCapture={onScrollCapture}
      style={{
        height: '100%',
        overflowY: 'auto',
        display: 'flex',
        flexDirection: 'column',
      }}
    >
      {messages.length === 0 && !streaming && (
        <div className="empty">
          <div className="empty-logo">DS</div>
          <h2>开始与 DeepSeek 对话</h2>
          <p>首次使用请先点击右上角 ⚙ 填写你的 API Key</p>
          <p className="empty-hint">Key 申请地址：platform.deepseek.com</p>
        </div>
      )}
      {messages.length > 0 && (
        <>
          <div style={{ height: virtualOffsetTop }}></div>
          {(() => {
            // 审计 F8（2026-11-17）：id → 下标映射一次构建 O(n)，替代每条可见
            // 消息的 findIndex O(n) 反查——每帧 O(n×窗) 降为 O(n)。
            const indexOf = new Map<string, number>()
            messages.forEach((x, i) => { if (!indexOf.has(x.id)) indexOf.set(x.id, i) })
            return virtualMessages.map((m) => (
              <div
                key={m.id}
                className={`msg msg-${m.role}`}
                ref={el => measureMessageHeight(m.id, el)}
              >
                <div className="msg-avatar">{m.role === 'user' ? '我' : 'DS'}</div>
                <div className="msg-body">
                  {m.reasoning && (
                    <details className="msg-reasoning" open={false}>
                      <summary>已深度思考</summary>
                      <div className="reason-text">{m.reasoning}</div>
                    </details>
                  )}
                  <div className="msg-content">
                    {/* 多模态附件：图片缩略图 + 文本文件 chip */}
                    {m.attachments && m.attachments.length > 0 && (
                      <div className="msg-attachments">
                        {m.attachments.map((a, ai) => (
                          a.type === 'image'
                            ? <img key={ai} className="msg-attach-img" src={a.data} alt={a.name} title={a.name} />
                            : <span key={ai} className="msg-attach-file" title={a.name}>📄 {a.name}</span>
                        ))}
                      </div>
                    )}
                    <MarkdownView content={m.content} />
                  </div>
                  {/* 每请求 token 计量（P0-4）：助手消息脚注。
                      网关可能返回全零占位 usage（实测 miaoshou/LongCat-2.5），此时不显示，
                      避免「0 in · 0 out」让用户误以为计量坏了。 */}
                  {m.role === 'assistant' && m.usage && (m.usage.totalTokens > 0 || m.usage.promptTokens > 0 || m.usage.completionTokens > 0) && (
                    <div
                      className="msg-usage"
                      title={
                        `输入 ${m.usage.promptTokens} / 输出 ${m.usage.completionTokens} tokens` +
                        (m.usage.cachedTokens ? `，缓存命中 ${m.usage.cachedTokens}` : '') +
                        (fmtCost(m.usage.cost, m.usage.currency)
                          ? `\n估算费用 ${fmtCost(m.usage.cost, m.usage.currency)}（按本地 pricing.json 单价线性折算，非 provider 账单）`
                          : '\n未配置该模型单价，不显示费用')
                      }
                    >
                      {m.usage.promptTokens} in · {m.usage.completionTokens} out
                      {fmtCost(m.usage.cost, m.usage.currency) && (
                        <span className="msg-cost"> ≈{fmtCost(m.usage.cost, m.usage.currency)}</span>
                      )}
                    </div>
                  )}
                  {/* 工具改动 diff（P1-4）：按文件分组、可折叠 */}
                  {m.diffs && m.diffs.length > 0 && <DiffView diffs={m.diffs} />}
                  {editingMessageId === m.id && (
                    <div className={`msg-edit ${editingMessageError ? 'msg-edit-error-state' : ''}`}>
                      <textarea
                        value={editMessageText}
                        onChange={(e) => onEditMessageTextChange(e.target.value)}
                        rows={3}
                        autoFocus
                        className={editingMessageError ? 'msg-edit-textarea-error' : ''}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter' && !e.shiftKey) {
                            e.preventDefault()
                            onSaveEditMessage(m.id, editMessageText)
                          }
                          if (e.key === 'Escape') {
                            onCancelEditMessage()
                          }
                        }}
                      />
                      <div className="msg-edit-actions">
                        <button
                          className={`msg-act ${editingMessageSaving ? 'msg-act-disabled' : ''}`}
                          disabled={editingMessageSaving}
                          onClick={() => onSaveEditMessage(m.id, editMessageText)}
                        >保存</button>
                        {editingMessageError && (
                          <button
                            className="msg-act msg-act-retry"
                            onClick={() => onSaveEditMessage(m.id, editMessageText)}
                          >重试</button>
                        )}
                        <button className="msg-act" onClick={onCancelEditMessage}>取消</button>
                      </div>
                      {editingMessageError && (
                        <div className="msg-edit-error">{editingMessageError}</div>
                      )}
                    </div>
                  )}
                  {editingMessageId !== m.id && m.content && !streaming && (
                    <div className="msg-actions">
                      <button className="msg-act" title="复制" aria-label="复制消息" onClick={() => onCopy(m.content)}>复制</button>
                      {m.role === 'assistant' && m.content && (
                        <button className="msg-act" title="重新生成" aria-label="重新生成回复" onClick={() => onRegenerate(indexOf.get(m.id) ?? -1)}>重新生成</button>
                      )}
                      <button className="msg-act" title="编辑" aria-label="编辑消息" onClick={() => onStartEditMessage(m.id, m.content)}>编辑</button>
                      {m.role === 'assistant' && m.diffs && m.diffs.length > 0 && (
                        <button
                          className="msg-act"
                          title="把文件与对话一起回滚到这条消息之前（P2-2）"
                          aria-label="回滚到此处"
                          onClick={() => onRollbackTo(indexOf.get(m.id) ?? -1)}
                        >回滚到此处</button>
                      )}
                      <button className="msg-act msg-act-danger" title="删除" aria-label="删除消息" onClick={() => onDelete(indexOf.get(m.id) ?? -1)}>删除</button>
                    </div>
                  )}
                </div>
              </div>
            ))
          })()}
          <div style={{ height: virtualOffsetBottom }}></div>
        </>
      )}
      {streaming && (
        <div className="msg msg-assistant">
          <div className="msg-avatar">DS</div>
          <div className="msg-body">
            {streamReason && (
              <div className="reason-stream">
                <div className="reason-label">思考中…</div>
                <div className="reason-text">{streamReason}</div>
              </div>
            )}
            <div className="msg-content streaming">
              <MarkdownView content={streamText} />
              <span className="cursor-dot" />
            </div>
            {/* 流式期间实时展示已产生的改动（P1-4） */}
            {streamDiffs.length > 0 && <DiffView diffs={streamDiffs} />}
          </div>
        </div>
      )}
      {error && (
        <div className="error-bar" role="alert" tabIndex={0}
          onClick={onDismissError}
          onKeyDown={(e) => { if (e.key === 'Enter' || e.key === 'Escape') onDismissError() }}>
          ⚠ {error}（点击或按 Esc 关闭）
        </div>
      )}
    </main>
  )
}
