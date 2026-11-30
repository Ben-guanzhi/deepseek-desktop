// 格式化上下文窗口（1048576 → 1M / 262144 → 256K）。
export function fmtCtx(n: number) {
  if (!n) return ''
  if (n >= 1048576) return `${Math.round(n / 1048576)}M`
  if (n >= 1024) return `${Math.round(n / 1024)}K`
  return `${n}`
}
