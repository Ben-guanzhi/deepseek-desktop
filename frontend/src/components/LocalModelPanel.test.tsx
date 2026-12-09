import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import LocalModelPanel from './LocalModelPanel'
import type { LocalModelState } from './LocalModelPanel'

// B2 slice (Series 7): headless acceptance for the "unsupported first-start"
// experience. Screenshot/pixel-diff are BLOCKED (no playwright installed);
// DOM/semantic-tree assertions are used instead — recorded honestly in the
// slice result (not silently substituted as screenshots).

describe('LocalModelPanel — unsupported first-start experience (B2)', () => {
  it('renders the unsupported state with the S2 guidance wording', () => {
    render(
      <LocalModelPanel
        state="unsupported"
        detail="no GPU device exposed"
        guideText="当前运行组件暂不支持此显卡架构，请在兼容版本发布后更新本地模型运行组件。"
      />,
    )
    expect(screen.getByText('暂不支持')).toBeTruthy()
    expect(
      screen.getByText('当前运行组件暂不支持此显卡架构，请在兼容版本发布后更新本地模型运行组件。'),
    ).toBeTruthy()
    expect(screen.getByText('no GPU device exposed')).toBeTruthy()
  })

  it('renders the update-runtime-component guide button when handler provided', () => {
    render(<LocalModelPanel state="unsupported" onUpdateGuide={() => {}} />)
    expect(screen.getByText('更新本地模型运行组件')).toBeTruthy()
  })

  it('does NOT render the guide block in the supported state', () => {
    render(<LocalModelPanel state="supported" />)
    expect(screen.getByText('本地模型运行就绪')).toBeTruthy()
    expect(screen.queryByText('更新本地模型运行组件')).toBeNull()
  })

  it('renders degraded state with limited-run notice', () => {
    render(<LocalModelPanel state="degraded" />)
    expect(screen.getByText('本地模型运行受限（降级档位）')).toBeTruthy()
  })

  it('renders detection-failed state with guidance', () => {
    render(<LocalModelPanel state="detect-failed" detail="hardware probe unreadable" />)
    expect(screen.getByText('硬件检测失败')).toBeTruthy()
    expect(screen.getByText('当前运行组件暂不支持此显卡架构，请在兼容版本发布后更新本地模型运行组件。')).toBeTruthy()
  })

  // Semantic-tree snapshot: the full DOM structure of the unsupported state
  // for pixel-diff replacement (recorded honestly — screenshots BLOCKED).
  it('exports semantic structure of the unsupported state', () => {
    const { container } = render(
      <LocalModelPanel state="unsupported" detail="no GPU device exposed" />,
    )
    const tree = container.querySelector('.local-model-panel')?.outerHTML ?? ''
    expect(tree).toContain('data-state="unsupported"')
    expect(tree).toContain('local-model-state')
    expect(tree).toContain('local-model-guide')
  })
})