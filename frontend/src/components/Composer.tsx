import type { KeyboardEvent, RefObject } from 'react'
// 审计 C5：小写（Go 侧未导出）类型从 models.js 直取
import type { MessageAttachment, ContextStats, usageInfo, SessionUsageSummary } from '../../bindings/deepseek-desktop/models'
import ModelPanel, { type ModelPanelProps } from './ModelPanel'
import { fmtCost } from '../cost'

// SlashTemplate 可用模板（P3-3）：composer 输入 / 时提示。
export interface SlashTemplate {
  name: string
  description: string
}

interface ComposerProps {
  toolActivity: string | null
  pendingAttachments: MessageAttachment[]
  onRemoveAttachment: (index: number) => void

  input: string
  onInputChange: (value: string) => void
  onKeyDown: (e: KeyboardEvent<HTMLTextAreaElement>) => void
  streaming: boolean
  onSend: () => void
  onStop: () => void
  // 排队消息（P6 steering / followUp）：流式中可输入并排队，本轮结束后自动发出
  queuedCount: number
  queueNotice: string | null
  // 队列明细（P34）：可查看内容并撤回单条
  queuedItems: { id: string; text: string }[]
  onUnqueue: (id: string) => void
  // A6：计划模式指示（开启时 composer 上方显示徽标）
  planMode: boolean
  onTogglePlanMode: (on: boolean) => void

  fileInputRef: RefObject<HTMLInputElement>
  onAttachFiles: (files: FileList | null) => void
  scopedReasoner: boolean
  onScopedReasonerChange: (value: boolean) => void

  // 上下文用量与手动压缩（P0-2）
  contextStats: ContextStats | null
  compacting: boolean
  onCompactContext: () => void

  // 最近一次请求的 token 计量（P0-4）：内层 usageInfo
  lastUsage: usageInfo | null
  // 会话 token 累计（P0-4 补遗）
  usageSummary: SessionUsageSummary | null

  // Prompt 模板（P3-3）：输入 /name 时提示可展开的命令
  promptTemplates: SlashTemplate[]

  model: ModelPanelProps
}

