// DshImportPanel AI 平台会话导入面板（S/T 组：「导入所有 AI 平台的会话」）。
//
// 两个源：
//   - DSH：扫描 ~/.dsh/sessions（v4 zstd 日志）
//   - ChatGPT：数据导出文件（conversations.json / 分片 / ZIP 内的 json）
//
// 通用流程：发现/解析 → 预览列表 → 勾选导入 → 落库后刷新侧栏。

import { useCallback, useRef, useState } from 'react'
import { SessionStore } from '../../../bindings/deepseek-desktop'
import type { dshImportPreview } from '../../../bindings/deepseek-desktop/models'

interface DshImportPanelProps {
  onNotify: (msg: string) => void
  onImported: () => void
}

type SourceKind = 'dsh' | 'chatgpt' | 'claude' | 'deepseek' | 'generic'

function fmtTime(ms: number): string {
  if (!ms) return ''
  return new Date(ms).toLocaleString('zh-CN', { dateStyle: 'short', timeStyle: 'short' })
}

interface Row {
  key: string
  title: string
  count: number
  firstAt: number
  model: string
  error: string
}

export default function DshImportPanel({ onNotify, onImported }: DshImportPanelProps) {
  const [source, setSource] = useState<SourceKind>('dsh')
  const [scanning, setScanning] = useState(false)
  const [scanned, setScanned] = useState(false)
  const [rows, setRows] = useState<Row[]>([])
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [importing, setImporting] = useState(false)
  const [result, setResult] = useState<string | null>(null)
  const [dshHome, setDshHome] = useState('')
  const fileRef = useRef<HTMLInputElement>(null)

  const reset = () => { setRows([]); setSelected(new Set()); setScanned(false); setResult(null) }
  const switchSource = (k: SourceKind) => { setSource(k); reset() }

  const scanDsh = useCallback(async () => {
    const items = await SessionStore.DshImportDiscover(dshHome || '')
    const list = items as unknown as dshImportPreview[]
    setRows(list.map((it) => ({
      key: it.candidate.path,
      title: it.title || '(无标题)',
      count: it.messageCount,
      firstAt: it.firstAt,
      model: it.model ?? '',
      error: it.error ?? '',
    })))
    const sel = new Set<string>()
    for (const it of list) if (!it.error) sel.add(it.candidate.path)
    setSelected(sel)
    onNotify(`扫描完成：${list.length} 个会话（${sel.size} 个可导入）`)
  }, [dshHome, onNotify])

  const scanFileSource = useCallback(async (file: File, kind: 'chatgpt' | 'claude' | 'deepseek' | 'generic') => {
    const text = await file.text()
    if (text.length > 120 * 1024 * 1024) {
      throw new Error('文件超过 120MB——请拆分后逐个导入')
    }
    const tmpPath = await SessionStore.WriteTempImportFile(file.name, text)
    let items: unknown
    if (kind === 'chatgpt') {
      items = await SessionStore.ChatgptImportPreviewFile(tmpPath)
    } else if (kind === 'claude') {
      items = await SessionStore.ClaudeImportPreviewFile(tmpPath)
    } else if (kind === 'deepseek') {
      items = await SessionStore.DeepseekImportPreviewFile(tmpPath)
    } else {
      items = await SessionStore.GenericImportPreviewFile(tmpPath)
    }
    const list = (items ?? []) as Array<{ path: string; title: string; messageCount: number; firstAt: number; lastAt: number; model?: string; conversationId?: string; error?: string }>
    setRows(list.map((it) => ({
      key: tmpPath + '#' + (it.conversationId ?? it.title),
      title: it.title || '(无标题)',
      count: it.messageCount,
      firstAt: it.firstAt,
      model: it.model ?? '',
      error: it.error ?? '',
    })))
    const sel = new Set<string>()
    for (const it of list) if (!it.error) sel.add(tmpPath + '#' + (it.conversationId ?? it.title))
    setSelected(sel)
    onNotify(`解析完成：${list.length} 个会话（${sel.size} 个可导入）`)
  }, [onNotify])

  const scan = useCallback(async () => {
    setScanning(true)
    setResult(null)
    try {
      if (source === 'dsh') {
        await scanDsh()
        setScanned(true)
      } else {
        fileRef.current?.click()
      }
    } catch (e) {
      onNotify('扫描失败：' + String((e as any)?.message ?? e))
    } finally {
      setScanning(false)
    }
  }, [source, scanDsh, onNotify])

  const onFilePicked = useCallback(async (ev: React.ChangeEvent<HTMLInputElement>) => {
    const file = ev.target.files?.[0]
    ev.target.value = ''
    if (!file) return
    setScanning(true)
    try {
      if (source === 'chatgpt' || source === 'claude' || source === 'deepseek' || source === 'generic') {
        await scanFileSource(file, source)
      }
      setScanned(true)
    } catch (e) {
      onNotify('解析失败：' + String((e as any)?.message ?? e))
    } finally {
      setScanning(false)
    }
  }, [source, scanFileSource, onNotify])

  const toggle = (key: string) => {
    setSelected((prev) => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }

  const doImport = useCallback(async () => {
    setImporting(true)
    setResult(null)
    try {
      let msg: string
      if (source === 'dsh') {
        const paths = [...selected]
        const r = await SessionStore.DshImportExecute(paths)
        msg = `导入完成：成功 ${r.imported}，跳过 ${r.skipped}${r.errors?.length ? `，错误 ${r.errors.length}` : ''}`
      } else {
        // 文件源：selected key 是 tempPath#convId——按文件去重传给绑定
        const files = [...new Set([...selected].map((k) => k.split('#')[0]))]
        let r: { imported: number; skipped: number; errors?: string[] }
        if (source === 'chatgpt') {
          r = await SessionStore.ChatgptImportExecute(files)
        } else if (source === 'claude') {
          r = await SessionStore.ClaudeImportExecute(files)
        } else if (source === 'deepseek') {
          r = await SessionStore.DeepseekImportExecute(files)
        } else {
          r = await SessionStore.GenericImportExecute(files)
        }
        msg = `导入完成：成功 ${r.imported}，跳过 ${r.skipped}${r.errors?.length ? `，错误 ${r.errors.length}` : ''}`
      }
      setResult(msg)
      onNotify(msg)
      onImported()
    } catch (e) {
      onNotify('导入失败：' + String((e as any)?.message ?? e))
    } finally {
      setImporting(false)
    }
  }, [source, selected, onNotify, onImported])

  return (
    <div className="field section">
      <span>导入 AI 平台会话</span>
      <small>
        把其它 AI 平台的历史会话导入为本项目会话（线性主链；工具调用折叠为摘要+结果）。
        <b>DSH</b>：扫描本机 Harness 日志（v4 zstd）；<b>ChatGPT</b>：数据导出文件
        （Settings → Data Controls → Export，ZIP 里的 conversations.json / 分片）。
      </small>
      <div className="key-row">
        <label style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
          <input type="radio" checked={source === 'dsh'} onChange={() => switchSource('dsh')} /> DSH
        </label>
        <label style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
          <input type="radio" checked={source === 'chatgpt'} onChange={() => switchSource('chatgpt')} /> ChatGPT
        </label>
        <label style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
          <input type="radio" checked={source === 'claude'} onChange={() => switchSource('claude')} /> Claude
        </label>
        <label style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
          <input type="radio" checked={source === 'deepseek'} onChange={() => switchSource('deepseek')} /> DeepSeek
        </label>
        <label style={{ display: 'flex', alignItems: 'center', gap: 4 }} title="任意 {role, content} 形态的 JSON/JSONL 导出">
          <input type="radio" checked={source === 'generic'} onChange={() => switchSource('generic')} /> 通用
        </label>
        {source === 'dsh' && (
          <input
            className="settings-input"
            style={{ flex: 1 }}
            value={dshHome}
            onChange={(e) => setDshHome(e.target.value)}
            placeholder="DSH home 路径（留空 = ~/.dsh）"
          />
        )}
        <button className="btn-ghost" onClick={() => { void scan() }} disabled={scanning}>
          {scanning ? '解析中…' : source === 'dsh' ? '扫描' : '选择文件…'}
        </button>
        <input ref={fileRef} type="file" accept=".json,application/json" style={{ display: 'none' }} onChange={(ev) => { void onFilePicked(ev) }} />
      </div>
      {scanned && rows.length > 0 && (
        <>
          <div style={{ marginTop: 6, maxHeight: 260, overflowY: 'auto' }}>
            {rows.map((r) => (
              <label key={r.key} className="plugin-row" style={{ display: 'flex', alignItems: 'center', gap: 8, cursor: r.error ? 'default' : 'pointer' }}>
                <input
                  type="checkbox"
                  checked={selected.has(r.key)}
                  disabled={!!r.error}
                  onChange={() => toggle(r.key)}
                />
                <span style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  {r.title}
                  <small style={{ opacity: 0.6, marginLeft: 6 }}>
                    {r.count} 条 · {fmtTime(r.firstAt)}{r.model ? ` · ${r.model}` : ''}
                  </small>
                </span>
                {r.error && <small style={{ color: 'var(--danger, #e5484d)' }}>{r.error}</small>}
              </label>
            ))}
          </div>
          <div className="key-row" style={{ marginTop: 6 }}>
            <button
              className="btn-primary"
              onClick={() => { void doImport() }}
              disabled={importing || selected.size === 0}
            >
              {importing ? '导入中…' : `导入所选（${selected.size}）`}
            </button>
            {result && <small>{result}</small>}
          </div>
        </>
      )}
    </div>
  )
}
