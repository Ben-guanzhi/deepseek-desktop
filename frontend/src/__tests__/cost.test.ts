import { describe, it, expect } from 'vitest'
import { currencySymbol, fmtCost } from '../cost'

// 费用展示的**核心约定**（与 README/ANALYSIS 一致）：
// 「没有价格」绝不能画成「0 / 免费」——0 会被用户读成免费。
describe('currencySymbol', () => {
  it('已知币种返回符号', () => {
    expect(currencySymbol('USD')).toBe('$')
    expect(currencySymbol('CNY')).toBe('¥')
    expect(currencySymbol('RMB')).toBe('¥')
  })

  it('大小写不敏感', () => {
    expect(currencySymbol('usd')).toBe('$')
    expect(currencySymbol('cny')).toBe('¥')
  })

  it('未知/空币种返回空串', () => {
    expect(currencySymbol('')).toBe('')
    expect(currencySymbol('EUR')).toBe('')
    expect(currencySymbol(undefined)).toBe('')
  })
})

describe('fmtCost', () => {
  it('金额 <= 0 返回空串（不显示 0，避免被读成免费）', () => {
    expect(fmtCost(0, 'USD')).toBe('')
    expect(fmtCost(0.0, 'CNY')).toBe('')
    expect(fmtCost(-1, 'USD')).toBe('')
  })

  it('null / undefined 返回空串', () => {
    expect(fmtCost(null, 'USD')).toBe('')
    expect(fmtCost(undefined, 'USD')).toBe('')
  })

  it('缺币种返回空串（不出现无单位数字）', () => {
    expect(fmtCost(1.23, '')).toBe('')
    expect(fmtCost(1.23, null)).toBe('')
    expect(fmtCost(1.23, undefined)).toBe('')
  })

  it('未知币种显示代码前缀，避免被误判成美元', () => {
    expect(fmtCost(1.5, 'EUR')).toBe('EUR 1.50')
  })

  it('极小金额用科学计数法（否则 toFixed 会显示成 0）', () => {
    expect(fmtCost(0.00000012, 'USD')).toBe('$1.20e-7')
  })

  it('量级切换：< 0.01 用 6 位，< 1 用 4 位，>= 1 用 2 位', () => {
    expect(fmtCost(0.000969, 'USD')).toBe('$0.000969')
    expect(fmtCost(0.5, 'USD')).toBe('$0.5000')
    expect(fmtCost(12.345, 'USD')).toBe('$12.35')
    expect(fmtCost(1234.5, 'CNY')).toBe('¥1234.50')
  })

  it('与 Go 侧 FormatCost 的口径一致（README 声明的契约）', () => {
    // Go: amount < 0.000001 -> Exponential(2)；< 0.01 -> Fixed(6)；< 1 -> Fixed(4)；否则 Fixed(2)
    expect(fmtCost(0.0000005, 'USD')).toBe('$5.00e-7')
    expect(fmtCost(0.009999, 'USD')).toBe('$0.009999')
    expect(fmtCost(0.9999, 'USD')).toBe('$0.9999')
    expect(fmtCost(1, 'USD')).toBe('$1.00')
  })
})
