import { describe, it, expect } from 'vitest'
import {
  classifyAttachment,
  shouldScaleImage,
  ATTACH_LIMITS,
} from './attachments'

// A2 附件路由回归：PDF / 图片 / 文本 / 不支持 的判定与超限拒绝。
// 这些判断从 App.tsx 抽到 attachments.ts 就是为了可单测——
// 真正的 FileReader / canvas / Go 绑定在 jsdom 里跑不了。
describe('classifyAttachment', () => {
  it('按 MIME 识别 PDF', () => {
    const d = classifyAttachment({ name: 'a.pdf', mime: 'application/pdf', size: 1024 })
    expect(d.kind).toBe('pdf')
    expect(d.rejected).toBeNull()
  })

  it('MIME 缺失时按扩展名兜底识别 PDF', () => {
    const d = classifyAttachment({ name: 'report.PDF', mime: '', size: 1024 })
    expect(d.kind).toBe('pdf')
  })

  it('PDF 超 20MB 拒绝并给出原因', () => {
    const d = classifyAttachment({ name: 'big.pdf', mime: 'application/pdf', size: ATTACH_LIMITS.pdf + 1 })
    expect(d.kind).toBe('pdf')
    expect(d.rejected).toContain('过大')
    expect(d.rejected).toContain('big.pdf')
  })

  it('按 MIME 前缀识别图片', () => {
    expect(classifyAttachment({ name: 'x.png', mime: 'image/png', size: 100 }).kind).toBe('image')
    expect(classifyAttachment({ name: 'x.webp', mime: 'image/webp', size: 100 }).kind).toBe('image')
  })

  it('图片超 8MB 拒绝', () => {
    const d = classifyAttachment({ name: 'huge.png', mime: 'image/png', size: ATTACH_LIMITS.image + 1 })
    expect(d.rejected).toContain('图片过大')
  })

  it('文本按 MIME 与扩展名识别', () => {
    expect(classifyAttachment({ name: 'a.txt', mime: 'text/plain', size: 10 }).kind).toBe('text')
    expect(classifyAttachment({ name: 'a.go', mime: '', size: 10 }).kind).toBe('text')
    expect(classifyAttachment({ name: 'a.json', mime: 'application/json', size: 10 }).kind).toBe('text')
  })

  it('MIME 为空时按扩展名白名单判定（未知扩展名回退为文本，尽力而为）', () => {
    // TEXT_MIME 的 `|$` 分支：空/未知 MIME 走文本路径（best-effort），
    // 这是原始实现的行为——二进制文件会因体积上限或乱码被挡在后续环节。
    expect(classifyAttachment({ name: 'a.unknownext', mime: '', size: 10 }).kind).toBe('text')
    // 但已知非文本 MIME 不受扩展名白名单影响
    expect(classifyAttachment({ name: 'a.unknownext', mime: 'application/octet-stream', size: 10 }).kind).toBe('unsupported')
  })

  it('文本超 200KB 拒绝', () => {
    const d = classifyAttachment({ name: 'big.log', mime: 'text/plain', size: ATTACH_LIMITS.text + 1 })
    expect(d.rejected).toContain('200KB')
  })

  it('不支持的类型', () => {
    expect(classifyAttachment({ name: 'a.exe', mime: 'application/octet-stream', size: 10 }).kind).toBe('unsupported')
    expect(classifyAttachment({ name: 'a.zip', mime: 'application/zip', size: 10 }).kind).toBe('unsupported')
  })

  it('边界值：恰好等于上限不拒绝', () => {
    expect(classifyAttachment({ name: 'a.pdf', mime: 'application/pdf', size: ATTACH_LIMITS.pdf }).rejected).toBeNull()
    expect(classifyAttachment({ name: 'a.png', mime: 'image/png', size: ATTACH_LIMITS.image }).rejected).toBeNull()
    expect(classifyAttachment({ name: 'a.txt', mime: 'text/plain', size: ATTACH_LIMITS.text }).rejected).toBeNull()
  })

  it('PDF 判定优先于文本扩展名白名单（.pdf 不在白名单里，但顺序要稳）', () => {
    // .pdf 不在 TEXT_EXT 中；即使 MIME 是 text/plain 也应走 PDF 路径
    const d = classifyAttachment({ name: 'weird.pdf', mime: 'text/plain', size: 10 })
    expect(d.kind).toBe('pdf')
  })
})

describe('shouldScaleImage', () => {
  it('体积小且长边小 → 不缩放', () => {
    expect(shouldScaleImage(1024, 800)).toBe(false)
  })

  it('体积超阈值 → 缩放', () => {
    expect(shouldScaleImage(ATTACH_LIMITS.imageScaleBytes + 1, 100)).toBe(true)
  })

  it('长边超阈值 → 缩放（手机照场景）', () => {
    expect(shouldScaleImage(1024, 6000)).toBe(true)
  })

  it('边界值不缩放', () => {
    expect(shouldScaleImage(ATTACH_LIMITS.imageScaleBytes, ATTACH_LIMITS.imageScaleEdge)).toBe(false)
  })
})
