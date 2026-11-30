// virtualWindow.ts —— 虚拟滚动的窗口计算（纯函数，无 React 依赖）。
//
// 从 hooks/useVirtualScroll.ts 抽出：原实现把「算窗口」和「管 DOM/状态」混在一起，
// 逻辑无法单测（要测就得造 jsdom + ResizeObserver + rAF）。抽成纯函数后，
// 窗口边界、缓冲区、offset 计算都可以用普通断言覆盖。
//
// 语义与旧实现完全一致（抽出时不改行为）：
//   - 未测量高度的消息按 VIRTUAL_ITEM_HEIGHT 估算
//   - 上/下各留 VIRTUAL_BUFFER 条缓冲，避免快速滚动时露白
//   - containerHeight 未知（=0）时返回全量消息（首帧不裁剪）

export const VIRTUAL_ITEM_HEIGHT = 130
export const VIRTUAL_BUFFER = 5

export interface VirtualWindowResult {
  startIndex: number
  endIndex: number
  offsetTop: number
  offsetBottom: number
  // 是否发生了裁剪（false = 全量渲染，调用方不需要 spacer）
  trimmed: boolean
}

export function computeVirtualWindow(
  count: number,
  heights: number[],
  scrollTop: number,
  containerHeight: number,
): VirtualWindowResult {
  const none: VirtualWindowResult = { startIndex: 0, endIndex: Math.max(0, count - 1), offsetTop: 0, offsetBottom: 0, trimmed: false }
  if (count <= 0 || containerHeight <= 0) return none

  const cumulative: number[] = []
  let cum = 0
  for (let i = 0; i < count; i++) {
    cum += heights[i] || VIRTUAL_ITEM_HEIGHT
    cumulative.push(cum)
  }
  const totalHeight = cum

  // 审计 B11（2026-11-16）：cumulative 严格递增，定位用二分（upperBound），
  // 替换两次 O(n) 线性扫描。滚动位置越过计算总高（测量回写滞后的一帧）时
  // upperBound 返回 count——旧实现两个循环都不 break，startIndex 落回 0
  // 造成一帧全量渲染；现在 clamp 到末尾缓冲区。
  const upperBound = (target: number): number => {
    let lo = 0
    let hi = cumulative.length
    while (lo < hi) {
      const mid = (lo + hi) >>> 1
      if (cumulative[mid] > target) hi = mid
      else lo = mid + 1
    }
    return lo
  }

  const topTarget = Math.max(0, scrollTop - VIRTUAL_BUFFER * VIRTUAL_ITEM_HEIGHT)
  const topIdx = upperBound(topTarget)
  const startIndex = topIdx >= count
    ? Math.max(0, count - 1 - VIRTUAL_BUFFER) // 越过总高：钉在末尾缓冲区
    : Math.max(0, topIdx - VIRTUAL_BUFFER)

  const bottomTarget = scrollTop + containerHeight + VIRTUAL_BUFFER * VIRTUAL_ITEM_HEIGHT
  const bottomIdx = upperBound(bottomTarget)
  const endIndex = bottomIdx >= count
    ? count - 1
    : Math.min(count - 1, bottomIdx + VIRTUAL_BUFFER)

  return {
    startIndex,
    endIndex,
    offsetTop: startIndex > 0 ? cumulative[startIndex - 1] : 0,
    offsetBottom: totalHeight - cumulative[endIndex],
    trimmed: startIndex > 0 || endIndex < count - 1,
  }
}
