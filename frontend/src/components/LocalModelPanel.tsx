import { useEffect, useState } from 'react'

// LocalModelUnsupportedPanel — Series 7 B2 slice (EXERCISE spike).
// First-start "unsupported hardware" experience: detection state display +
// guidance to update the local model runtime component (mirrors the reference
// screenshot failure states S1/S2, registered as first-class scenarios).
//
// This component is a SPIKE: not wired into the main app, not merged to
// mainline without implementation authorization.

export type LocalModelState = 'supported' | 'degraded' | 'unsupported' | 'detect-failed'

export interface LocalModelPanelProps {
  state: LocalModelState
  /** Machine-readable detail from the hardware probe (counts only, desensitized). */
  detail?: string
  /** Guidance text shown in the unsupported state (mirrors screenshot S2). */
  guideText?: string
  /** Optional callback when the user clicks the update-runtime guide. */
  onUpdateGuide?: () => void
}

const STATE_LABELS: Record<LocalModelState, string> = {
  supported: '本地模型运行就绪',
  degraded: '本地模型运行受限（降级档位）',
  unsupported: '暂不支持',
  'detect-failed': '硬件检测失败',
}

const DEFAULT_GUIDE = '当前运行组件暂不支持此显卡架构，请在兼容版本发布后更新本地模型运行组件。'

export default function LocalModelPanel({
  state,
  detail,
  guideText,
  onUpdateGuide,
}: LocalModelPanelProps) {
  const label = STATE_LABELS[state] ?? state
  const guide = guideText ?? DEFAULT_GUIDE
  const [rendered, setRendered] = useState(false)
  useEffect(() => setRendered(true), [])

  return (
    <div className="local-model-panel" data-state={state} role="status">
      <div className="local-model-state">{label}</div>
      {detail ? <div className="local-model-detail">{detail}</div> : null}
      {state === 'unsupported' || state === 'detect-failed' ? (
        <div className="local-model-guide">
          {guide}
          {onUpdateGuide ? (
            <button className="local-model-update-btn" onClick={onUpdateGuide}>
              更新本地模型运行组件
            </button>
          ) : null}
        </div>
      ) : null}
      {rendered ? null : null}
    </div>
  )
}
