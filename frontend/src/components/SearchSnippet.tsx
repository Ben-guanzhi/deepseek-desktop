import type { ReactNode } from 'react'

// SearchSnippet 解析 FTS5 snippet 中的 <b> 标记，渲染为高亮 span，
// 避免使用 dangerouslySetInnerHTML 带来的 XSS 风险（对应前端安全加固）。
export default function SearchSnippet({ snippet }: { snippet: string }) {
  // 正则分割 <b> 和 </b> 标记，保留标记文本
  const parts = snippet.split(/(<b>|<\/b>)/)
  const elements: ReactNode[] = []
  let bold = false
  let index = 0

  for (const part of parts) {
    if (part === '<b>') {
      bold = true
    } else if (part === '</b>') {
      bold = false
    } else if (part) {
      elements.push(
        <span key={index++} className={bold ? 'search-highlight' : ''}>
          {part}
        </span>
      )
    }
  }

  return <span className="search-snippet">{elements}</span>
}
