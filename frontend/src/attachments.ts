// 附件分类（A2）。
//
// 从 App.tsx 的 handleAttachFiles 里抽出的**纯函数**：把一个待附加文件
// 映射为处理类别。抽出来的理由是让路由逻辑可单测——
// 文件选择后的真正 I/O（FileReader / canvas / Go 绑定）在 jsdom 里无法跑，
// 但「这个文件该走哪条路、超限了没有」是纯判断，必须钉住。

export type AttachmentKind = 'image' | 'pdf' | 'text' | 'unsupported'

export interface AttachmentLike {
  name: string
  mime: string
  size: number
}

export const ATTACH_LIMITS = {
  image: 8 * 1024 * 1024,
  pdf: 20 * 1024 * 1024,
  text: 200 * 1024,
  // 超过即降采样（长边上限 2048px）
  imageScaleBytes: 4 * 1024 * 1024,
  imageScaleEdge: 2048,
} as const

// 文本类：MIME 前缀/精确匹配 或 扩展名白名单。
const TEXT_MIME = /^(text\/|application\/(json|xml|csv|javascript|typescript|x-yaml)|$)/
const TEXT_EXT = /\.(txt|md|markdown|json|csv|tsv|log|xml|ya?ml|js|ts|go|py|rs|c|cpp|h|java|sql|toml|ini|sh|bat|env|gitignore)$/i

export interface AttachmentDecision {
  kind: AttachmentKind
  /** 超限被拒时给出原因；未超限为 null */
  rejected: string | null
}

// classifyAttachment 决定文件的处理路径与是否超限。
//
// 顺序有讲究：PDF 判定在图片判定**之前**——PDF 的 MIME 不是 image/*，
// 但某些环境会给 .pdf 一个奇怪的 MIME，此时扩展名兜底更可靠。
export function classifyAttachment(f: AttachmentLike): AttachmentDecision {
  const mime = (f.mime || '').toLowerCase()
  const name = f.name || ''

  if (mime === 'application/pdf' || /\.pdf$/i.test(name)) {
    if (f.size > ATTACH_LIMITS.pdf) {
      return { kind: 'pdf', rejected: `PDF 过大（>20MB）：${name}` }
    }
    return { kind: 'pdf', rejected: null }
  }

  if (mime.startsWith('image/')) {
    if (f.size > ATTACH_LIMITS.image) {
      return { kind: 'image', rejected: `图片过大（>8MB）：${name}` }
    }
    return { kind: 'image', rejected: null }
  }

  const textLike = TEXT_MIME.test(mime) || TEXT_EXT.test(name)
  if (textLike) {
    if (f.size > ATTACH_LIMITS.text) {
      return { kind: 'text', rejected: `文本文件过大（>200KB），请用图片或更小文件：${name}` }
    }
    return { kind: 'text', rejected: null }
  }

  return { kind: 'unsupported', rejected: null }
}

// shouldScaleImage 判断图片是否需要降采样。
// 体积超限直接要；体积小但分辨率可能极高（手机照 6000x4000），
// 所以调用方在读到尺寸后还要再判断一次长边。
export function shouldScaleImage(size: number, edge: number): boolean {
  return size > ATTACH_LIMITS.imageScaleBytes || edge > ATTACH_LIMITS.imageScaleEdge
}
