import type { InstalledPlugin, MarketPlugin } from '../../../bindings/deepseek-desktop'
import type { UISettings } from '../../types'
import ExternalPluginsEditor from './ExternalPluginsEditor'
import DshPluginHostPanel from './DshPluginHostPanel'

export interface PluginsTabProps {
  installed: InstalledPlugin[]
  market: MarketPlugin[]
  error: string | null
  busy: string | null
  onRefresh: () => void
  onToggle: (name: string, enabled: boolean) => void
  onUninstall: (name: string) => void
  onInstall: (name: string, version: string) => void
  // M1：外部插件配置走 settings 草稿通道（保存按钮统一提交）
  settings: UISettings
  onSettingsChange: (settings: UISettings) => void
}

// PluginsTab 设置·插件：DSH 市场插件启停/安装 + 本项目外部插件（stdio JSONL）配置编辑。
export default function PluginsTab({
  installed,
  market,
  error,
  busy,
  onRefresh,
  onToggle,
  onUninstall,
  onInstall,
  settings,
  onSettingsChange,
}: PluginsTabProps) {
  return (
    <div className="field section">
      <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
        <span>DSH 插件</span>
        <button className="btn-ghost" onClick={onRefresh} disabled={!!busy}>刷新</button>
      </div>
      <small>在 DSH profile 中自由安装/卸载 dsh-providers-hub 等插件；安装后刷新即可接入其网关。</small>
      {error && <div className="modal-error">{error}</div>}
      <div style={{ marginTop: 8 }}>
        <div className="field-label">已安装（{installed.length}）</div>
        {installed.length === 0 && <small>无已安装插件。</small>}
        {installed.map((p) => (
          <div key={p.name} className="plugin-row">
            <span className="plugin-name">{p.name}</span>
            <span className="plugin-version">v{p.version}</span>
            <label className="plugin-toggle">
              <input type="checkbox" checked={p.enabled}
                onChange={(e) => onToggle(p.name, e.target.checked)} />
              启用
            </label>
            <button className="btn-ghost" disabled={!!busy}
              onClick={() => onUninstall(p.name)}>卸载</button>
          </div>
        ))}
      </div>
      <div style={{ marginTop: 12 }}>
        <div className="field-label">市场可安装（{market.length}）</div>
        {market.length === 0 && <small>市场注册表不可用。</small>}
        {market.map((m) => {
          const isInstalled = installed.some((p) => p.name === m.name)
          return (
            <div key={m.name} className="plugin-row">
              <span className="plugin-name">{m.name}</span>
              <span className="plugin-version">v{m.version}</span>
              <button className="btn-ghost" disabled={!!busy || isInstalled}
                onClick={() => onInstall(m.name, m.version)}>{isInstalled ? '已安装' : '安装'}</button>
            </div>
          )
        })}
      </div>
      {/* M1：本项目自己的外部插件配置（stdio JSONL 钩子），走 settings 草稿通道 */}
      <ExternalPluginsEditor settings={settings} onSettingsChange={onSettingsChange} />
      {/* P2-3：DSH 插件宿主面板（Cordis 插件加载，无 DSH 依赖） */}
      <DshPluginHostPanel
        enabled={!!settings.dshPluginHostEnabled}
        pluginsDir={settings.dshPluginHostDir ?? ''}
        onNotify={(msg) => console.warn('[dsh-plugin-host]', msg)}
      />
    </div>
  )
}
