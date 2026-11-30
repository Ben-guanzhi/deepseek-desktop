import { useCallback, useEffect, useMemo, useRef, useState, type UIEvent } from 'react'
import type { UIMessage } from '../types'
import { computeVirtualWindow, VIRTUAL_ITEM_HEIGHT } from '../virtualWindow'

// useVirtualScroll 封装聊天消息列表的虚拟滚动：
// 测量真实高度、按可视区裁剪消息、维持自动滚动到底部。
//
// 修复（ANALYSIS.md §2 F3）：旧实现把 scrollTop / 高度都只写进 ref，
// 而可见区间在渲染期读 ref —— ref 变化不触发 React 重渲染，导致
// 「滚动时列表内容根本不换」、首次渲染 containerHeight=0 全量渲染。
// 现改为 state 驱动重算 + ResizeObserver 首测 + 高度 Map 清理。
export function useVirtualScroll(messages: UIMessage[], streamText: string, streamReason: string) {
  const containerRef = useRef<HTMLDivElement>(null)
  const messageHeightsRef = useRef<Map<string, number>>(new Map())
  const [, setHeightsVersion] = useState(0)
  const [scrollTop, setScrollTop] = useState(0)
  const [containerHeight, setContainerHeight] = useState(0)
  const autoScrollRef = useRef(true)
  const rafRef = useRef<number | null>(null)

  // 测量单条消息实际 DOM 高度：变化时写 state 版本号，触发可见区间重算。
  const measureMessageHeight = useCallback((messageId: string, element: HTMLDivElement | null) => {
    if (!element) return
    const height = element.offsetHeight
    const prev = messageHeightsRef.current.get(messageId)
    if (prev !== height) {
      messageHeightsRef.current.set(messageId, height)
      setHeightsVersion(v => v + 1)
    }
  }, [])

  // 清理已不在列表中的消息高度条目，避免 Map 单调增长（会话切换会重新 genId）。
  useEffect(() => {
    const live = new Set(messages.map(m => m.id))
    const map = messageHeightsRef.current
    let changed = false
    for (const id of map.keys()) {
      if (!live.has(id)) {
        map.delete(id)
        changed = true
      }
    }
    if (changed) setHeightsVersion(v => v + 1)
  }, [messages])

  // 容器高度：挂载后首测 + ResizeObserver（窗口/布局变化自动更新），
  // 不再依赖「用户先滚一下」才生效。
  useEffect(() => {
    const el = containerRef.current
    if (!el) return
    const measure = () => setContainerHeight(el.clientHeight)
    measure()
    if (typeof ResizeObserver !== 'undefined') {
      const ro = new ResizeObserver(measure)
      ro.observe(el)
      return () => ro.disconnect()
    }
    window.addEventListener('resize', measure)
    return () => window.removeEventListener('resize', measure)
  }, [])

  // 滚动事件：写 state 触发重渲染（虚拟窗口随滚动更新）。
  const handleListScroll = useCallback((e: UIEvent<HTMLDivElement>) => {
    const target = e.target as HTMLDivElement
    setScrollTop(target.scrollTop)
    const { scrollHeight, clientHeight } = target
    autoScrollRef.current = scrollHeight - clientHeight - target.scrollTop < 100
  }, [])

  const scrollToBottom = useCallback(() => {
    const el = containerRef.current
    if (el && autoScrollRef.current) {
      el.scrollTop = el.scrollHeight
    }
  }, [])

  // rAF 合并：流式每个 token 只触发一次滚动，避免强制布局读写风暴。
  const scrollToBottomRaf = useCallback(() => {
    if (rafRef.current !== null) return
    rafRef.current = requestAnimationFrame(() => {
      rafRef.current = null
      scrollToBottom()
    })
  }, [scrollToBottom])

  useEffect(() => {
    scrollToBottomRaf()
    return () => {
      if (rafRef.current !== null) {
        cancelAnimationFrame(rafRef.current)
        rafRef.current = null
      }
    }
  }, [messages, streamText, streamReason, scrollToBottomRaf])

  // 兼容旧 props：保留显式测量入口（现在由 ResizeObserver 承担主要职责）。
  const measureContainerHeight = useCallback(() => {
    const el = containerRef.current
    if (el) setContainerHeight(el.clientHeight)
  }, [])

  // 计算可见消息范围（渲染期同步计算；scrollTop/containersHeight 均为 state）。
  // 纯计算已抽到 virtualWindow.ts（可单测），这里只负责把测量高度喂进去。
  // 审计 G3（2026-11-17）：heights 数组经 useMemo 缓存——messages 引用不变时
  // 复用上一次的数组（此前每次渲染都重建 O(n) 数组，流式每 token 一帧 × 万条
  // 会话的浪费不可忽视；messages 变化时由 useMemo 依赖自动失效）。
  const heights = useMemo(
    () => messages.map(m => messageHeightsRef.current.get(m.id) || VIRTUAL_ITEM_HEIGHT),
    [messages],
  )
  const win = computeVirtualWindow(
    messages.length,
    heights,
    scrollTop,
    containerHeight,
  )

  return {
    containerRef,
    measureMessageHeight,
    handleListScroll,
    measureContainerHeight,
    virtualMessages: messages.slice(win.startIndex, win.endIndex + 1),
    virtualOffsetTop: win.offsetTop,
    virtualOffsetBottom: win.offsetBottom,
  }
}
