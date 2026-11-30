// DshPluginHostPanel DSH 插件宿主管理面板（P2-3 / PLUGIN_HOSTING_EVAL.md）。
//
// 展示：宿主启用状态、已加载插件清单（含加载失败原因）、Config schema 概览。
// 操作：刷新（重启动宿主并加载插件目录）。插件目录在设置里配置
//（dshPluginHostDir），本面板只读展示 + 刷新。

import { useCallback, useEffect, useState } from 'react'
import { ChatService } from '../../../bindings/deepseek-desktop'
import type { dshHostSnapshot } from '../../../bindings/deepseek-desktop/models'

interface DshPluginHostPanelProps {
  enabled: boolean
  pluginsDir: string
  onNotify: (msg: string) => void
}

export default function DshPluginHostPanel({ enabled, pluginsDir, onNotify }: DshPluginHostPanelProps) {
  const [snap, setSnap] = useState<dshHostSnapshot | null>(null)
  const [busy, setBusy] = useState(false)
  const [expanded, setExpanded] = useState<string | null>(null)

  const refresh = useCallback(async () => {
    setBusy(true)
    try {
      const s = await ChatService.DshPluginHostSnapshot()
      setSnap(s)
    } catch (e) {
      onNotify(String((e as any)?.message ?? e))
    } finally {
      setBusy(false)
    }
  }, [onNotify])

  useEffect(() => { void refresh() }, [refresh])

  const reload = useCallback(async () => {
    setBusy(true)
    try {
      const s = await ChatService.DshPluginHostReload()
      setSnap(s)
      onNotify(`宿主已重载：${(s.plugins ?? []).length} 个插件加载成功`)
    } catch (e) {
      onNotify(String((e as any)?.message ?? e))
    } finally {
      setBusy(false)
    }
  }, [onNotify])

  if (!enabled) {
    return (
      <div className="field section">
        <span>DSH 插件宿主</span>
        <small>未启用。在「通用」设置开启 <code>dshPluginHostEnabled</code> 并配置插件目录后，此处显示加载的 DSH Cordis 插件。</small>
      </div>
    )
  }

  const plugins = snap?.plugins ?? []
  const failed = snap?.failed ?? []
  const configs = (snap?.configs ?? {}) as Record<string, any>

  return (
    <div className="field section">
      <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
        <span>DSH 插件宿主</span>
        <span style={{ fontSize: 12, opacity: 0.7 }}>{snap?.running ? '运行中' : '未运行'}</span>
        <button className="btn-ghost" onClick={() => { void reload() }} disabled={busy}>
          {busy ? '…' : '重载'}
        </button>
      </div>
      <small>
        宿主以 Node 子进程运行（third_party/cordis-runtime 自带 Cordis 运行时，无 DSH 依赖），
        加载插件目录下的真实 DSH Cordis 插件（ctx.events / ctx.waterfall / ctx.logger 接缝）。
        工具瀑布（tools/pre-execute / post-execute）与 LLM 请求前审查（agent/pre-step）已桥接；
        插件失败不影响主流程（fail-open）。插件目录：{pluginsDir || '（未配置）'}
      </small>
      {plugins.length === 0 && <small style={{ opacity: 0.6 }}>当前无已加载插件。</small>}
      {plugins.map((p) => {
        const cfg = configs[p.name]
        const isExpanded = expanded === p.name
        return (
          <div key={p.name} className="ext-plugin-row">
            <div className="ext-plugin-head">
              <span className="plugin-name">{p.name}</span>
              <span className="plugin-version">v{p.version}</span>
              <button className="btn-ghost" onClick={() => setExpanded(isExpanded ? null : p.name)}>
                {isExpanded ? '收起' : '详情'}
              </button>
            </div>
            {isExpanded && (
              <div className="ext-plugin-detail">
                <div className="field-label">Config schema（schemastery 简化视图）</div>
                <pre className="dsh-config-pre">{cfg ? JSON.stringify(cfg, null, 2) : '（无 Config 声明）'}</pre>
              </div>
            )}
          </div>
        )
      })}
      {failed.length > 0 && (
        <div style={{ marginTop: 8 }}>
          <div className="field-label" style={{ color: 'var(--danger, #e5484d)' }}>加载失败（{failed.length}）</div>
          {failed.map((f) => (
            <div key={f.name} className="plugin-row">
              <span className="plugin-name">{f.name}</span>
              <small style={{ opacity: 0.7 }}>{f.reason}</small>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
