import { MessageAttachment } from '../bindings/deepseek-desktop'
// 审计 C5：小写（Go 侧未导出）类型不在 index.js 的再导出列表，从 models.js 直取
import type { ToolDiff, usageInfo, ExternalPluginConfig } from '../bindings/deepseek-desktop/models'

export type Role = 'user' | 'assistant'

export interface UIMessage {
  id: string
  role: Role
  content: string
  reasoning?: string
  attachments?: MessageAttachment[]
  // 本条消息期间工具造成的文件改动（P1-4），随消息持久化。
  diffs?: ToolDiff[]
  // 本条消息的 token 计量（P0-4）。
  usage?: usageInfo | null
}

// genId 生成前端消息的稳定主键（用于 React key 与删除/重新生成定位）。
export function genId() {
  return Math.random().toString(36).slice(2) + Date.now().toString(36)
}

// toUIMessage 把绑定层返回的消息投影映射为 UI 模型（审计 E4，2026-11-17）。
// 此前 openSession 与 handleSaveEditMessage 各写一份——「同一语义两条实现路径」
// 的口径漂移反模式（见 ANALYSIS_LENS §4）：一处改了另一处漏改。
//
// id 优先用后端的稳定条目 id（审计 F5，2026-11-17）——此前每次 GetMessages
// 前端重新 genId()，同一会话重复打开时全部重挂载、虚拟滚动高度缓存全失效。
// 后端未带 id（0 / 旧绑定）时回退 genId。
export function toUIMessage(m: any): UIMessage {
  return {
    id: m.id && Number(m.id) > 0 ? `m-${m.id}` : genId(),
    role: m.role,
    content: m.content,
    reasoning: m.reasoning || undefined,
    attachments: m.attachments ?? [],
    diffs: m.diffs ?? undefined,
    usage: m.usage ?? undefined,
  }
}

export interface UISettings {
  apiKey: string
  model: string
  baseURL: string
  useGateway: boolean
  useTools: boolean
  sandboxAclEnabled: boolean
  persistentShellEnabled: boolean
  // D2：read-before-edit 守卫（后端 omitempty 指针——unset 时按开启处理）
  observationGuardEnabled?: boolean
  codeModeEnabled: boolean
  subagentEnabled: boolean
  teamEnabled: boolean
  jobEnabled: boolean
  usePiCLI: boolean
  piBinary: string
  // 主题（P5-6）：dark | light | system
  theme: 'dark' | 'light' | 'system'
  // 工具输出上限（P1-3）
  toolOutputMaxLines: number
  toolOutputMaxBytes: number
  // 自动重试（P6，对齐 Pi retry.*）
  retryEnabled: boolean
  retryMaxAttempts: number
  retryBaseDelayMs: number
  // 上下文压缩（L1 摘要，后端默认 true——omitempty 指针语义下 unset 按开启处理）
  compactionEnabled?: boolean
  // 项目指引文件 glob（全局；每行一个，UI 里以多行文本编辑）
  instructionGlobs?: string[]
  // 外部插件（stdio JSONL 钩子）配置——M1 编辑器走 settings 草稿通道
  externalPlugins?: ExternalPluginConfig[]
  // P1/P2：DSH 插件宿主（Node sidecar + cordis 运行时，无 DSH 依赖）
  dshPluginHostEnabled?: boolean
  dshPluginHostDir?: string
  dshPluginHostNode?: string
}

export interface UISession {
  id: string
  title: string
  pinned: boolean
  workspaceId?: string
  archived?: boolean
  // B2a：非空表示这是某个父会话派生出的后台子代理会话（侧栏显示 ↳ 徽标）。
  parentSessionId?: string
}

export interface UIWorkspace {
  id: string
  name: string
  path: string
  sessionCount: number
}

export type SettingsTab = 'general' | 'permissions' | 'plugins' | 'mcp' | 'data' | 'storage' | 'update'

export interface AutoBackupConfigUI {
  enabled: boolean
  intervalHours: number
  maxBackups: number
}

export interface DBStatsUI {
  maxOpenConnections: number
  openConnections: number
  inUse: number
  idle: number
  waitCount: number
  waitDuration: number
  maxIdleClosed: number
  maxIdleTimeClosed: number
  maxLifetimeClosed: number
}

export interface BackupEntry {
  path: string
  name: string
  size: number
  modTime: number
}

export const MODEL_OPTIONS = [
  { value: 'deepseek-chat', label: 'DeepSeek-V3（对话）' },
  { value: 'deepseek-reasoner', label: 'DeepSeek-R1（深度思考）' },
]
