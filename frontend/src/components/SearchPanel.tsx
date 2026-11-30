import type { SearchResult } from '../../bindings/deepseek-desktop'
import SearchSnippet from './SearchSnippet'

interface SearchPanelProps {
  searchTerm: string
  searching: boolean
  results: SearchResult[]
  total: number
  page: number
  pageSize: number
  onTermChange: (value: string) => void
  onClear: () => void
  onPrevPage: () => void
  onNextPage: () => void
  onSelectResult: (sessionId: string) => void
}

// SearchPanel 跨会话消息全文搜索：输入框、分页与结果列表。
export default function SearchPanel({
  searchTerm,
  searching,
  results,
  total,
  page,
  pageSize,
  onTermChange,
  onClear,
  onPrevPage,
  onNextPage,
  onSelectResult,
}: SearchPanelProps) {
  if (!searchTerm.trim()) return null

  return (
    <>
      <div className="search-bar">
        <input
          className="search-input"
          placeholder="搜索消息内容…"
          aria-label="搜索消息内容"
          value={searchTerm}
          onChange={(e) => onTermChange(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Escape') onClear()
          }}
        />
        <button className="icon-btn" title="清空" aria-label="清空搜索" onClick={onClear}>×</button>
        {searching && <span className="searching" role="status">搜索中…</span>}
      </div>
      {results.length > 0 && (
        <div className="search-results">
          <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: '8px' }}>
            <h3 aria-live="polite">共找到 {total} 条匹配</h3>
            <div style={{ display: 'flex', gap: '6px', fontSize: '12px', color: 'var(--text-dim)' }}>
              <button className="icon-btn" onClick={onPrevPage} disabled={page === 0}>〈 上一页</button>
              <span>第 {page + 1} 页</span>
              <button
                className="icon-btn"
                onClick={onNextPage}
                disabled={(page + 1) * pageSize >= total}
              >下一页 〉</button>
            </div>
          </div>
          {results.map((r, i) => (
            <div
              key={`${page}-${r.sessionId}-${i}-${(r.snippet || '').slice(0, 24)}`}
              className="search-result-item"
              onClick={() => onSelectResult(r.sessionId)}
            >
              <div className="search-result-session">{r.sessionTitle || '当前会话'}</div>
              <div className="search-result-role">{r.role}</div>
              <div className="search-result-snippet">
                <SearchSnippet snippet={r.snippet} />
              </div>
            </div>
          ))}
        </div>
      )}
      {results.length === 0 && !searching && (
        <div className="search-empty">无匹配消息</div>
      )}
    </>
  )
}
