import { describe, it, expect, vi } from 'vitest'
import { renderHook } from '@testing-library/react'
import useEscapeClose from '../useEscapeClose'

// useEscapeClose 是三个模态（时间线 / worktree / 备份）+ ConfirmDialog 共用的
// Esc 关闭语义。这里验证它真的绑在 window 上、真的阻止冒泡、并在卸载时解绑。
describe('useEscapeClose', () => {
  it('按 Escape 时调用 onClose', () => {
    const onClose = vi.fn()
    renderHook(() => useEscapeClose(onClose))
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('非 Escape 键不触发', () => {
    const onClose = vi.fn()
    renderHook(() => useEscapeClose(onClose))
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }))
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'a' }))
    expect(onClose).not.toHaveBeenCalled()
  })

  it('阻止默认行为与冒泡（避免与全局 Esc 停止生成冲突）', () => {
    const onClose = vi.fn()
    renderHook(() => useEscapeClose(onClose))
    const e = new KeyboardEvent('keydown', { key: 'Escape', cancelable: true })
    const stopSpy = vi.spyOn(e, 'stopPropagation')
    window.dispatchEvent(e)
    expect(e.defaultPrevented).toBe(true)
    expect(stopSpy).toHaveBeenCalled()
  })

  it('卸载后不再响应', () => {
    const onClose = vi.fn()
    const { unmount } = renderHook(() => useEscapeClose(onClose))
    unmount()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(onClose).not.toHaveBeenCalled()
  })

  it('onClose 变化时重新绑定到新回调', () => {
    const first = vi.fn()
    const second = vi.fn()
    const { rerender } = renderHook(({ cb }) => useEscapeClose(cb), {
      initialProps: { cb: first },
    })
    rerender({ cb: second })
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(first).not.toHaveBeenCalled()
    expect(second).toHaveBeenCalledTimes(1)
  })
})
