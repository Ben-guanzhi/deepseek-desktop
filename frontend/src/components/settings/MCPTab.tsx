import { useEffect, useState } from 'react'
import { ChatService } from '../../../bindings/deepseek-desktop'
import type { MCPServerConfig, MCPToolInfo } from '../../../bindings/deepseek-desktop'

// MCPTab MCP 服务器管理（P5-2 local stdio 子集）：
//   - 列出已配置的 stdio 服务器（名称 / 命令 / 参数 / 环境变量 / 启用）
//   - 保存后立即重连并刷新 tools/list；后端 ReloadMCP 会规范化（丢弃空名/空命令）
//   - 展示已同步的工具（`<server>_<tool>`），供核对命名
//   - 自管数据（不走 draft settings），与 PermissionsTab 一致
//
// 范围：仅 stdio 传输与 tools/list / tools/call；不做远程 HTTP/OAuth。
// 安全：MCP 工具调用走权限门禁（action = "mcp"，resource = 限定名）。
export interface MCPTabProps {
  onNotify: (msg: string) => void
}

const emptyServer = (): MCPServerConfig =>
  ({ name: '', command: '', args: [], env: [], enabled: true }) as unknown as MCPServerConfig

const splitList = (raw: string): string[] =>
  raw.split(/[,，]/).map((s) => s.trim()).filter((s) => s.length > 0)

export default function MCPTab({ onNotify }: MCPTabProps) {
  const [servers, setServers] = useState<MCPServerConfig[]>([])
  const [tools, setTools] = useState<MCPToolInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)

  const load = () => {
    Promise.all([ChatService.MCPServers(), ChatService.MCPTools()])
      .then(([s, t]) => {
        setServers((s ?? []) as MCPServerConfig[])
        setTools((t ?? []) as MCPToolInfo[])
      })
      .catch((e) => onNotify(`加载 MCP 配置失败：${String((e as any)?.message ?? e)}`))
      .finally(() => setLoading(false))
  }

  useEffect(load, [])

  // persist 立即写入并重连：后端按 `<server>_<tool>` 暴露工具，失败会给出可读反馈。
  const persist = async (next: MCPServerConfig[]) => {
    setSaving(true)
    try {
      await ChatService.ReloadMCP(next as any)
      setServers(next)
      const t = await ChatService.MCPTools()
      setTools((t ?? []) as MCPToolInfo[])
    } catch (e: any) {
      onNotify(`保存/连接失败：${String(e?.message ?? e)}`)
    } finally {
      setSaving(false)
    }
  }

  const patch = (i: number, patch: Partial<MCPServerConfig>) => {
    const next = servers.slice()
    next[i] = { ...next[i], ...patch } as MCPServerConfig
    void persist(next)
  }

  const add = () => void persist([...servers, emptyServer()])
  const remove = (i: number) => void persist(servers.filter((_, idx) => idx !== i))

  if (loading) {
    return <div style={{ padding: 20, color: 'var(--text-dim)' }}>加载中…</div>
  }

  return (
    <>
      <div className="field section">
        <span>MCP 服务器（local stdio）</span>
        <small>
          声明式配置随 config.json 持久化。工具以 <code>&lt;server&gt;_&lt;tool&gt;</code> 暴露给模型，
          调用走权限门禁（action <code>mcp</code>，可在权限页配置 allow/deny）。仅支持 stdio 传输，
          不做远程 OAuth。
        </small>
      </div>

      {servers.length === 0 && (
        <div className="field section" style={{ color: 'var(--text-dim)' }}>
          尚未配置 MCP 服务器。
        </div>
      )}

      {servers.map((s, i) => (
        <div className="field section" key={i}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <label style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
              <input
                type="checkbox"
                checked={s.enabled}
                onChange={(e) => patch(i, { enabled: e.target.checked })}
              />
              启用
            </label>
            <input
              className="mcp-name"
              value={s.name}
              placeholder="服务器名（用于限定名前缀）"
              onChange={(e) => patch(i, { name: e.target.value })}
            />
            <button className="btn-ghost" onClick={() => remove(i)}>删除</button>
          </div>
          <input
            className="mcp-cmd"
            value={s.command}
            placeholder="命令（如 npx / python / 可执行文件路径）"
            onChange={(e) => patch(i, { command: e.target.value })}
          />
          <input
            className="mcp-args"
            value={(s.args ?? []).join(', ')}
            placeholder="参数，逗号分隔（如 -y, @modelcontextprotocol/server-filesystem）"
            onChange={(e) => patch(i, { args: splitList(e.target.value) })}
          />
          <input
            className="mcp-env"
            value={(s.env ?? []).join(', ')}
            placeholder="环境变量 KEY=VALUE，逗号分隔（可选）"
            onChange={(e) => patch(i, { env: splitList(e.target.value) })}
          />
        </div>
      ))}

      <button className="btn-ghost" onClick={add} disabled={saving}>+ 添加服务器</button>

      <div className="field section">
        <span>已同步工具（{tools.length}）</span>
        <small>保存配置后会重连并拉取 tools/list；服务器名需唯一且不含空白。</small>
      </div>
      {tools.length === 0 ? (
        <div className="field section" style={{ color: 'var(--text-dim)' }}>暂无已同步工具。</div>
      ) : (
        <ul className="mcp-tools">
          {tools.map((t, i) => (
            <li key={i}>
              <code>{`${t.server}_${t.name}`}</code>
              <span>{t.description || '（无描述）'}</span>
            </li>
          ))}
        </ul>
      )}
    </>
  )
}
