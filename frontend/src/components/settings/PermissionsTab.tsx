import { useEffect, useState } from 'react'
import { ChatService } from '../../../bindings/deepseek-desktop'
import type { PermissionRule } from '../../../bindings/deepseek-desktop'

// PermissionsTab 权限规则管理（P3-1）：
//   - 列出规则（动作 / 资源模式 / 效果），可删可加
//   - 「总是允许」产生的持久化 allow 规则也在这里展示与撤销
//   - 保存时整体替换规则表（后端逐条校验，非法规则被丢弃）
interface PermissionsTabProps {
  onNotify: (msg: string) => void
}

const ACTIONS = ['read', 'edit', 'shell', 'glob', 'grep', 'skill', 'mcp', 'external_directory', '*'] as const
const EFFECTS = ['allow', 'ask', 'deny'] as const

export default function PermissionsTab({ onNotify }: PermissionsTabProps) {
  const [rules, setRules] = useState<PermissionRule[]>([])
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  // 新增行
  const [nAction, setNAction] = useState<string>('shell')
  const [nResource, setNResource] = useState('')
  const [nEffect, setNEffect] = useState<string>('allow')

  useEffect(() => {
    ChatService.GetPermissionRules()
      .then((r) => setRules((r ?? []) as PermissionRule[]))
      .catch((e) => onNotify(`加载权限规则失败：${String((e as any)?.message ?? e)}`))
      .finally(() => setLoading(false))
  }, [])

  const save = async (next: PermissionRule[]) => {
    setSaving(true)
    try {
      await ChatService.SetPermissionRules(next as any)
      setRules(next)
    } catch (e: any) {
      onNotify(`保存失败：${String(e?.message ?? e)}`)
    } finally {
      setSaving(false)
    }
  }

  const remove = (i: number) => {
    const next = rules.filter((_, idx) => idx !== i)
    void save(next)
  }

  const move = (i: number, delta: number) => {
    const j = i + delta
    if (j < 0 || j >= rules.length) return
    const next = rules.slice()
    ;[next[i], next[j]] = [next[j], next[i]]
    void save(next)
  }

  const add = () => {
    if (!nResource.trim()) {
      onNotify('资源模式不能为空（* 表示全部）')
      return
    }
    void save([...rules, { action: nAction, resource: nResource.trim(), effect: nEffect } as any])
    setNResource('')
  }

  if (loading) {
    return <div style={{ padding: 20, color: 'var(--text-dim)' }}>加载中…</div>
  }

  return (
    <>
      <div className="field section">
        <span>工具权限规则</span>
        <small>
          有序规则表：**最后一条匹配生效**。效果 <code>allow</code> 直接放行、<code>ask</code>
          弹确认框（默认）、<code>deny</code> 直接拒绝。资源支持通配符（<code>*</code> 任意、<code>?</code>
          单字符）；shell 命令以 <code>*</code> 结尾时同时匹配不带参数的形式
          （<code>git status *</code> 也匹配 <code>git status</code>）。确认框里点「总是允许」会追加一条 allow 规则。
        </small>
        {rules.length === 0 && (
          <div style={{ padding: 12, color: 'var(--text-faint)', textAlign: 'center' }}>
            暂无规则 —— 所有工具执行都会弹确认框（默认行为）。
          </div>
        )}
        {rules.length > 0 && (
          <div style={{ maxHeight: 260, overflowY: 'auto', border: '1px solid var(--border)', borderRadius: 8 }}>
            {rules.map((r, i) => (
              <div key={i} style={{ display: 'flex', gap: 8, alignItems: 'center', padding: '8px 10px', borderBottom: '1px solid var(--border)' }}>
                <span style={{ fontSize: 11, color: 'var(--text-faint)', width: 18 }}>{i + 1}</span>
                <code style={{ fontSize: 11, color: 'var(--accent-hover)' }}>{r.action}</code>
                <code style={{ fontSize: 11, flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{r.resource}</code>
                <span
                  className={`perm-effect perm-effect-${r.effect}`}
                  style={{ fontSize: 10, padding: '1px 6px', borderRadius: 4, border: '1px solid var(--border)' }}
                >{r.effect}</span>
                <button className="icon-btn" title="上移（优先级更高）" onClick={() => move(i, -1)} disabled={i === 0}>↑</button>
                <button className="icon-btn" title="下移" onClick={() => move(i, 1)} disabled={i === rules.length - 1}>↓</button>
                <button className="session-del" title="删除规则" onClick={() => remove(i)}>×</button>
              </div>
            ))}
          </div>
        )}
      </div>
      <div className="field section">
        <span>新增规则</span>
        <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
          <select value={nAction} onChange={(e) => setNAction(e.target.value)} style={{ width: 140 }}>
            {ACTIONS.map((a) => <option key={a} value={a}>{a}</option>)}
          </select>
          <input
            type="text"
            placeholder="资源模式，如 git status * 或 *.env 或 *"
            value={nResource}
            onChange={(e) => setNResource(e.target.value)}
            style={{ flex: 1, minWidth: 180 }}
            onKeyDown={(e) => { if (e.key === 'Enter') add() }}
          />
          <select value={nEffect} onChange={(e) => setNEffect(e.target.value)} style={{ width: 90 }}>
            {EFFECTS.map((e) => <option key={e} value={e}>{e}</option>)}
          </select>
          <button className="btn-ghost" onClick={add} disabled={saving || !nResource.trim()}>添加</button>
        </div>
        <small>常用示例：允许 <code>shell / git status *</code>；拒绝 <code>shell / git push*</code>；读取 <code>read / *.env</code> 改为 ask。</small>
      </div>
    </>
  )
}
