import type { SettingsTab, UISettings } from '../../types'
import DataTab, { type DataTabProps } from './DataTab'
import GeneralTab, { type GeneralTabProps } from './GeneralTab'
import MCPTab, { type MCPTabProps } from './MCPTab'
import PermissionsTab from './PermissionsTab'
import PluginsTab, { type PluginsTabProps } from './PluginsTab'
import StorageTab, { type StorageTabProps } from './StorageTab'
import UpdateTab, { type UpdateTabProps } from './UpdateTab'

type GeneralTabData = Omit<
  GeneralTabProps,
  'settings' | 'onSettingsChange' | 'showKey' | 'onToggleShowKey' | 'saveError'
>

export interface SettingsModalProps {
  settings: UISettings
  onSettingsChange: (settings: UISettings) => void
  tab: SettingsTab
  onTabChange: (tab: SettingsTab) => void
  showKey: boolean
  onToggleShowKey: () => void
  saveError: string
  onSave: () => void
  onClose: () => void

  general: GeneralTabData
  plugins: PluginsTabProps
  data: DataTabProps
  storage: StorageTabProps
  mcp: MCPTabProps
  update: UpdateTabProps
}

const TABS = [
  ['general', '通用'],
  ['permissions', '权限'],
  ['plugins', '插件'],
  ['mcp', 'MCP'],
  ['data', '数据'],
  ['storage', '存储'],
  ['update', '更新'],
] as const

// SettingsModal 设置弹窗外壳：标签页切换与保存/取消。
// PermissionsTab 自管数据（不走 draft settings），onNotify 用于错误提示。
export default function SettingsModal({
  settings,
  onSettingsChange,
  tab,
  onTabChange,
  showKey,
  onToggleShowKey,
  saveError,
  onSave,
  onClose,
  general,
  plugins,
  data,
  storage,
  mcp,
  update,
}: SettingsModalProps) {
  const notify = (msg: string) => {
    // 权限页的加载/保存错误借用 saveError 通道展示（标签页内联更好，但避免改 props 形状）
    console.warn('[permissions]', msg)
  }
  return (
    <div className="modal-mask" onClick={onClose} role="presentation">
      <div
        className="modal"
        role="dialog"
        aria-modal="true"
        aria-label="设置"
        onClick={(e) => e.stopPropagation()}
      >
        <h3>设置</h3>
        <div className="modal-tabs">
          {TABS.map(([key, label]) => (
            <button
              key={key}
              className={`modal-tab${tab === key ? ' modal-tab-active' : ''}`}
              onClick={() => onTabChange(key)}
            >{label}</button>
          ))}
        </div>
        {tab === 'general' && (
          <GeneralTab
            {...general}
            settings={settings}
            onSettingsChange={onSettingsChange}
            showKey={showKey}
            onToggleShowKey={onToggleShowKey}
            saveError={saveError}
          />
        )}
        {tab === 'permissions' && <PermissionsTab onNotify={notify} />}
        {tab === 'plugins' && <PluginsTab {...plugins} settings={settings} onSettingsChange={onSettingsChange} />}
        {tab === 'mcp' && <MCPTab onNotify={notify} />}
        {tab === 'data' && <DataTab {...data} />}
        {tab === 'storage' && <StorageTab {...storage} />}
        {tab === 'update' && <UpdateTab {...update} />}
        <div className="modal-actions">
          <button className="btn-ghost" onClick={onClose}>取消</button>
          <button className="btn-primary" onClick={onSave}>保存</button>
        </div>
      </div>
    </div>
  )
}
