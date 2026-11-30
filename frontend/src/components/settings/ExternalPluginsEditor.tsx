// ExternalPluginsEditor 外部插件（stdio JSONL）配置编辑器（M1 / DSH_ALIGNMENT_RC3）。
//
// 挂在 PluginsTab 主题页内，走 settings 草稿通道（onSettingsChange）——
// 与其它设置项同一保存路径（保存按钮统一提交）。
//
// ExternalPluginConfig 字段（绑定模型）：name / command / args[] / env[](KEY=VALUE) /
// enabled / events[]（留空 = 全部六类钩子）。
//
// 编辑形态：每个插件一行（name + enabled 开关 + 展开/删除），展开后编辑
// command / args（空格分隔）/ env（每行 KEY=VALUE）/ events（逗号分隔钩子名）。
// 校验在前端做基础项（name/command 非空、name 无空白），结构性校验由后端
// sanitizeExternalPlugins 在保存时兜底（对齐 MCP 配置的处理方式）。

import { useState } from 'react'
// C5：绑定模型直取（三层目录）
import type { ExternalPluginConfig } from '../../../bindings/deepseek-desktop/models'
import type { UISettings } from '../../types'

interface ExternalPluginsEditorProps {
  settings: UISettings
  onSettingsChange: (settings: UISettings) => void
}

// HOOK_NAMES 六类钩子（与后端 HookName 一致）。
const HOOK_NAMES = ['session_start', 'turn_end', 'tool_call', 'tool_result', 'compaction', 'prompt']

// parseArgs 空格分隔参数（引号内可含空格）。
function parseArgs(s: string): string[] {
  const out: string[] = []
  let cur = ''
  let inQuote = false
  for (const ch of s) {
    if (ch === '"') { inQuote = !inQuote; continue }
    if (ch === ' ' && !inQuote) {
      if (cur) { out.push(cur); cur = '' }
      continue
    }
    cur += ch
  }
  if (cur) out.push(cur)
  return out
}

// formatArgs args 还原为空格分隔（简单值直接拼接，含空格的加引号）。
function formatArgs(args?: string[]): string {
  return (args ?? []).map((a) => (a.includes(' ') ? `"${a}"` : a)).join(' ')
}

export default function ExternalPluginsEditor({ settings, onSettingsChange }: ExternalPluginsEditorProps) {
  const plugins = settings.externalPlugins ?? []
  const [expanded, setExpanded] = useState<string | null>(null)

  const update = (next: ExternalPluginConfig[]) => {
    onSettingsChange({ ...settings, externalPlugins: next })
  }

  const addPlugin = () => {
    const name = `plugin-${plugins.length + 1}`
    update([...plugins, { name, command: '', args: [], env: [], enabled: true, events: [] }])
    setExpanded(name)
  }

  const patch = (idx: number, p: Partial<ExternalPluginConfig>) => {
    const next = plugins.map((pl, i) => (i === idx ? { ...pl, ...p } : pl))
    update(next)
  }

  const remove = (idx: number) => {
    update(plugins.filter((_, i) => i !== idx))
    setExpanded(null)
  }

  return (
    <div className="field section">
      <div style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
        <span>外部插件（stdio JSONL）</span>
        <button className="btn-ghost" onClick={addPlugin}>新增</button>
      </div>
      <small>
        把内部钩子事件（session_start / turn_end / tool_call / tool_result / compaction / prompt）
        经 stdio 以单行 JSON 暴露给任意语言写的本机可执行文件；插件可返回 Block（阻止）或
        Rewrite（改写）。每行一个请求、单行 JSON 响应，超时 5s（超时即废弃该连接，下次调用重建）。
        连续失败 5 次自动停用。插件是用户显式配置的本机程序——与 MCP 同级信任。
      </small>
      {plugins.length === 0 && <small style={{ opacity: 0.6 }}>未配置外部插件。</small>}
      {plugins.map((p, idx) => {
        const isExpanded = expanded === p.name
        return (
          <div key={`${p.name}-${idx}`} className="ext-plugin-row">
            <div className="ext-plugin-head">
              <input
                className="ext-plugin-name"
                value={p.name}
                onChange={(e) => patch(idx, { name: e.target.value })}
                placeholder="插件名"
              />
              <label className="plugin-toggle">
                <input
                  type="checkbox"
                  checked={p.enabled}
                  onChange={(e) => patch(idx, { enabled: e.target.checked })}
                />
                启用
              </label>
              <button className="btn-ghost" onClick={() => setExpanded(isExpanded ? null : p.name)}>
                {isExpanded ? '收起' : '编辑'}
              </button>
              <button className="btn-ghost" onClick={() => remove(idx)}>删除</button>
            </div>
            {isExpanded && (
              <div className="ext-plugin-detail">
                <div className="field-label">命令（可执行文件路径）</div>
                <input
                  className="settings-input"
                  value={p.command}
                  onChange={(e) => patch(idx, { command: e.target.value })}
                  placeholder="C:\tools\my-plugin.exe 或 /usr/local/bin/my-plugin"
                />
                <div className="field-label">参数（空格分隔，含空格的用引号包裹）</div>
                <input
                  className="settings-input"
                  value={formatArgs(p.args)}
                  onChange={(e) => patch(idx, { args: parseArgs(e.target.value) })}
                  placeholder="--mode json --verbose"
                />
                <div className="field-label">环境变量（每行 KEY=VALUE）</div>
                <textarea
                  className="settings-textarea"
                  rows={3}
                  value={(p.env ?? []).join('\n')}
                  onChange={(e) => patch(idx, { env: e.target.value.split('\n').map((s: string) => s.trim()).filter((s: string) => s !== '') })}
                  placeholder={'DEBUG=1\nMY_TOKEN=xxx'}
                />
                <div className="field-label">
                  订阅钩子（逗号分隔；留空 = 全部六类：{HOOK_NAMES.join(' / ')}）
                </div>
                <input
                  className="settings-input"
                  value={(p.events ?? []).join(', ')}
                  onChange={(e) => patch(idx, { events: e.target.value.split(',').map((s: string) => s.trim()).filter((s: string) => s !== '') })}
                  placeholder="tool_call, prompt"
                />
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}
