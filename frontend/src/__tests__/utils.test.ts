import { describe, it, expect } from 'vitest'
import { fmtCtx } from '../utils'
import { genId } from '../types'

describe('fmtCtx', () => {
  it('0 返回空串（未知窗口不画成 0）', () => {
    expect(fmtCtx(0)).toBe('')
  })

  it('< 1K 原样显示', () => {
    expect(fmtCtx(1)).toBe('1')
    expect(fmtCtx(512)).toBe('512')
    expect(fmtCtx(1023)).toBe('1023')
  })

  it('>= 1K 用 K（四舍五入）', () => {
    expect(fmtCtx(1024)).toBe('1K')
    expect(fmtCtx(32768)).toBe('32K')
    expect(fmtCtx(262144)).toBe('256K')
  })

  it('>= 1M 用 M', () => {
    expect(fmtCtx(1048576)).toBe('1M')
    expect(fmtCtx(2097152)).toBe('2M')
  })

  it('边界：1M 走 M 分支而不是 1024K', () => {
    expect(fmtCtx(1048576)).not.toBe('1024K')
  })
})

describe('genId', () => {
  it('生成非空字符串', () => {
    expect(typeof genId()).toBe('string')
    expect(genId().length).toBeGreaterThan(0)
  })

  it('不同调用不重复（用于 React key 与删除定位）', () => {
    const ids = new Set(Array.from({ length: 1000 }, () => genId()))
    expect(ids.size).toBe(1000)
  })
})
