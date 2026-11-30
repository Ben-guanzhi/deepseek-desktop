import { memo } from 'react'
import ReactMarkdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import rehypeHighlight from 'rehype-highlight'
import 'highlight.js/styles/github-dark.css'

// MarkdownView 把模型返回的 Markdown（含 GFM 表格、代码块）渲染为富文本。
// rehype-highlight 在构建期依赖 highlight.js 低开销完成代码高亮，
// 高亮样式由 github-dark.css 提供，已按应用深色主题微调。
//
// React.memo：流式时父组件每 token 重渲染，但已完成消息内容不变，
// 避免重复解析整棵 Markdown 树（见 ANALYSIS.md §2.3）。
function MarkdownViewImpl({ content }: { content: string }) {
  return (
    <div className="markdown">
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        rehypePlugins={[rehypeHighlight]}
        components={{
          // 链接在系统默认浏览器打开，避免 WebView2 当前窗口导航离开应用。
          a: ({ node: _node, ...props }) => (
            <a {...props} target="_blank" rel="noopener noreferrer" />
          ),
        }}
      >
        {content}
      </ReactMarkdown>
    </div>
  )
}

export default memo(MarkdownViewImpl)
