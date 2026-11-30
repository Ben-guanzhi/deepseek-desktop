import type { HubModel, HubReasoningEffort } from '../../bindings/deepseek-desktop'
import { MODEL_OPTIONS } from '../types'
import { fmtCtx } from '../utils'

export interface ModelPanelProps {
  open: boolean
  onToggle: () => void
  streaming: boolean
  switchable: boolean
  provider: string
  label: string
  effort?: HubReasoningEffort
  search: string
  onSearchChange: (value: string) => void
  models: HubModel[]
  selectedModel: string
  onSelect: (id: string) => void
}

// ModelPanel 输入窗口底部的模型切换栏与模型目录面板。
export default function ModelPanel({
  open,
  onToggle,
  streaming,
  switchable,
  provider,
  label,
  effort,
  search,
  onSearchChange,
  models,
  selectedModel,
  onSelect,
}: ModelPanelProps) {
  return (
    <div className="model-bar">
      <button
        className="model-bar-btn"
        onClick={onToggle}
        disabled={streaming}
        title="切换模型"
      >
        <span className="model-bar-provider">{provider || (switchable ? '网关' : '直连')}</span>
        <span className="model-bar-name">{label}</span>
        {effort && effort.openaiEfforts?.length > 0 && (
          <span className="model-bar-effort">{effort.default || effort.openaiEfforts[0]}</span>
        )}
        <span className="model-bar-caret">{open ? '▴' : '▾'}</span>
      </button>
      {open && (
        <div className="model-panel">
          {switchable ? (
            <>
              <input
                className="search-input"
                placeholder="搜索模型（名称 / provider / ID）…"
                value={search}
                onChange={(e) => onSearchChange(e.target.value)}
                autoFocus
              />
              <div className="model-panel-list">
                {models.length === 0 && <div className="model-panel-empty">无匹配模型</div>}
                {Array.from(new Set(models.map((m) => m.ownedBy))).map((owner) => (
                  <div key={owner} className="model-group">
                    <div className="model-group-label">{owner}</div>
                    {models.filter((m) => m.ownedBy === owner).map((m) => (
                      <button
                        key={m.id}
                        className={`model-option ${m.id === selectedModel ? 'active' : ''}`}
                        onClick={() => onSelect(m.id)}
                      >
                        <span className="model-option-name">{m.name}</span>
                        <span className="model-option-meta">
                          {fmtCtx(m.contextWindow)}{m.hasReasoning ? ' ·R' : ''}
                        </span>
                      </button>
                    ))}
                  </div>
                ))}
              </div>
            </>
          ) : (
            <div className="model-panel-list">
              {MODEL_OPTIONS.map((m) => (
                <button
                  key={m.value}
                  className={`model-option ${m.value === selectedModel ? 'active' : ''}`}
                  onClick={() => onSelect(m.value)}
                >
                  <span className="model-option-name">{m.label}</span>
                </button>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
