// cost.ts —— 费用估算的展示格式化。
//
// 与 Go 侧 pricing.go 的 FormatCost 保持一致的量级切换规则，
// 这样「后端算出的金额」和「前端显示的字符串」不会出现两套口径。
//
// 关键约定：
//  - amount <= 0 或无币种 → 返回空串，调用方据此**不显示**金额，
//    绝不把「没有价格」画成「0 / 免费」。
//  - 未知币种显示币种代码前缀，避免让人误判成美元或人民币。

// 未知/缺失币种返回空串。签名允许 null/undefined：调用方（fmtCost）
// 传入的 currency 本身就可能为空，且实现已用 `|| ''` 兜底——
// 类型与运行时行为应当一致。
export function currencySymbol(currency: string | null | undefined): string {
  switch ((currency || '').toUpperCase()) {
    case 'USD':
      return '$'
    case 'CNY':
    case 'RMB':
      return '¥'
    default:
      return ''
  }
}

// fmtCost 把金额格式化为便于阅读的短字符串；0 或未知返回空串。
export function fmtCost(amount: number | null | undefined, currency: string | null | undefined): string {
  if (!amount || amount <= 0) return ''
  const cur = (currency || '').toUpperCase()
  const sym = currencySymbol(cur) || (cur ? `${cur} ` : '')
  if (!sym) return '' // 完全没有币种信息时不显示，避免出现无单位数字
  if (amount < 0.000001) return `${sym}${amount.toExponential(2)}`
  if (amount < 0.01) return `${sym}${amount.toFixed(6)}`
  if (amount < 1) return `${sym}${amount.toFixed(4)}`
  return `${sym}${amount.toFixed(2)}`
}