// fmtTokens 把 token 数格式化为 1.2k / 64k 形式。
function fmtTokens(n: number): string {
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k`
  return String(n)
}

// Composer 底部输入区：附件预览、输入框、工具提示与模型切换栏。
export default function Composer({
  toolActivity,
  pendingAttachments,
  onRemoveAttachment,
  input,
  onInputChange,
  onKeyDown,
  streaming,
  onSend,
  onStop,
  queuedCount,
  queueNotice,
  queuedItems,
  onUnqueue,
  planMode,
  onTogglePlanMode,
  fileInputRef,
  onAttachFiles,
  scopedReasoner,
  onScopedReasonerChange,
  contextStats,
  compacting,
  onCompactContext,
  lastUsage,
  usageSummary,
  promptTemplates,
  model,
}: ComposerProps) {
  // / 命令提示：仅当输入以 / 开头且无空格（正在输入命令名）时显示
  const slashMatches = (() => {
    if (!input.startsWith('/') || input.includes(' ')) return null
    const q = input.slice(1).toLowerCase()
    const all = [
      { name: 'undo', description: '回滚文件与对话到上一条助手回复之前' },
      { name: 'redo', description: '撤销最近一次回滚' },
      ...promptTemplates,
    ]
    return all.filter((c) => c.name.toLowerCase().startsWith(q)).slice(0, 6)
  })()
  return (
    <footer className="composer">
      {/* / 命令提示（P3-3）：模板 + undo/redo */}
      {slashMatches && slashMatches.length > 0 && (
        <div className="slash-hints" role="listbox" aria-label="可用命令">
          {slashMatches.map((c) => (
            <button
              key={c.name}
              className="slash-hint"
              role="option"
              aria-selected="false"
              onClick={() => { onInputChange(`/${c.name} `) }}
            >
              <code>/{c.name}</code>
              <span>{c.description}</span>
            </button>
          ))}
        </div>
      )}
      {/* 工具调用进行中提示 */}
      {toolActivity && (
        <div className="tool-activity">🛠 {toolActivity}</div>
      )}
      {/* 待发送附件预览（多模态输入） */}
      {pendingAttachments.length > 0 && (
        <div className="attach-preview">
          {pendingAttachments.map((a, i) => (
            <div key={i} className="attach-chip">
              {a.type === 'image'
                ? <img className="attach-thumb" src={a.data} alt={a.name} />
                : <span className="attach-fileicon">📄</span>}
              <span className="attach-name" title={a.name}>{a.name}</span>
              <button className="attach-remove" onClick={() => onRemoveAttachment(i)}>×</button>
            </div>
          ))}
        </div>
      )}
      <textarea
        value={input}
        onChange={(e) => onInputChange(e.target.value)}
        onKeyDown={onKeyDown}
        placeholder={
          streaming
            ? '回复生成中… 仍可输入，Enter 排队（本轮结束后自动发送）'
            : '输入消息，Enter 发送，Shift+Enter 换行'
        }
        rows={2}
      />
      <div className="composer-toolbar">
        <div className="composer-left">
          <input
            ref={fileInputRef}
            type="file"
            multiple
            accept="image/*,.txt,.md,.markdown,.json,.csv,.tsv,.log,.xml,.yaml,.yml,.js,.ts,.go,.py,.rs,.c,.cpp,.h,.java,.sql,.toml,.ini,.sh,.bat,.env,.gitignore"
            style={{ display: 'none' }}
            onChange={(e) => { onAttachFiles(e.target.files); e.target.value = '' }}
          />
          <button className="attach-btn" title="附加图片/文本文件" aria-label="附加图片或文本文件"
            onClick={() => fileInputRef.current?.click()}>📎</button>
          <label className="scoped-toggle" title="本次发送临时切换 deepseek-reasoner（R1），不影响全局设置">
            <input
              type="checkbox"
              id="scoped-reasoner"
              checked={scopedReasoner}
              onChange={(e) => onScopedReasonerChange(e.target.checked)}
              disabled={streaming}
              aria-label="本次 R1 深度思考"
            />
            <span>本次 R1 深度思考</span>
          </label>
          {/* 上下文用量（P0-2）：显示估算占用与窗口，接近阈值时提示可压缩 */}
          {contextStats && !streaming && (
            <span
              className={`ctx-meter ${contextStats.needsCompaction ? 'ctx-warn' : ''}`}
              title={
                `估算占用 ${contextStats.tokensUsed} / 窗口 ${contextStats.contextWindow} tokens` +
                `（预留 ${contextStats.reserveTokens}，保留最近 ${contextStats.keepTokens}）` +
                (contextStats.compacted ? `；已压缩，摘要 ${contextStats.summaryTokens} tokens` : '')
              }
            >
              {fmtTokens(contextStats.tokensUsed)} / {fmtTokens(contextStats.contextWindow)}
              {contextStats.needsCompaction && ' · 建议压缩'}
            </span>
          )}
          {contextStats && !streaming && (contextStats.needsCompaction || contextStats.compacted) && (
            <button
              className="ctx-compact-btn"
              title="把较早的对话摘要化以腾出上下文窗口（不删除本地历史）"
              aria-label="压缩上下文"
              disabled={compacting}
              onClick={onCompactContext}
            >
              {compacting ? '压缩中…' : '压缩上下文'}
            </button>
          )}
          {/* 最近一次请求的 token 计量（P0-4）+ 会话累计 */}
          {lastUsage && !streaming && (lastUsage.totalTokens > 0 || lastUsage.promptTokens > 0 || lastUsage.completionTokens > 0) && (
            <span
              className="usage-meter"
              title={
                `上次请求：输入 ${lastUsage.promptTokens} / 输出 ${lastUsage.completionTokens} tokens` +
                (lastUsage.cachedTokens ? `（缓存命中 ${lastUsage.cachedTokens}）` : '') +
                (lastUsage.reasoningTokens ? `（推理 ${lastUsage.reasoningTokens}）` : '')
              }
            >
              ↑{fmtTokens(lastUsage.promptTokens)} ↓{fmtTokens(lastUsage.completionTokens)}
            </span>
          )}
          {usageSummary && usageSummary.totalTokens > 0 && !streaming && (
            <span
              className="usage-meter usage-total"
              title={`本会话累计：输入 ${usageSummary.promptTokens} / 输出 ${usageSummary.completionTokens} / 共 ${usageSummary.totalTokens} tokens（${usageSummary.messages} 条带计量消息` +
                (usageSummary.cachedTokens ? `，缓存 ${usageSummary.cachedTokens}` : '') + '）' +
                (fmtCost(usageSummary.cost, usageSummary.currency)
                  ? `\n估算费用 ${fmtCost(usageSummary.cost, usageSummary.currency)}（${usageSummary.pricedMessages} 条消息有价格；按本地 pricing.json 单价折算，非 provider 账单）`
                  : '\n未配置模型单价，不显示费用')}
            >
              Σ{fmtTokens(usageSummary.totalTokens)}
              {fmtCost(usageSummary.cost, usageSummary.currency) && (
                <span className="usage-cost"> {fmtCost(usageSummary.cost, usageSummary.currency)}</span>
              )}
            </span>
          )}
        </div>
        {streaming && (
          <button
            className="send-btn stop-btn"
            onClick={onStop}
            title="停止生成（保留已输出内容，Esc）"
            aria-label="停止生成"
          >
            停止
          </button>
        )}
        <button
          className="send-btn"
          onClick={onSend}
          disabled={!input.trim() && pendingAttachments.length === 0}
          title={streaming ? '排队：本轮结束后自动发送 (Enter)' : '发送 (Enter)'}
          aria-label={streaming ? '排队发送' : '发送消息'}
        >
          {streaming ? '排队' : '发送'}
        </button>
      </div>
      {(queuedCount > 0 || queueNotice) && (
        <div className="queue-hint" role="status">
          📥 {queueNotice ?? `已排队 ${queuedCount} 条：本轮结束后自动发送`}
          {queuedItems.length > 0 && (
            <ul className="queue-items">
              {queuedItems.map((q) => (
                <li key={q.id} className="queue-item">
                  <span className="queue-item-text" title={q.text}>{q.text}</span>
                  <button
                    className="queue-item-remove"
                    title="撤回这条排队消息"
                    aria-label="撤回排队消息"
                    onClick={() => onUnqueue(q.id)}
                  >
                    ✕
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
      {planMode && (
        <div className="plan-mode-hint" role="status">
          📐 <b>计划模式已开启</b>：本轮只调研与规划，不执行改动。
          完成调研后用 <code>exit_plan_mode</code> 提交计划供审阅，
          或 <button className="link-btn" onClick={() => onTogglePlanMode(false)}>/plan off</button> 直接退出。
        </div>
      )}
      <ModelPanel {...model} />
    </footer>
  )
}
