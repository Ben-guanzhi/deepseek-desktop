import { useEffect } from 'react'

// useEscapeClose 模态的 Esc 关闭（全局唯一语义：Esc = 关闭最上层弹窗）。
//
// 为什么是 hook 而不是各写一遍：P5-3 时间线 / P5-4 worktree / 备份管理三个模态
// 此前都只支持「点遮罩关闭」，只有 ConfirmDialog 支持 Esc——行为不一致。
// 且实测中（2026-11-11）用户按 Esc 时焦点若不在应用内，遮罩点击也容易失效，
// 键盘 Escape 是最可预期的方式。
//
// 依赖数组与 useEffect 相同：onClose 变化时重新绑定。
export default function useEscapeClose(onClose: () => void) {
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        e.stopPropagation()
        onClose()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])
}