import { describe, it, expect } from 'vitest'
import { computeVirtualWindow, VIRTUAL_ITEM_HEIGHT, VIRTUAL_BUFFER } from '../virtualWindow'

// 虚拟滚动窗口计算的单测。这些边界在真实浏览器里极难稳定复现
// （要造 DOM 高度 + 滚动位置），但逻辑本身是纯函数，可以精确断言。

describe('computeVirtualWindow', () => {
  it('containerHeight 未知（0）时返回全量，不裁剪', () => {
    const w = computeVirtualWindow(100, Array(100).fill(130), 0, 0)
    expect(w.startIndex).toBe(0)
    expect(w.endIndex).toBe(99)
    expect(w.trimmed).toBe(false)
  })

  it('空列表安全', () => {
    const w = computeVirtualWindow(0, [], 0, 800)
    expect(w.startIndex).toBe(0)
    expect(w.endIndex).toBe(0)
    expect(w.trimmed).toBe(false)
  })

  it('全部可见时不裁剪（offset 均为 0）', () => {
    const w = computeVirtualWindow(5, Array(5).fill(100), 0, 1000)
    expect(w.startIndex).toBe(0)
    expect(w.endIndex).toBe(4)
    expect(w.offsetTop).toBe(0)
    expect(w.offsetBottom).toBe(0)
    expect(w.trimmed).toBe(false)
  })

  it('滚动到中部时上下都留缓冲，offset 正确', () => {
    // 100 条 × 100px = 10000px 总高；视口 1000px
    const heights = Array(100).fill(100)
    const w = computeVirtualWindow(100, heights, 4000, 1000)
    // cumulative[i] = (i+1)*100
    // topTarget = 4000 - 5*130 = 3350 → 第一个 > 3350 的是 i=33 (3400)
    // startIndex = 33 - 5 = 28
    expect(w.startIndex).toBe(28)
    // bottomTarget = 4000 + 1000 + 650 = 5650 → 第一个 > 5650 的是 i=56 (5700)
    // endIndex = 56 + 5 = 61
    expect(w.endIndex).toBe(61)
    expect(w.offsetTop).toBe(28 * 100)
    expect(w.offsetBottom).toBe((100 - 1 - 61) * 100)
    expect(w.trimmed).toBe(true)
  })

  it('offset 之和 + 可见区高度 = 总高（spacer 不重叠不留缝）', () => {
    const heights = Array(50).fill(80)
    const w = computeVirtualWindow(50, heights, 1200, 600)
    const visibleHeight = heights.slice(w.startIndex, w.endIndex + 1).reduce((a, b) => a + b, 0)
    expect(w.offsetTop + visibleHeight + w.offsetBottom).toBe(50 * 80)
  })

  it('缺少测量高度时回退到默认估算高度', () => {
    const heights = new Array(20).fill(0) // 全未测量
    const w = computeVirtualWindow(20, heights, 0, 800)
    // 用默认高度 130 参与计算：topTarget=0 → startIndex=0
    expect(w.startIndex).toBe(0)
    // cumulative[i] = (i+1)*130；bottomTarget = 0 + 800 + 650 = 1450
    // 第一个 > 1450 的是 i=11 (1560) → endIndex = min(19, 11+5) = 16
    expect(w.endIndex).toBe(Math.min(19, 11 + VIRTUAL_BUFFER))
    expect(VIRTUAL_ITEM_HEIGHT).toBe(130)
  })

  it('滚动到最底部时 endIndex 到达末尾', () => {
    const heights = Array(200).fill(100)
    const total = 200 * 100
    const w = computeVirtualWindow(200, heights, total - 500, 500)
    expect(w.endIndex).toBe(199)
    expect(w.offsetBottom).toBe(0)
  })

  it('负数 scrollTop 不会让 startIndex 越界', () => {
    const w = computeVirtualWindow(30, Array(30).fill(100), -500, 800)
    expect(w.startIndex).toBe(0)
    expect(w.offsetTop).toBe(0)
  })

  it('endIndex 与 startIndex 的顺序不会颠倒（极端小的视口）', () => {
    const w = computeVirtualWindow(10, Array(10).fill(1000), 5000, 1)
    expect(w.endIndex).toBeGreaterThanOrEqual(w.startIndex)
  })
})
