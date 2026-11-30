import { useState, useEffect, useRef, useCallback, useMemo, type KeyboardEvent } from 'react'
import { Events, Dialogs } from '@wailsio/runtime'
import { ToolConfirm, AgentSettled, ToolStart, ToolUpdate, ToolEnd, CompactionStart, CompactionEnd, ToolDiff as ToolDiffEventName, ChatUsage as ChatUsageEventName, QuestionAsk, PlanReview, SubagentSettled, TeamSettled, ChatRunning } from '../bindings/events'
// 审计 C5：小写（Go 侧未导出）类型从 models.js 直取（index.js 不再导出小写类）
import type { ToolDiff, usageInfo as UsageInfoModel, SessionUsageSummary as SessionUsageSummaryModel, toolConfirmRequest, questionRequest as QuestionChoiceRequest, Deliverable } from '../bindings/deepseek-desktop/models'
import ConfirmDialog, { type ConfirmChoice } from './components/ConfirmDialog'
import QuestionDialog from './components/QuestionDialog'
import TodoPanel, { type TodoItemView } from './components/TodoPanel'
import TeamPanel, { type TeamView } from './components/TeamPanel'
import GoalBar from './components/GoalBar'
import PlanReviewDialog, { type PlanReviewRequestView } from './components/PlanReviewDialog'
import {
  ChatService,
  SettingsService,
  SessionStore,
  HubService,
  ChatMessage as ChatMessageModel,
  ChatOverride as ChatOverrideModel,
  Settings as SettingsModel,
  SearchResult,
  HubModel,
  HubGatewayStatus,
  HubReasoningEffort,
  HubAccount,
  HubCheckin,
  HubUsage,
  MarketPlugin,
  InstalledPlugin,
  Workspace as WorkspaceModel,
  MessageAttachment,
  ContextStats as ContextStatsModel,
} from '../bindings/deepseek-desktop'
import Sidebar from './components/Sidebar'
import Topbar from './components/Topbar'
import SearchPanel from './components/SearchPanel'
import MessageList from './components/MessageList'
import Composer from './components/Composer'
import SettingsModal from './components/settings/SettingsModal'
import TimelineModal from './components/TimelineModal'
import BranchModal from './components/BranchModal'
import WorktreePanel from './components/WorktreePanel'
import BackupDialog from './components/BackupDialog'
import { useVirtualScroll } from './hooks/useVirtualScroll'
import { classifyAttachment, shouldScaleImage } from './attachments'
import {
  genId,
  MODEL_OPTIONS,
  type UIMessage,
  type UISettings,
  type UISession,
  type UIWorkspace,
  type SettingsTab,
  type AutoBackupConfigUI,
  type DBStatsUI,
  type BackupEntry,
  toUIMessage,
} from './types'

// ── A2：图片降采样辅助（模块级，无组件依赖）──

// 读取图片原始尺寸（用于判断是否需要降采样）。
function readImageDimensions(dataUri: string): Promise<{ w: number; h: number }> {
  return new Promise((resolve, reject) => {
    const img = new Image()
    img.onload = () => resolve({ w: img.naturalWidth, h: img.naturalHeight })
    img.onerror = () => reject(new Error('图片尺寸读取失败'))
    img.src = dataUri
  })
}

function loadImage(dataUri: string): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const img = new Image()
    img.onload = () => resolve(img)
    img.onerror = () => reject(new Error('图片加载失败'))
    img.src = dataUri
  })
}

// 采样画布判断是否存在透明像素（有则用 PNG 保留 alpha，否则 JPEG 更省）。
// 抽样而非逐像素：全量 getImageData 在 2048² 上是 16MB 拷贝，抽样足够判断。
function imageHasAlpha(ctx: CanvasRenderingContext2D, w: number, h: number): boolean {
  try {
    const step = Math.max(1, Math.floor(Math.max(w, h) / 64))
    const data = ctx.getImageData(0, 0, w, h).data
    for (let y = 0; y < h; y += step) {
      for (let x = 0; x < w; x += step) {
        if (data[(y * w + x) * 4 + 3] !== 255) return true
      }
    }
  } catch {
    // canvas 被污染（跨域图）时保守用 PNG
    return true
  }
  return false
}

function App() {
  const [sessions, setSessions] = useState<UISession[]>([])
  const [currentID, setCurrentID] = useState<string | null>(null)
  // ── 多工作区（参考 DSH workspace 模型）：工作区→会话两级导航 ──
  const [workspaces, setWorkspaces] = useState<UIWorkspace[]>([])
  const [currentWorkspaceID, setCurrentWorkspaceID] = useState<string | null>(null)
  const [showArchived, setShowArchived] = useState(false)
  // ref 镜像：让 loadSessions 始终读到最新工作区/归档状态，避免 useCallback 闭包捕获旧值
  // （否则在 setCurrentWorkspaceID/setShowArchived 后立刻调用 loadSessions 会加载旧工作区）。
  const currentWSRef = useRef<string | null>(null)
  const showArchivedRef = useRef(false)
  const [messages, setMessages] = useState<UIMessage[]>([])
  const [input, setInput] = useState('')
  // 流式状态在下方由 runningSessions 派生（P4：按会话隔离）。
  const [streamText, setStreamText] = useState('')
  const [streamReason, setStreamReason] = useState('')
  const [error, setError] = useState('')
  // ── 工具调用（agent-bridge 权限模型）──
  const [toolActivity, setToolActivity] = useState<string | null>(null)
  // 并行工具计数（P1-1）：同一轮多个工具会同时执行，
  // 单个状态字符串会被互相覆盖，因此额外显示「N 个工具并行执行中」。
  const [activeTools, setActiveTools] = useState(0)
  // P3-1：工具确认会在单轮并行（executeToolBatch）时同时发起多个；
  // 必须串行为一个接一个的三态模态，单独弹出 N 个确认框会混乱。
  const confirmQueueRef = useRef<toolConfirmRequest[]>([])
  // A1：模型的提问队列（question 工具）。与 confirm 队列分开——
  // 两者一次各弹一个，但共用「串行、逐个展示」的节奏。
  const questionQueueRef = useRef<QuestionChoiceRequest[]>([])
  // A6：计划审阅（exit_plan_mode 工具）。与 question / confirm 队列分离。
  const [planReview, setPlanReview] = useState<PlanReviewRequestView | null>(null)
  const planReviewRef = useRef<PlanReviewRequestView | null>(null)
  // A6：计划模式（每会话状态，权威值在 DB；切换会话时从 Session 模型恢复）
  const [planModeOn, setPlanModeOn] = useState(false)
  // A5：待办清单（todo 工具）。按会话缓存：打开会话时拉取，工具循环结束后刷新。
  const [todos, setTodos] = useState<TodoItemView[]>([])
  const todosRef = useRef<TodoItemView[]>([])
  todosRef.current = todos
  // B2b：agent 团队（team_create）。按会话拉取，team:settled 时刷新。
  const [teams, setTeams] = useState<TeamView[]>([])
  // ── 附件（多模态输入，参考 DSH attachments）──
  const [pendingAttachments, setPendingAttachments] = useState<MessageAttachment[]>([])
  const fileInputRef = useRef<HTMLInputElement>(null)

  const [settingsOpen, setSettingsOpen] = useState(false)
  // 撤销栈可视化弹窗（P5-3）：展示会话的文件改动时间线，可一键回滚。
  const [timelineOpen, setTimelineOpen] = useState(false)
  // 会话分支弹窗（P6 / Pi /tree + /fork）：切活动叶子、从任意点继续、分叉新会话。
  const [branchOpen, setBranchOpen] = useState(false)
  // Git worktree 隔离面板（P5-4）：并行会话的文件系统级隔离。
  const [worktreeOpen, setWorktreeOpen] = useState(false)
  const [settings, setSettings] = useState<UISettings>({
    apiKey: '', model: 'deepseek-chat', baseURL: 'https://api.deepseek.com',
    useGateway: true, useTools: true, sandboxAclEnabled: false, persistentShellEnabled: false, codeModeEnabled: false, subagentEnabled: false, teamEnabled: false, jobEnabled: false, usePiCLI: false, piBinary: 'pi',
    theme: 'system', toolOutputMaxLines: 2000, toolOutputMaxBytes: 51200,
    retryEnabled: true, retryMaxAttempts: 3, retryBaseDelayMs: 1000,
  })
  // 设置弹窗草稿：取消时丢弃，不在未保存时污染全局 settings（旧实现直接改全局 state）。
  const [draftSettings, setDraftSettings] = useState<UISettings | null>(null)
  const [showKey, setShowKey] = useState(false)
  const [saveError, setSaveError] = useState('')
  // 设置弹窗当前标签页：通用（API Key/模型/网关）/ 插件（DSH 插件管理）/ 数据（备份/导出/导入/自动备份）/ 存储（WAL/监控/VACUUM）
  const [settingsTab, setSettingsTab] = useState<SettingsTab>('general')
  // DSH 本地 OpenAI 网关（dsh-providers-hub）
  const [hubAvailable, setHubAvailable] = useState(false)
  const [hubMessage, setHubMessage] = useState('')
  const [hubModels, setHubModels] = useState<HubModel[]>([])
  const [hubEfforts, setHubEfforts] = useState<HubReasoningEffort[]>([])
  const [hubBaseURL, setHubBaseURL] = useState('')
  // DSH jet-hub 账号池（多 provider 凭证/额度，只读）
  const [hubAccounts, setHubAccounts] = useState<HubAccount[]>([])
  // DSH 签到/信用领取 + 用量统计（只读）
  const [hubCheckin, setHubCheckin] = useState<HubCheckin | null>(null)
  const [hubUsage, setHubUsage] = useState<HubUsage | null>(null)
  // 模型目录搜索（网关模式，311 个模型需过滤）
  const [modelSearch, setModelSearch] = useState('')
  // 输入窗口模型切换面板开合
  const [modelPanelOpen, setModelPanelOpen] = useState(false)
  // DSH 插件管理（市场/已安装）
  const [marketPlugins, setMarketPlugins] = useState<MarketPlugin[]>([])
  const [installedPlugins, setInstalledPlugins] = useState<InstalledPlugin[]>([])
  const [pluginError, setPluginError] = useState<string | null>(null)
  const [pluginBusy, setPluginBusy] = useState<string | null>(null)
  const [searchTerm, setSearchTerm] = useState('')
  const [searchResults, setSearchResults] = useState<SearchResult[]>([])
  const [searching, setSearching] = useState(false)
  const [searchPage, setSearchPage] = useState(0)
  const [searchPageSize] = useState(20)
  const [searchTotal, setSearchTotal] = useState(0)
  const searchDebounceRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const [backingUp, setBackingUp] = useState(false)
  const [backupResult, setBackupResult] = useState<string | null>(null)
  const [backupError, setBackupError] = useState<string | null>(null)
  const [exportingSession, setExportingSession] = useState<string | null>(null)
  const [editingMessageId, setEditingMessageId] = useState<string | null>(null)
  const [editMessageText, setEditMessageText] = useState('')
  const [editingMessageSaving, setEditingMessageSaving] = useState(false)
  const [editingMessageError, setEditingMessageError] = useState<string | null>(null)
  // 本次发送临时切换 deepseek-reasoner（经隔离上下文 + 右偏拦截器，不影响全局设置）
  const [scopedReasoner, setScopedReasoner] = useState(false)
  const [autoBackupConfig, setAutoBackupConfig] = useState<AutoBackupConfigUI | null>(null)
  const [autoBackupLoading, setAutoBackupLoading] = useState(false)
  const [autoBackupSaving, setAutoBackupSaving] = useState(false)
  const [dbStats, setDbStats] = useState<DBStatsUI | null>(null)

  // 请求代次：防止上一轮残留的 buffer 串入新一轮（SICP 赋值/引用透明）。
  // 最近一次请求的代次（审计 F6，2026-11-17：**只服务搜索**）。
  // 修复前 sendPayload/handleRegenerate 也递增同一 ref——发送一条消息会把
  // 在途搜索判为「过时」，其 finally 因代次不匹配跳过 setSearching(false)
  // → 搜索 spinner 永久卡住。发送与搜索的代次语义彻底分离。
  const requestSeqRef = useRef(0)
  // 流式期间实时展示的 diff（commit 后清空，改由消息携带）
  const [streamDiffs, setStreamDiffs] = useState<ToolDiff[]>([])

  // ── P4 并行多会话：流式状态改为**按会话**缓冲 ──
  // 共享单一累加器时，会话 A 的 delta 会写进当前可见的会话 B（历史/内容错乱）。
  // 因此每个会话各自维护 text/reason/diffs/committed，落盘时按 sessionID 取自己的。
  // usage 是内层 usageInfo（{promptTokens,...}），不是外层 ChatUsageEvent（{sessionID, usage}）。
  // 二者混淆过一次（靠 as 强转骗过 tsc），此处明确用 usageInfo。
  type StreamBuf = { text: string; reason: string; diffs: ToolDiff[]; committed: boolean; usage: UsageInfoModel | null }
  const streamsRef = useRef<Map<string, StreamBuf>>(new Map())
  const getBuf = useCallback((sid: string): StreamBuf => {
    let b = streamsRef.current.get(sid)
    if (!b) {
      b = { text: '', reason: '', diffs: [], committed: false, usage: null }
      streamsRef.current.set(sid, b)
    }
    return b
  }, [])
  // 正在生成的会话集合（驱动「生成中」状态与侧栏徽标）
  const [runningSessions, setRunningSessions] = useState<string[]>([])
  const runningSet = useMemo(() => new Set(runningSessions), [runningSessions])
  // 与 runningSet 同步的**可变 ref**：事件回调里需要「此刻」的值，
  // 而 useMemo 的 Set 是渲染期快照（offSettled 先 setRunningSessions 再同步读，
  // 读到的仍是旧值 → 排队消息会被误判成「还在跑」而永不发出）。
  const runningRef = useRef<Set<string>>(new Set())
  const updateRunning = useCallback((sid: string, on: boolean) => {
    const next = new Set(runningRef.current)
    if (on) next.add(sid)
    else next.delete(sid)
    runningRef.current = next
    setRunningSessions([...next])
  }, [])
  // 最近一次请求的 token 计量（P0-4）：随消息切换恢复，显示在 composer 底部
  const [lastUsage, setLastUsage] = useState<UsageInfoModel | null>(null)
  // 会话累计（P0-4 补遗）：随消息/会话变化刷新
  const [usageSummary, setUsageSummary] = useState<SessionUsageSummaryModel | null>(null)
  // 当前会话是否在生成中（P4：只影响本会话的输入框与停止按钮；
  // 其它会话并行生成时，本会话仍可正常发送）。
  const streaming = runningSet.has(currentID ?? '')
  // ── 排队消息（P6 steering / followUp，对齐 Pi）──
  // 流式中发送的消息进入队列，本轮结束后自动作为新一轮发出；
  // 中止时按 Pi 语义**退回编辑器**（不自动发送，让用户改）。
  //
  // 队列**按会话**分开：Pi 的 deliverAs 绑定的是 run（= 本项目的「当前会话一轮」），
  // 切会话后再排空会把消息发到错误的会话里。
  const queuedRef = useRef<Map<string, { id: string; text: string; attachments: MessageAttachment[] }[]>>(new Map())
  const [queuedCounts, setQueuedCounts] = useState<Record<string, number>>({})
  // 排队提示**按会话**存（与队列同生命周期）：否则在 A 排队后切到 B，
  // B 的 composer 会显示 A 的排队状态（实测混淆）。
  const [queueNotices, setQueueNotices] = useState<Record<string, string | null>>({})
  const queuedCount = queuedCounts[currentID ?? ''] ?? 0
  const queueNotice = queueNotices[currentID ?? ''] ?? null
  // 当前会话的队列明细（供 composer 展示与撤回）。
  // 每次渲染重算——queuedRef 是可变 ref，明细必须跟随渲染刷新。
  const queuedItems = (queuedRef.current.get(currentID ?? '') ?? []).map(({ id, text }) => ({ id, text }))
  // 事件回调里读最新当前会话（effect 依赖为空，闭包会过期）
  const currentIDRef = useRef<string | null>(null)
  currentIDRef.current = currentID

  // 搜索分页 ref：timeout 内读取最新页码，避免 debounce effect 依赖 searchPage 造成翻页被重置。
  const searchPageRef = useRef(0)
  const messagesRef = useRef<UIMessage[]>([])
  messagesRef.current = messages

  const [dbSize, setDbSize] = useState<number | null>(null)
  // ── 上下文用量（P0-2）：显示 ~已用/窗口 + 手动压缩 ──
  const [contextStats, setContextStats] = useState<ContextStatsModel | null>(null)
  const [compacting, setCompacting] = useState(false)
  const [dbPages, setDbPages] = useState<number | null>(null)
  const [walBusy, setWalBusy] = useState<number | null>(null)
  const [walLogFrames, setWalLogFrames] = useState<number | null>(null)
  const [walCheckpoint, setWalCheckpoint] = useState<number | null>(null)
  const [backups, setBackups] = useState<BackupEntry[]>([])
  const [backupDialogOpen, setBackupDialogOpen] = useState(false)
  const [restoring, setRestoring] = useState(false)
  const [exporting, setExporting] = useState(false)
  const [exportResult, setExportResult] = useState<string | null>(null)
  const [exportError, setExportError] = useState<string | null>(null)
  const [importing, setImporting] = useState(false)
  const [importResult, setImportResult] = useState<string | null>(null)
  const [importError, setImportError] = useState<string | null>(null)
  const [vacuuming, setVacuuming] = useState(false)
  const [vacuumResult, setVacuumResult] = useState<string | null>(null)
  const [vacuumError, setVacuumError] = useState<string | null>(null)
  const [editingId, setEditingId] = useState<string | null>(null)
  const [editText, setEditText] = useState('')

  // 虚拟滚动：测量高度、裁剪可见消息并维持贴底（见 hooks/useVirtualScroll）。
  const {
    containerRef,
    measureMessageHeight,
    handleListScroll,
    measureContainerHeight,
    virtualMessages,
    virtualOffsetTop,
    virtualOffsetBottom,
  } = useVirtualScroll(messages, streamText, streamReason)

  // ── 会话加载 ──
  // 加载工作区列表；确保当前工作区有效（默认选第一个）。
  const loadWorkspaces = useCallback(async () => {
    try {
      const list = await SessionStore.ListWorkspaces() as WorkspaceModel[]
      setWorkspaces(list.map((w) => ({ id: w.id, name: w.name, path: w.path || '', sessionCount: w.sessionCount ?? 0 })))
      if (list.length > 0) {
        const cur = currentWorkspaceID
        const valid = cur && list.some((w) => w.id === cur)
        if (!valid) {
          setCurrentWorkspaceID(list[0].id)
        }
      }
    } catch (e) { console.error('loadWorkspaces', e) }
  }, [currentWorkspaceID])

  // 加载当前工作区（含/不含归档）的会话列表。
  const loadSessions = useCallback(async () => {
    // 从 ref 读取最新值（不受闭包陈旧影响）；ref 由 state 镜像/切换函数同步维护。
    const wsID = currentWSRef.current
    if (!wsID) return
    try {
      const list = await SessionStore.ListSessionsByWorkspace(wsID, showArchivedRef.current) as any[]
      setSessions(list.map((s: any) => ({ id: s.id, title: s.title, pinned: !!s.pinned, workspaceId: s.workspaceId, archived: !!s.archived, parentSessionId: s.parentSessionId || undefined })))
    } catch (e) { console.error('loadSessions', e) }
  }, [])

  // 审计 F1（2026-11-16）：会话加载代次——openSession 的异步恢复（GetMessages/
  // GetSession）在快速连点 A→B 时会乱序返回，过期响应会把 B 的列表覆盖成 A 的
  // 消息（搜索路径早有同类守卫，会话加载此前没修）。
  const sessionLoadSeqRef = useRef(0)

  const openSession = useCallback(async (id: string) => {
    const loadSeq = ++sessionLoadSeqRef.current
    setCurrentID(id)
    // 审计 F3：工具活动计数随会话切换重置——activeTools/toolActivity 按
    // 「事件到达时的 currentID」过滤，切走后 end 事件被滤掉，计数会残留到
    // 该会话下次 settle 才清零（视觉上 B 会话顶栏挂着 A 的"工具执行中"）。
    setActiveTools(0)
    setToolActivity(null)
    // 计划模式乐观清零：GetSession 往返前不显示上一会话的旧值。
    setPlanModeOn(false)
    try {
      const msgs = await SessionStore.GetMessages(id) as any[]
      if (loadSeq !== sessionLoadSeqRef.current) return // 过期加载：丢弃
      setMessages(msgs.map(toUIMessage))
    } catch (e) {
      if (loadSeq !== sessionLoadSeqRef.current) return
      console.error(e)
      setMessages([])
      setError(`加载会话失败：${String((e as any)?.message ?? e)}`)
    }
    if (loadSeq !== sessionLoadSeqRef.current) return
    // 切换会话清掉上一会话的编辑态（旧实现残留 editingMessageId / 文本 / 错误）。
    setEditingMessageId(null)
    setEditMessageText('')
    setEditingMessageError(null)
    setError('')
    // P4：切到某会话时恢复它**自己的**流式缓冲（若它正在后台生成）。
    const buf = streamsRef.current.get(id)
    setStreamText(buf?.text ?? '')
    setStreamReason(buf?.reason ?? '')
    setStreamDiffs(buf?.diffs ?? [])
    // P0-4：恢复该会话最近一次 usage 显示
    setLastUsage(buf?.usage ?? null)
    // A5：恢复该会话的待办清单（每会话一份，独立于消息投影）。
    // 注意：refreshTodos 声明在下方（useCallback 提升由 React 保证），
    // 这里用 ref 避免把 refreshTodos 加进依赖导致 openSession 频繁重建。
    void refreshTodosRef.current(id)
    // B2b：恢复该会话的团队列表（运行时状态，重启后为空是预期行为）。
    void refreshTeamsRef.current(id)
    // A6：恢复该会话的计划模式状态（权威值在 DB）。
    SessionStore.GetSession(id)
      .then((s: any) => {
        if (loadSeq !== sessionLoadSeqRef.current) return
        setPlanModeOn(!!s?.planMode)
      })
      .catch(() => {
        if (loadSeq === sessionLoadSeqRef.current) setPlanModeOn(false)
      })
  }, [])

  // 跨会话全文搜索：调用 Go 端 FTS5 接口。
  // 不再静默降级为「仅当前会话」的本地匹配（旧实现吞掉一切后端错误，
  // 用户看到不完整结果却不知情）；失败时给出显式错误提示。
  const searchMessages = useCallback(async (query: string, page: number, seq?: number) => {
    const q = query.trim()
    if (!q) {
      setSearchResults([])
      setSearchTotal(0)
      return
    }
    setSearching(true)
    try {
      const offset = page * searchPageSize
      const [results, total] = await Promise.all([
        SessionStore.SearchMessages(q, searchPageSize, offset),
        SessionStore.SearchMessagesCount(q),
      ])
      // 丢弃过时响应（快速输入 / 翻页时避免旧结果覆盖新结果）
      if (seq !== undefined && seq !== requestSeqRef.current) return
      setSearchResults(results as SearchResult[])
      setSearchTotal(total as number)
    } catch (e) {
      if (seq !== undefined && seq !== requestSeqRef.current) return
      setError(`搜索失败：${String((e as any)?.message ?? e)}`)
      setSearchResults([])
      setSearchTotal(0)
    } finally {
      if (seq === undefined || seq === requestSeqRef.current) setSearching(false)
    }
  }, [searchPageSize])

  // 创建数据库备份（VACUUM INTO 一致性快照）
  const handleBackup = useCallback(async () => {
    setBackingUp(true)
    setBackupResult(null)
    setBackupError(null)
    try {
      const destPath = await SessionStore.CreateBackup()
      setBackupResult(destPath)
    } catch (e: any) {
      setBackupError(String(e?.message ?? e ?? '备份失败'))
    } finally {
      setBackingUp(false)
    }
  }, [])

  // 加载上下文用量（P0-2）：供 composer 显示 ~已用/窗口 与「即将压缩」提示。
  const loadContextStats = useCallback(async () => {
    if (!currentID) {
      setContextStats(null)
      return
    }
    try {
      const st = await ChatService.GetContextStats(currentID, settings.model)
      setContextStats(st as ContextStatsModel)
    } catch {
      // 统计是非核心功能，失败静默（不打断对话）
    }
  }, [currentID, settings.model])

  // ── 项目信任（P3-2）──
  // 工作区绑定目录的信任状态：未决策时在聊天区顶部显示提示条。
  const wsDir = workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''
  const [trustStatus, setTrustStatus] = useState<{ trusted: boolean; decided: boolean } | null>(null)
  useEffect(() => {
    if (!wsDir) {
      setTrustStatus(null)
      return
    }
    ChatService.WorkspaceTrust(wsDir)
      .then((s) => setTrustStatus({ trusted: !!s.trusted, decided: !!s.decided }))
      .catch(() => setTrustStatus(null))
  }, [wsDir, currentWorkspaceID])

  const setTrust = useCallback(async (trusted: boolean) => {
    if (!wsDir) return
    try {
      await ChatService.SetWorkspaceTrust(wsDir, trusted)
      setTrustStatus({ trusted, decided: true })
    } catch (e: any) {
      setError(`保存信任决策失败：${String(e?.message ?? e)}`)
    }
  }, [wsDir])

  // ── 工具确认三态审批（P3-1）──  // 按 FIFO 弹出队列头，回填选择（once/always/reject），再处理下一个。
  // 审计 E5（2026-11-17）：queueVersion 显式递增替代 300ms questionTick 轮询——
  // ref 队列变化不触发 React，旧实现用定时器轮询强制重渲染（消息传递模型
  // 退化为轮询）。所有入队/出队点调用 bumpQueues，渲染即时且零空转。
  const [queueVersion, setQueueVersion] = useState(0)
  const bumpQueues = useCallback(() => setQueueVersion((n) => n + 1), [])
  // D1：目标横条刷新键——settled / 会话切换 / goal 工具调用后递增。
  const [goalRefreshKey, setGoalRefreshKey] = useState(0)
  // D7：交付物声明（present 工具声明，随会话持久化；settled / 会话切换刷新）
  const [deliverables, setDeliverables] = useState<Deliverable[]>([])

  const handleConfirmChoice = useCallback((choice: ConfirmChoice) => {
    if (!confirmQueueRef.current.length) return
    const req = confirmQueueRef.current[0]
    confirmQueueRef.current = confirmQueueRef.current.slice(1)
    bumpQueues()
    // tool:confirm 由 React 事件触发，但选择不能等 while 再回传，
    // 先清界面，待 Go 侧收到选择后再弹出下一个（如果还有）。
    if (confirmQueueRef.current.length === 0) {
      setToolActivity(null)
    }
    if (req.id) {
      return ChatService.RespondToolConfirmChoice(req.id, choice).catch((e: any) => {
        console.error(e)
        setError(`工具确认回填失败：${String(e?.message ?? e)}`)
      })
    }
    return Promise.resolve()
  }, [bumpQueues])

  const waitingConfirm = confirmQueueRef.current[0] ?? null
  const confirmQueueSize = confirmQueueRef.current.length
  void queueVersion

  // ── A5：待办清单拉取 ──
  const refreshTodos = useCallback(async (sid: string) => {
    if (!sid) { setTodos([]); return }
    try {
      const items = await SessionStore.GetTodoList(sid)
      setTodos((items ?? []).map((it: any) => ({
        text: String(it.text ?? ''),
        status: String(it.status ?? 'pending'),
      })))
    } catch (e) {
      console.error('GetTodoList failed', e)
    }
  }, [])
  const refreshTodosRef = useRef(refreshTodos)
  refreshTodosRef.current = refreshTodos

  // ── B2b：团队列表拉取 ──
  const refreshTeams = useCallback(async (sid: string) => {
    if (!sid) { setTeams([]); return }
    try {
      const list = await ChatService.ListTeams(sid)
      setTeams((list ?? []).map((it: any) => ({
        teamId: String(it.teamId ?? ''),
        goal: String(it.goal ?? ''),
        state: String(it.state ?? 'running'),
        memberCount: Number(it.memberCount ?? 0),
        createdAt: Number(it.createdAt ?? 0),
        settledAt: Number(it.settledAt ?? 0),
      })))
    } catch (e) {
      console.error('ListTeams failed', e)
    }
  }, [])
  const refreshTeamsRef = useRef(refreshTeams)
  refreshTeamsRef.current = refreshTeams

  // ── A1：模型提问的回答/跳过 ──
  // 回答经 RespondQuestionAnswer 回填（与 confirm 回填同通道模式）。
  const handleQuestionAnswer = useCallback((id: string, answer: string) => {
    if (!questionQueueRef.current.length) return
    questionQueueRef.current = questionQueueRef.current.slice(1)
    bumpQueues()
    ChatService.RespondQuestionAnswer(id, answer).catch((e: any) => {
      console.error(e)
      setError(`提问回填失败：${String(e?.message ?? e)}`)
    })
  }, [bumpQueues])
  const handleQuestionDismiss = useCallback((id: string) => {
    if (!questionQueueRef.current.length) return
    questionQueueRef.current = questionQueueRef.current.slice(1)
    bumpQueues()
    // 跳过 = 空答案，后端返回「用户没有回答」的降级说明
    ChatService.RespondQuestionAnswer(id, '').catch((e: any) => {
      console.error(e)
      setError(`提问回填失败：${String(e?.message ?? e)}`)
    })
  }, [bumpQueues])
  // 审计 E5：questionTick 300ms 轮询已删除——queueVersion 显式递增替代。
  const waitingQuestion = questionQueueRef.current[0] ?? null
  const questionQueueSize = questionQueueRef.current.length

  // ── 撤销 / 重做（P2-2）──
  // 回滚到「保留前 keep 条消息」：文件 + 对话一起回滚（后端保证只动边界之后的路径）。
  const handleUndo = useCallback(async (keep: number) => {
    if (!currentID || streaming) return
    try {
      const pv = await ChatService.UndoPreview(currentID, keep)
      const files = (pv?.files ?? []) as any[]
      const list = files.map((f) => `  ${f.action === 'delete' ? '删除' : '还原'} ${f.path}`).join('\n')
      // 审计 C8（2026-11-17）：超过快照上限（2MiB）的文件不在回滚范围——
      // 显式列出，避免用户误以为回滚覆盖了全部改动。
      const skipped = (pv?.skippedOverlimit ?? []) as string[]
      const skippedList = skipped.map((p) => `  ${p}`).join('\n')
      const lines = [
        `回滚到前 ${keep} 条消息：`,
        `· 移除 ${pv?.removedMessages ?? 0} 条消息（${pv?.removedAssistants ?? 0} 个助手轮次）`,
        files.length > 0 ? `· 文件改动：\n${list}` : '· 没有需要还原的文件',
        skipped.length > 0 ? `· ⚠ 以下文件超过快照上限（2MiB），不在回滚范围内：\n${skippedList}` : '',
        '',
        '注意：只回滚工具改动的文件内容；shell 命令对外部服务/进程/数据库/网络的副作用不会撤销。',
        '',
        '继续？',
      ].filter((l) => l !== '')
      if (!window.confirm(lines.join('\n'))) return
      const res = await ChatService.UndoTo(currentID, keep)
      if ((res?.failed ?? []).length > 0) {
        setError(`部分文件回滚失败：${(res.failed ?? []).join('、')}`)
      }
      await openSession(currentID)
      await loadSessions()
      await loadContextStats()
    } catch (e: any) {
      setError(`回滚失败：${String(e?.message ?? e)}`)
    }
  }, [currentID, streaming, openSession, loadSessions, loadContextStats])

  // 重做最近一次回滚（文件 + 复活消息）。
  const handleRedo = useCallback(async () => {
    if (!currentID || streaming) return
    try {
      const res = await ChatService.RedoLastUndo(currentID)
      if ((res?.failed ?? []).length > 0) {
        setError(`部分文件重做失败：${(res.failed ?? []).join('、')}`)
      }
      await openSession(currentID)
      await loadSessions()
      await loadContextStats()
    } catch (e: any) {
      setError(`重做失败：${String(e?.message ?? e)}`)
    }
  }, [currentID, streaming, openSession, loadSessions, loadContextStats])

  // 手动压缩上下文（ROADMAP P0-2）：把早期历史摘要化以腾出窗口。
  const handleCompactContext = useCallback(async () => {
    if (!currentID || streaming || compacting) return
    setCompacting(true)
    try {
      await ChatService.CompactSession(currentID)
      await loadContextStats()
      // 压缩不改写可见消息（只影响后续上下文），因此无需重载 messages。
    } catch (e: any) {
      setError(`压缩上下文失败：${String(e?.message ?? e)}`)
    } finally {
      setCompacting(false)
    }
  }, [currentID, streaming, compacting, loadContextStats])

  // 切换活动叶子（P6 / Pi /tree）：切到该条目所在分支，上下文与新消息都跟着走。
  // 原始历史一条不删——切回原叶子即可回到原来的对话。
  const handleSelectLeaf = useCallback(async (uid: string) => {
    if (!currentID || streaming) return
    await SessionStore.SetActiveLeaf(currentID, uid)
    await openSession(currentID)
    await loadSessions()
    await loadContextStats()
  }, [currentID, streaming, openSession, loadSessions, loadContextStats])

  // 分叉会话（P6 / Pi /fork）：把「根 → 该条目」复制到新会话，不带兄弟分支过去。
  const handleForkSession = useCallback(async (uid: string) => {
    if (!currentID || streaming) return
    const newID = await SessionStore.ForkSession(currentID, uid, currentWorkspaceID ?? '')
    await loadSessions()
    await openSession(newID)
    await loadContextStats()
  }, [currentID, streaming, currentWorkspaceID, loadSessions, openSession, loadContextStats])

  // 克隆当前活动分支（Pi /clone）：复制「根 → 当前活动叶子」到新会话。
  const handleCloneSession = useCallback(async () => {
    if (!currentID || streaming) return
    const newID = await SessionStore.CloneSession(currentID, currentWorkspaceID ?? '')
    await loadSessions()
    await openSession(newID)
    await loadContextStats()
  }, [currentID, streaming, currentWorkspaceID, loadSessions, openSession, loadContextStats])

  // 为指定分支生成 LLM 说明（Pi branch summary）。
  // 走 ChatService（需要解析请求设置拿 baseURL/apiKey/model）。
  const handleSummarizeBranch = useCallback(async (uid: string) => {
    if (!currentID) return
    const summary = await ChatService.SummarizeBranch(currentID, uid)
    // 落库由后端完成，这里只刷新 UI（摘要不在消息列表中显示）
    await loadContextStats()
    return summary
  }, [currentID, loadContextStats])

  // 加载数据库大小信息（绑定返回 [sizeBytes, pages] 元组）
  const loadDbSize = useCallback(async () => {
    try {
      const [sizeBytes, pages] = await SessionStore.DatabaseSize()
      setDbSize(sizeBytes)
      setDbPages(pages)
    } catch {
      // 忽略错误，监控非核心功能
    }
  }, [])

  // 加载数据库连接池统计信息（对应 ch02 并发控制、ch07 监控）
  const loadDbStats = useCallback(async () => {
    try {
      const stats = await SessionStore.DBStats()
      setDbStats(stats as DBStatsUI)
    } catch {
      // 忽略错误，监控非核心功能
    }
  }, [])

  // 加载自动备份配置（对应 ch07 备份/实用工具能力）
  const loadAutoBackupConfig = useCallback(async () => {
    setAutoBackupLoading(true)
    try {
      const config = await SessionStore.GetAutoBackupConfig()
      setAutoBackupConfig(config as AutoBackupConfigUI)
    } catch {
      // 忽略错误，监控非核心功能
    } finally {
      setAutoBackupLoading(false)
    }
  }, [])

  // 加载 WAL 检查点状态
  const loadWalStatus = useCallback(async () => {
    try {
      const info = await SessionStore.WalStatus()
      setWalBusy(info.busy)
      setWalLogFrames(info.logFrames)
      setWalCheckpoint(info.checkpoint)
    } catch {
      // 忽略错误，监控非核心功能
    }
  }, [])

  // 加载备份列表
  const loadBackups = useCallback(async () => {
    try {
      const list = await SessionStore.ListBackups()
      setBackups(list as BackupEntry[])
    } catch {
      // 忽略错误
    }
  }, [])

  // 探测 DSH 本地 OpenAI 网关并拉取模型目录（dsh-providers-hub 接入）。
  const loadHub = useCallback(async () => {
    try {
      const st: HubGatewayStatus = await HubService.DetectHubGateway()
      setHubAvailable(st.available)
      setHubMessage(st.message ?? '')
      setHubBaseURL(st.baseURL ?? '')
      if (st.available) {
        const [models, efforts] = await Promise.all([
          HubService.ListHubModels(),
          HubService.ListHubReasoningEfforts(),
        ])
        setHubModels(models)
        setHubEfforts(efforts)
      } else {
        setHubModels([])
        setHubEfforts([])
      }
    } catch (e) {
      console.error('loadHub', e)
      setHubAvailable(false)
      setHubMessage(String(e))
    }
  }, [])

  // 加载 DSH 插件市场与已安装插件（自由安装）。
  const loadPlugins = useCallback(async () => {
    try {
      const [market, installed] = await Promise.all([
        HubService.ListMarketPlugins(),
        HubService.ListInstalledPlugins(),
      ])
      setMarketPlugins(market)
      setInstalledPlugins(installed)
    } catch (e) {
      console.error('loadPlugins', e)
      setPluginError(String(e))
    }
  }, [])

  // 加载 DSH jet-hub 账号池（多 provider 凭证/额度，只读展示）。
  const loadAccounts = useCallback(async () => {
    try {
      const accounts = await HubService.ListHubAccounts()
      setHubAccounts(accounts)
    } catch (e) {
      console.error('loadAccounts', e)
    }
  }, [])

  // 加载 DSH 签到/信用领取状态 + 用量统计（只读展示）。
  const loadCredit = useCallback(async () => {
    try {
      const [checkin, usage] = await Promise.all([
        HubService.ListHubCheckin(),
        HubService.ListHubUsage(7),
      ])
      setHubCheckin(checkin)
      setHubUsage(usage)
    } catch (e) {
      console.error('loadCredit', e)
    }
  }, [])

  // 删除备份（原为「请手动删除」假功能，现接 Go 侧 DeleteBackup）。
  const handleDeleteBackup = useCallback(async (name: string) => {
    if (!window.confirm(`确定要删除备份 "${name}" 吗？`)) return
    try {
      await SessionStore.DeleteBackup(name)
      await loadBackups()
      setBackupError(null)
    } catch (e: any) {
      setBackupError(String(e?.message ?? e ?? '删除备份失败'))
    }
  }, [loadBackups])

  // 从备份恢复
  const handleRestore = useCallback(async (backupPath: string) => {
    if (!window.confirm(`确定要从备份恢复数据库吗？\n备份：${backupPath}\n\n此操作会覆盖当前所有会话数据，且不可撤销。`)) {
      return
    }
    setRestoring(true)
    try {
      await SessionStore.RestoreFromBackup(backupPath)
      setBackupDialogOpen(false)
      await loadSessions()
      await loadDbSize()
      await loadWalStatus()
      await loadBackups()
      setBackupResult('已从备份恢复，请重启应用以完全生效')
    } catch (e: any) {
      setBackupError(String(e?.message ?? e ?? '恢复失败'))
    } finally {
      setRestoring(false)
    }
  }, [loadSessions, loadDbSize, loadWalStatus, loadBackups])

  // Wails v3 把 Go []byte 序列化为 base64 字符串；导出解码为 UTF-8 明文 JSON，
  // 导入再编码回 base64，否则迁移闭环断裂（见 ANALYSIS.md §1.3）。
  const decodeExport = useCallback((raw: unknown): string => {
    const b64 = String(raw ?? '')
    const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0))
    return new TextDecoder().decode(bytes)
  }, [])
  const encodeImport = useCallback((text: string): string => {
    const bytes = new TextEncoder().encode(text)
    let bin = ''
    for (const b of bytes) bin += String.fromCharCode(b)
    return btoa(bin)
  }, [])
  const downloadJSON = useCallback((text: string, filename: string) => {
    const blob = new Blob([text], { type: 'application/json;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = filename
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    URL.revokeObjectURL(url)
  }, [])

  // 导出所有会话为可读 JSON
  const handleExport = useCallback(async () => {
    setExporting(true)
    setExportResult(null)
    setExportError(null)
    try {
      const raw = await SessionStore.ExportSessionsJSON()
      downloadJSON(decodeExport(raw), `deepseek-desktop-export-${new Date().toISOString().slice(0, 10)}.json`)
      setExportResult('已导出 JSON 文件')
    } catch (e: any) {
      setExportError(String(e?.message ?? e ?? '导出失败'))
    } finally {
      setExporting(false)
    }
  }, [decodeExport, downloadJSON])

  // 导出单个会话为可读 JSON
  const handleExportSession = useCallback(async (sessionID: string, sessionTitle: string) => {
    setExportingSession(sessionID)
    setExportError(null)
    try {
      const raw = await SessionStore.ExportSessionJSON(sessionID)
      const safeTitle = sessionTitle.replace(/[^\w\u4e00-\u9fa5-]/g, '_') || '会话'
      downloadJSON(decodeExport(raw), `deepseek-desktop-${safeTitle}-${new Date().toISOString().slice(0, 10)}.json`)
      setExportResult('已导出会话 JSON 文件')
    } catch (e: any) {
      // 旧实现误把错误写进 backupError（显示在无关的「数据库备份」区）。
      setExportError(String(e?.message ?? e ?? '导出会话失败'))
    } finally {
      setExportingSession(null)
    }
  }, [decodeExport, downloadJSON])

  // 开始编辑消息
  const startEditMessage = useCallback((messageId: string, currentContent: string) => {
    setEditingMessageId(messageId)
    setEditMessageText(currentContent)
  }, [])

  // 取消编辑消息
  const cancelEditMessage = useCallback(() => {
    setEditingMessageId(null)
    setEditMessageText('')
  }, [])

  // 保存编辑的消息
  const handleEditMessage = useCallback(async (sessionID: string, index: number, newContent: string) => {
    // 输入预验证：空内容拒绝发送请求
    if (!newContent || !newContent.trim()) {
      setEditingMessageError('消息内容不能为空')
      setEditMessageText(newContent)
      return
    }

    // 乐观更新：先更新本地状态，再调用后端
    const editingId = editingMessageId
    setEditingMessageId(null)
    setEditMessageText('')
    setEditingMessageSaving(true)
    setEditingMessageError(null)
    try {
      await SessionStore.EditMessage(sessionID, index, newContent.trim())
      // 编辑后重新加载当前会话的消息，确保前端显示最新内容
      if (currentID === sessionID) {
        const msgs = await SessionStore.GetMessages(sessionID)
        setMessages(msgs.map(toUIMessage))
      }
    } catch (e: any) {
      // 根据错误类型提供不同的提示信息
      let errorMessage = '编辑消息失败'
      if (e?.code === 'ECONNREFUSED' || e?.message?.includes('network')) {
        errorMessage = '网络连接失败，请检查网络连接'
      } else if (e?.message?.includes('timeout')) {
        errorMessage = '请求超时，请稍后重试'
      } else if (e?.message?.includes('404')) {
        errorMessage = '会话不存在，请刷新页面重试'
      } else if (e?.message?.includes('403') || e?.message?.includes('401')) {
        errorMessage = '权限不足，无法编辑该消息'
      } else if (e?.message) {
        errorMessage = e.message
      }
      setEditingMessageError(errorMessage)
      // 编辑失败时恢复编辑状态，保留用户输入
      setEditingMessageId(editingId)
      setEditMessageText(newContent)
    } finally {
      setEditingMessageSaving(false)
    }
  }, [currentID, editingMessageId])

  // 按消息 id 保存编辑（从 MessageList 回调，内部换算为后端索引）。
  const handleSaveEditMessage = useCallback((messageId: string, text: string) => {
    const index = messages.findIndex((m) => m.id === messageId)
    if (index < 0 || !currentID) return
    handleEditMessage(currentID, index, text)
  }, [messages, currentID, handleEditMessage])

  // 设置自动备份配置（对应 ch07 备份/实用工具能力）
  const handleAutoBackupConfigChange = useCallback(async (cfg: AutoBackupConfigUI) => {
    setAutoBackupSaving(true)
    try {
      await SessionStore.SetAutoBackupConfig(cfg)
      setAutoBackupConfig(cfg)
    } catch (e: any) {
      setBackupError(String(e?.message ?? e ?? '保存自动备份配置失败'))
    } finally {
      setAutoBackupSaving(false)
    }
  }, [])

  // 导入 JSON（配合导出功能，实现数据迁移闭环）
  const handleImport = useCallback(async (file: File) => {
    setImporting(true)
    setImportResult(null)
    setImportError(null)
    try {
      const text = await file.text()
      JSON.parse(text) // 校验合法 JSON，避免把任意文件 base64 后灌入数据库
      await SessionStore.ImportSessionsJSON(encodeImport(text))
      await loadSessions()
      await loadDbSize()
      await loadWalStatus()
      setImportResult('导入成功，请重新选择会话查看数据')
    } catch (e: any) {
      setImportError(String(e?.message ?? e ?? '导入失败（文件不是有效的导出 JSON）'))
    } finally {
      setImporting(false)
    }
  }, [encodeImport, loadSessions, loadDbSize, loadWalStatus])

  // 手动 VACUUM 回收碎片空间（对应 ch05 存储管理/空间控制）
  const handleVacuum = useCallback(async () => {
    setVacuuming(true)
    try {
      await SessionStore.VacuumDatabase()
      await loadDbSize()
      setVacuumResult('VACUUM 已执行，碎片空间已回收')
    } catch (e: any) {
      setVacuumError(String(e?.message ?? e ?? 'VACUUM 失败'))
    } finally {
      setVacuuming(false)
    }
  }, [loadDbSize])

  // 首次启动：加载工作区 → 打开默认工作区最近会话，没有则新建（仅挂载一次）。
  // 注意：不依赖 currentWorkspaceID/showArchived，避免切换归档/工作区时重跑初始化
  // （旧实现会在"归档视图为空"时误新建会话，且 📁 切换不刷新列表）。
  // StrictMode 下 effect 会双跑；用 ref 幂等，避免创建两个会话。
  const initializedRef = useRef(false)
  useEffect(() => {
    if (initializedRef.current) return
    initializedRef.current = true;
    (async () => {
      try {
        await loadWorkspaces()
        // currentWorkspaceID 由 loadWorkspaces 异步设置，此处闭包仍为 null，
        // 用默认工作区兜底打开最近会话（重启后回到默认工作区，与既有行为一致）。
        const list = await SessionStore.ListSessionsByWorkspace('ws-default', false) as any[]
        if (list.length > 0) {
          await openSession(list[0].id)
        } else {
          const id = await SessionStore.CreateSessionInWorkspace('ws-default')
          setCurrentID(id)
          setMessages([])
        }
      } catch (e) {
        setError(`初始化失败：${String((e as any)?.message ?? e)}`)
      }
    })()
    SettingsService.GetSettings().then((s: any) => {
      setSettings({
        apiKey: s.apiKey ?? '',
        model: s.model ?? 'deepseek-chat',
        baseURL: s.baseURL ?? 'https://api.deepseek.com',
        useGateway: s.useGateway ?? true,
        useTools: s.useTools ?? true,
        sandboxAclEnabled: s.sandboxAclEnabled ?? false,
        persistentShellEnabled: s.persistentShellEnabled ?? false,
        codeModeEnabled: s.codeModeEnabled ?? false,
        subagentEnabled: s.subagentEnabled ?? false,
        teamEnabled: s.teamEnabled ?? false,
        jobEnabled: s.jobEnabled ?? false,
        usePiCLI: s.usePiCLI ?? false,
        piBinary: s.piBinary ?? 'pi',
        theme: s.theme ?? 'system',
        toolOutputMaxLines: s.toolOutputMaxLines ?? 2000,
        toolOutputMaxBytes: s.toolOutputMaxBytes ?? 51200,
        retryEnabled: s.retryEnabled ?? true,
        retryMaxAttempts: s.retryMaxAttempts ?? 3,
        retryBaseDelayMs: s.retryBaseDelayMs ?? 1000,
        // L2/审计 M2：新加设置项必须进加载映射——逐字段手工挑选曾漏掉
        // observationGuard（后端指针兜底侥幸无恙）与 instructionGlobs（真丢：
        // 用户编辑后重启即被空数组覆盖）。新增字段请同步此映射与 UISettings。
        compactionEnabled: s.compactionEnabled ?? true,
        instructionGlobs: s.instructionGlobs ?? [],
        externalPlugins: s.externalPlugins ?? [],
      })
    }).catch(console.error)
    // config.json 解析失败时后端会退回默认值；把原因显示出来，
    // 否则「配置没生效但界面一切正常」是最难自查的一类故障。
    SettingsService.SettingsLoadError().then((msg: string) => {
      if (msg) setError(msg)
    }).catch(console.error)
    loadDbSize()
    loadWalStatus()
    loadBackups()
    loadDbStats()
    loadAutoBackupConfig()
    loadHub()
    loadPlugins()
    loadAccounts()
    loadCredit()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // ── 主题（P5-6）──
  // 把设置解析为具体主题并写入 <html data-theme>；"system" 跟随系统且实时响应变化。
  useEffect(() => {
    const mq = window.matchMedia?.('(prefers-color-scheme: light)')
    const apply = () => {
      const resolved = settings.theme === 'light' ? 'light'
        : settings.theme === 'dark' ? 'dark'
        : (mq?.matches ? 'light' : 'dark')
      document.documentElement.dataset.theme = resolved
    }
    apply()
    if (settings.theme !== 'system' || !mq) return
    mq.addEventListener?.('change', apply)
    return () => mq.removeEventListener?.('change', apply)
  }, [settings.theme])

  // ref 镜像同步（须在下方响应式 loadSessions 的 effect 之前声明，保证读取到最新值）。
  useEffect(() => { currentWSRef.current = currentWorkspaceID }, [currentWorkspaceID])
  useEffect(() => { showArchivedRef.current = showArchived }, [showArchived])

  // 工作区/归档视图切换时自动刷新会话列表（修复 📁 点击无效）。
  // loadWorkspaces 设置 currentWorkspaceID 后，此 effect 触发首次列表加载；
  // 📁 切换 showArchived 后同样触发，列表随之刷新（不再误新建会话）。
  useEffect(() => {
    if (currentWorkspaceID) {
      loadSessions()
    }
  }, [currentWorkspaceID, showArchived, loadSessions])

  // 上下文用量随「当前会话 / 消息数 / 模型」变化刷新（P0-2）。
  useEffect(() => {
    void loadContextStats()
  }, [loadContextStats, messages.length])

  // 会话 token 累计（P0-4 补遗）：随当前会话 / 消息数刷新。
  useEffect(() => {
    if (!currentID) {
      setUsageSummary(null)
      return
    }
    ChatService.GetSessionUsageSummary(currentID)
      .then((s) => setUsageSummary(s as SessionUsageSummaryModel))
      .catch(() => setUsageSummary(null))
  }, [currentID, messages.length])

  // ── 流式事件 ──
  // rAF 合并：每个 token 只更新一次 state，避免每 delta 触发整段 Markdown 重解析
  // 与虚拟滚动的强制布局读取（见 ANALYSIS.md §2.3）。
  const streamRafRef = useRef<number | null>(null)
  const scheduleStreamRender = useCallback(() => {
    if (streamRafRef.current !== null) return
    streamRafRef.current = requestAnimationFrame(() => {
      streamRafRef.current = null
      const sid = currentIDRef.current ?? ''
      const b = streamsRef.current.get(sid)
      setStreamText(b?.text ?? '')
      setStreamReason(b?.reason ?? '')
      setStreamDiffs(b?.diffs ?? [])
    })
  }, [])

  useEffect(() => {
    // P4：delta 带 sessionID。只累加到**所属会话**的缓冲；
    // 若该会话正是当前可见会话，才触发渲染（后台会话静默累积，切回时可见）。
    const appendDelta = (field: 'text' | 'reason', ev: any) => {
      const data = ev.data ?? {}
      const sid = String(data.sessionID ?? '') || currentIDRef.current || ''
      if (!sid) return
      const b = getBuf(sid)
      b[field] += String(data.delta ?? '')
      if (sid === currentIDRef.current) scheduleStreamRender()
    }
    const offDelta = Events.On('chat:delta', (ev: any) => appendDelta('text', ev))
    const offReason = Events.On('chat:reasoning', (ev: any) => appendDelta('reason', ev))
    const offDone = Events.On('chat:done', () => {
      // chat:done 只是单轮结束；权威空闲信号是 agent:settled（见下方 offSettled）。
    })
    const offErr = Events.On('chat:error', (ev: any) => {
      // 不再在此 commitStream()：由 send/handleRegenerate 的 finally 统一
      // commit + 落盘（旧实现事件回调与 catch 双重消费同一累加器，导致错误/停止路径丢内容）。
      const data = ev.data ?? {}
      const sid = typeof data === 'string' ? '' : String(data.sessionID ?? '')
      if (!sid || sid === currentIDRef.current) {
        setError(typeof data === 'string' ? data : String(data.message ?? '请求出错'))
      }
    })
    // 工具确认：**三态审批**（P3-1）——仅本次 / 总是允许 / 拒绝。
    // 多个确认请求按 FIFO 排队（同一轮工具并行时可能同时发起 N 个），
    // 逐个展示，避免 N 个原生弹窗同时冻结渲染进程（旧 window.confirm 只有两态，
    // 'always' 在此方案中不可达，且完全丢掉了持久化 allow 规则的能力）。
    // 注意：confirmQueueRef 在模块层声明（line 72），组件级 ref 保证 handleConfirmChoice
    // 读到同一份队列，effect 内部不要 shadow 声明。
    const offToolConfirm = Events.On(ToolConfirm, (ev) => {
      const req = ev.data ?? ({} as any)
      const id = String(req.id ?? '')
      const tool = String(req.tool ?? '')
      const detail = String(req.detail ?? '')
      const action = String(req.action ?? '')
      const resource = String(req.resource ?? '')
      const request: toolConfirmRequest = {
        id, tool, detail, action, resource,
        sessionID: String(req.sessionID ?? ''),
      }
      setToolActivity(`${tool} 需要确认`)
      confirmQueueRef.current.push(request)
      bumpQueues()
    })
    // ── A6：计划审阅（exit_plan_mode 工具）──
    // 模型提交计划 → 弹窗渲染 → 用户批准则退出计划模式。
    const offPlanReview = Events.On(PlanReview, (ev) => {
      const d = ev.data ?? ({} as any)
      const sid = String(d.sessionID ?? '')
      if (sid !== (currentIDRef.current ?? '')) return
      const req: PlanReviewRequestView = {
        id: String(d.id ?? ''),
        plan: String(d.plan ?? ''),
        heading: String(d.heading ?? '') || undefined,
        sessionID: sid || undefined,
      }
      planReviewRef.current = req
      setPlanReview(req)
    })
    // ── A1：模型提问（question 工具）──
    // 与 confirm 同节奏：FIFO、一次一个、只对当前可见会话弹。
    const offQuestionAsk = Events.On(QuestionAsk, (ev) => {
      const d = ev.data ?? ({} as any)
      const sid = String(d.sessionID ?? '')
      if (sid !== (currentIDRef.current ?? '')) return
      questionQueueRef.current.push({
        id: String(d.id ?? ''),
        sessionID: sid,
        question: String(d.question ?? ''),
        choices: Array.isArray(d.choices) ? d.choices.map(String) : [],
        timeout: Number(d.timeout ?? 0),
      })
      bumpQueues()
      setToolActivity('模型在等你回答')
    })
    // ── P0-3 工具生命周期（对齐 Pi 的 tool_execution_start/update/end）──
    const offToolStart = Events.On(ToolStart, (ev) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      const tool = String(d.tool ?? '工具')
      const detail = String(d.detail ?? '')
      setActiveTools((n) => n + 1)
      setToolActivity(detail ? `${tool} · ${detail}` : `${tool} 执行中…`)
    })
    // 增量输出：只保留尾部预览，避免长命令把状态栏撑爆
    const offToolUpdate = Events.On(ToolUpdate, (ev) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      const partial = String(d.partial ?? '').trim()
      if (!partial) return
      const tail = partial.length > 160 ? '…' + partial.slice(-160) : partial
      setToolActivity(`输出：${tail}`)
    })
    const offToolEnd = Events.On(ToolEnd, (ev) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      const dur = Number(d.durationMS ?? 0)
      const secs = dur >= 1000 ? `${(dur / 1000).toFixed(1)}s` : `${dur}ms`
      const label = d.rejected ? '已拒绝' : d.isError ? '失败' : '完成'
      setActiveTools((n) => Math.max(0, n - 1))
      setToolActivity(`${String(d.tool ?? '工具')} ${label} · ${secs}`)
      // A5：todo 工具一写完就刷新清单——不必等整轮结束
      // （模型常在一轮中途更新清单，等 settle 会让面板晚几十秒才出现）。
      if (String(d.tool ?? '') === 'todo') {
        const sid = String(d.sessionID ?? '') || currentIDRef.current || ''
        if (sid) void refreshTodosRef.current(sid)
      }
      // B2b：team_create 一执行就刷新团队面板（成员随后异步跑，state 由事件再刷）。
      if (String(d.tool ?? '').startsWith('team_')) {
        const sid = String(d.sessionID ?? '') || currentIDRef.current || ''
        if (sid) void refreshTeamsRef.current(sid)
      }
      // 短暂展示后清空（避免残留旧状态）
      window.setTimeout(() => setToolActivity(null), 1800)
    })
    // ── P1-4 工具改动 diff ──
    // 累积到所属会话的缓冲（随消息落盘）；仅当前会话触发实时预览。
    const offToolDiff = Events.On(ToolDiffEventName, (ev) => {
      const payload = ev.data ?? ({} as any)
      const d = payload.diff as ToolDiff | undefined
      if (!d) return
      const sid = String(payload.sessionID ?? '') || currentIDRef.current || ''
      if (!sid) return
      const b = getBuf(sid)
      b.diffs = [...b.diffs, d]
      if (sid === currentIDRef.current) setStreamDiffs(b.diffs)
    })
    // ── P0-4 每请求 usage ──
    // 记到所属会话缓冲（随消息落盘）；当前会话刷新底部状态栏的会话累计。
    const offChatUsage = Events.On(ChatUsageEventName, (ev) => {
      const payload = ev.data ?? ({} as any)
      const sid = String(payload.sessionID ?? '') || currentIDRef.current || ''
      if (!sid || !payload.usage) return
      const b = getBuf(sid)
      b.usage = payload.usage as UsageInfoModel
      if (sid === currentIDRef.current) {
        setLastUsage(b.usage)
      }
    })
    // ── P6 自动重试 ──
    // 退避期间界面「看起来卡住」是最难排查的状态，所以把重试计划显式显示出来。
    // 复用 toolActivity：重试只可能发生在**任何工具执行之前**（见 Go 侧
    // runTurnWithRetry 的约束），因此不会与工具状态互相覆盖。
    const offRetry = Events.On('chat:retry', (ev: any) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      const secs = Math.max(1, Math.round(Number(d.delayMs ?? 0) / 1000))
      setToolActivity(
        `🔁 请求失败，${secs}s 后重试（第 ${d.attempt ?? 1}/${d.maxAttempts ?? '?'} 次）：${String(d.reason ?? '').slice(0, 80)}`,
      )
    })
    // ── P0-3 压缩进度 ──
    // P4：按会话过滤。后台会话压缩不该抢占状态栏，也不该清掉当前会话
    // 正在显示的工具状态（旧实现无条件 setToolActivity(null)）。
    const offCompactionStart = Events.On(CompactionStart, (ev: any) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      setToolActivity('压缩上下文中…')
    })
    const offCompactionEnd = Events.On(CompactionEnd, (ev: any) => {
      const d = ev.data ?? ({} as any)
      if (String(d.sessionID ?? '') !== (currentIDRef.current ?? '')) return
      setToolActivity(null)
      // 压缩改变了上下文占用 → 刷新用量指示（loadContextStats 读当前会话）
      void loadContextStats()
    })
    // ── P0-3 权威空闲信号 ──
    // chat:running（审计 K2）：后端发起的轮次（goal 自动续跑）不经 sendPayload，
    // 前端 runningSet 不知道该会话在跑——composer 显示"可输入"（发送会被拒绝）、
    // 停止按钮消失。订阅后并入 runningSet，续跑轮在 UI 上与用户发送的轮次一致。
    const offRunning = Events.On(ChatRunning, (ev: any) => {
      const d = ev.data ?? ({} as any)
      const sid = String(d.sessionID ?? '')
      if (!sid) return
      updateRunning(sid, !!d.running)
    })
    // chat:done 只是「本轮 assistant 结束」，重试/溢出恢复/压缩重试仍可能继续；
    // agent:settled 表示「不会再有自动工作」，此时才真正解除该会话的生成中状态。
    // P4：按会话解除，不影响其它并行运行的会话。
    const offSettled = Events.On(AgentSettled, (ev) => {
      const d = ev.data ?? ({} as any)
      const sid = String(d.sessionID ?? '') || currentIDRef.current || ''
      if (sid) {
        updateRunning(sid, false)
      }
      // D1：settled 后刷新目标横条（driveGoalAfterSettled 已推进轮次/可能转 blocked）
      setGoalRefreshKey((n) => n + 1)
      // D7：settled 后刷新交付物（present 声明可能已更新）
      if (sid === (currentIDRef.current ?? '')) {
        SessionStore.GetDeliverables(sid)
          .then((items) => setDeliverables((items ?? []) as Deliverable[]))
          .catch(() => {})
      }
      // 审计 C2（2026-11-16）：回合结束时清掉该会话的孤儿模态队列项。
      // 运行中止/出错时后端已拒绝/清理等待通道（rejectPendingFor / ctx 取消
      // 的 defer 清理），前端队列若不清，ConfirmDialog/QuestionDialog/
      // 计划审阅会永久悬挂（settle 之后不会有人再回填同一请求）。
      // 必须在 drainQueue 之前清——下一轮不应带着上一轮的孤儿模态开始。
      confirmQueueRef.current = confirmQueueRef.current.filter((r) => r.sessionID !== sid)
      questionQueueRef.current = questionQueueRef.current.filter((r) => r.sessionID !== sid)
      bumpQueues()
      if (planReviewRef.current && planReviewRef.current.sessionID === sid) {
        planReviewRef.current = null
        setPlanReview(null)
      }
      setScopedReasoner(false)
      if (sid === (currentIDRef.current ?? '')) {
        setActiveTools(0)
        if (d.aborted) setToolActivity(null)
        void loadContextStats()
        // A5：本轮可能写过待办清单（todo 工具），结束后刷新。
        // 放在这里而非工具事件里：工具调用与落盘之间还有投影/压缩等步骤，
        // 以「本轮结束」为刷新点最稳（且清单是低频变更）。
        void refreshTodosRef.current(sid)
      }
      // P6 steering / followUp：
      //   · 正常结束 → 排队的消息自动作为新一轮发出
      //   · 被中止 → 按 Pi 语义把排队消息**退回编辑器**（不自动发送，让用户改）
      //
      // **必须先落盘再排空**：sendPayload 会重置该会话的流缓冲，
      // 若上一轮的 `finally → finalizeStream` 还没 commit，缓冲会被抹掉，
      // 整轮助手回复丢失（实机踩到：队列消息的时间戳早于本轮结束、回复不见）。
      if (d.aborted) {
        requeueToEditorRef.current(sid)
      } else {
        void finalizeStreamRef.current(sid).finally(() => drainQueueRef.current(sid))
      }
    })
    // B2a：后台子代理结束 → 父会话提示（只提示当前可见的父会话，避免后台噪音）。
    const offSubagentSettled = Events.On(SubagentSettled, (ev: any) => {
      const d = ev.data ?? ({} as any)
      const parent = String(d.parentSessionID ?? '')
      if (parent !== (currentIDRef.current ?? '')) return
      const child = String(d.childSessionID ?? '')
      const state = String(d.state ?? '')
      if (state === 'done') {
        setError(`后台子代理已完成（${child.slice(0, 8)}）· 可用 agent_result 查看结果`)
      } else if (state === 'failed') {
        setError(`后台子代理失败（${child.slice(0, 8)}）：${String(d.error ?? '')}`)
      } else if (state === 'cancelled') {
        setError(`后台子代理已取消（${child.slice(0, 8)}）`)
      }
    })
    // B2b：团队结束 → 父会话提示 + 刷新团队面板（只提示当前可见的父会话）。
    const offTeamSettled = Events.On(TeamSettled, (ev: any) => {
      const d = ev.data ?? ({} as any)
      const parent = String(d.parentSessionID ?? '')
      if (parent !== (currentIDRef.current ?? '')) return
      const team = String(d.teamID ?? '')
      const state = String(d.state ?? '')
      const total = Number(d.memberCount ?? 0)
      const failed = Number(d.failedCount ?? 0)
      if (state === 'done') {
        setError(`Agent 团队已完成（${team.slice(0, 8)}，${total} 个成员）· 可用 team_results 查看汇总`)
      } else if (state === 'partial') {
        setError(`Agent 团队部分完成（${team.slice(0, 8)}，${total} 个成员 / ${failed} 个失败）`)
      } else if (state === 'cancelled') {
        setError(`Agent 团队已取消（${team.slice(0, 8)}）`)
      }
      void refreshTeamsRef.current(parent)
    })
    return () => {
      if (streamRafRef.current !== null) cancelAnimationFrame(streamRafRef.current)
      offDelta(); offReason(); offDone(); offErr(); offToolConfirm()
      offToolStart(); offToolUpdate(); offToolEnd(); offToolDiff(); offChatUsage()
      offCompactionStart(); offCompactionEnd(); offSettled(); offRetry(); offQuestionAsk(); offPlanReview()
      offSubagentSettled(); offTeamSettled(); offRunning()
    }
  }, [scheduleStreamRender, loadContextStats, getBuf])

  // 搜索词变化：仅此时重置页码 + 启动防抖（修复 README:169 已知 bug：
  // 旧 effect 依赖 searchPage，点「下一页」立刻被 setSearchPage(0) 打回第一页）。
  useEffect(() => {
    requestSeqRef.current += 1
    const seq = requestSeqRef.current
    searchPageRef.current = 0
    setSearchPage(0)
    if (searchDebounceRef.current) clearTimeout(searchDebounceRef.current)
    if (searchTerm.trim()) {
      searchDebounceRef.current = setTimeout(() => {
        void searchMessages(searchTerm, 0, seq)
      }, 300)
    } else {
      setSearchResults([])
      setSearchTotal(0)
    }
    return () => {
      if (searchDebounceRef.current) clearTimeout(searchDebounceRef.current)
    }
  }, [searchTerm, searchMessages])

  // 翻页：独立触发搜索，不经过「搜索词 effect」，因此不会被重置页码。
  useEffect(() => {
    searchPageRef.current = searchPage
    if (!searchTerm.trim()) return
    requestSeqRef.current += 1
    const seq = requestSeqRef.current
    const timer = setTimeout(() => { void searchMessages(searchTerm, searchPage, seq) }, 120)
    return () => clearTimeout(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [searchPage])

  // 单一 commit 入口：把**指定会话**累积的流式文本并入 messages 并清空该缓冲。
  // 幂等（buf.committed）保证 chat:done / error / stop / Promise 竞态下不会重复追加或漏追加。
  const commitStream = useCallback((sessionID: string): { content: string; reasoning: string } | null => {
    const buf = streamsRef.current.get(sessionID)
    if (!buf || buf.committed) return null
    buf.committed = true
    const content = buf.text
    const reasoning = buf.reason
    // 取消待执行的 rAF，避免最后一次 delta 与 commit 竞争。
    if (streamRafRef.current !== null) {
      cancelAnimationFrame(streamRafRef.current)
      streamRafRef.current = null
    }
    buf.text = ''
    buf.reason = ''
    // 只有当前可见会话才清空可见的流式状态
    if (sessionID === (currentIDRef.current ?? '')) {
      setStreamText('')
      setStreamReason('')
      setStreamDiffs([])
    }
    if (content || reasoning) {
      // 只把消息并入**当前可见**的列表；后台会话的回复由落盘 + 重载呈现，
      // 否则会把 A 的回复插进正在显示的 B 的历史。
      if (sessionID === (currentIDRef.current ?? '')) {
        setMessages((ms) => [...ms, { id: genId(), role: 'assistant', content, reasoning: reasoning || undefined }])
      }
      return { content, reasoning }
    }
    return null
  }, [])

  // 统一落盘：无论成功、错误、取消、停止，都只在这里持久化一次助手回复。
  const finalizeStream = useCallback(async (sessionID: string) => {
    // 审计 F2（2026-11-16）：清缓冲必须与「本次调用执行了 commit」捆绑。
    // 双 finalize 并发时（settled 触发 #1、sendPayload finally 触发 #2），
    // #2 的 committed 为 null——修复前它仍无条件清空 buf.diffs/usage，
    // 若此时 drainQueue 已开出下一轮，早段入缓冲的 diff/usage 会被擦掉
    // （diff 注解永久丢失）。以 buf.committed 的**前值**判定本调用方是否
    // 执行了 commit：#1 清、#2 不清。
    const buf0 = streamsRef.current.get(sessionID)
    const wasUncommitted = buf0 ? !buf0.committed : false
    const committed = commitStream(sessionID)
    // diff 必须与消息一起落盘（P1-4），否则重启后改动无法评审。
    const buf = streamsRef.current.get(sessionID)
    const diffs = buf?.diffs ?? []
    // P0-4：usage 以**同步绑定**为准（后端在每轮结束时已缓存）。
    // chat:usage 事件是异步派发，可能晚于本函数执行；仅靠 buf.usage 会丢数据。
    let usage: UsageInfoModel | null = buf?.usage ?? null
    try {
      const synced = await ChatService.GetLastUsage(sessionID)
      if (synced) usage = synced as UsageInfoModel
    } catch {
      /* 同步读取失败时退回事件缓冲值，不影响消息落盘 */
    }
    // 网关可能回全零占位 usage（实测 miaoshou/LongCat-2.5）：不落库、不进历史，
    // 避免「0 in · 0 out」和会话累计里出现无意义的零值记录。
    if (usage && usage.totalTokens === 0 && usage.promptTokens === 0 && usage.completionTokens === 0) {
      usage = null
    }
    if (buf && wasUncommitted) {
      buf.diffs = []
      buf.usage = null
    }
    if (sessionID === (currentIDRef.current ?? '') && wasUncommitted) {
      setStreamDiffs([])
      setLastUsage(null)
    }
    if (!committed) return
    try {
      if (diffs.length > 0 || usage) {
        await SessionStore.AppendMessageFull(sessionID, 'assistant', committed.content, committed.reasoning, [], diffs.length > 0 ? diffs as any : null, usage as any, false)
        // 本地状态同步带上 diff/usage，避免要重载会话才看得到
        if (sessionID === (currentIDRef.current ?? '')) {
          setMessages((ms) => {
            const idx = ms.length - 1
            if (idx < 0 || ms[idx].role !== 'assistant') return ms
            const copy = ms.slice()
            copy[idx] = { ...copy[idx], diffs: diffs.length > 0 ? diffs : copy[idx].diffs, usage: usage ?? copy[idx].usage }
            return copy
          })
        }
      } else {
        await SessionStore.AppendMessage(sessionID, 'assistant', committed.content, committed.reasoning, false)
      }
    } catch (e) {
      console.error('持久化助手回复失败', e)
      if (sessionID === (currentIDRef.current ?? '')) {
        setError(`回复未能保存：${String((e as any)?.message ?? e)}`)
      }
    }
  }, [commitStream])

  // 停止当前会话的生成（P4：按会话精确取消，不影响其它并行运行的会话）。
  // 已生成内容由 send/handleRegenerate 的 finally → finalizeStream 落盘。
  const stopChat = useCallback(async () => {
    const sid = currentIDRef.current ?? ''
    try {
      await ChatService.StopChat(sid)
    } catch (e) {
      console.error(e)
      setError(`停止生成失败：${String((e as any)?.message ?? e)}`)
    }
  }, [])

  // 调用流式对话：若勾选"本次 R1"，经隔离上下文 + 右偏拦截器临时覆盖模型，
  // 否则使用共享设置（对应论文 §3.2 Σinter/Σiso）。
  //
  // sessionID 显式传入：排队消息属于**发起它的会话**，切会话后仍要发回那里。
  // 用 currentID 会让后台会话的回复写进用户此刻正在看的会话（实机踩到）。
  const callStreamChat = useCallback(async (sessionID: string, history: UIMessage[]) => {
    const msgs = history.map((m) => new ChatMessageModel({
      role: m.role,
      content: m.content,
      attachments: (m.attachments ?? []).map((a) => new MessageAttachment({ type: a.type, name: a.name, mime: a.mime, data: a.data })),
    }))
    // 当前工作区绑定目录 → 工具调用工作根（工具可在工作区访问本地文件系统）。
    const wsPath = workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''
    // 传 sessionID：后端据此从会话存储构建上下文（应用 context_edit + compaction，
    // P0-1/P0-2），长会话才能持续工作；空会话时退回前端传的 messages。
    const sid = sessionID ?? ''
    if (scopedReasoner) {
      if (hubAvailable && settings.useGateway) {
        // 网关模式："本次 R1"映射为 reasoning_effort（网关负责把档位落到模型）
        await ChatService.StreamChatScoped(sid, msgs, new ChatOverrideModel({ model: settings.model, reasoningEffort: 'high' }), wsPath)
      } else {
        // 直连模式：切换为深度思考模型
        await ChatService.StreamChatScoped(sid, msgs, new ChatOverrideModel({ model: 'deepseek-reasoner' }), wsPath)
      }
    } else {
      await ChatService.StreamChat(sid, msgs, wsPath)
    }
  }, [scopedReasoner, hubAvailable, settings, workspaces])

  // ── 附件选择：图片 → data URI；文本文件 → 内联；其它 → 拒绝 ──
  const handleAttachFiles = useCallback(async (files: FileList | null) => {
    if (!files || files.length === 0) return
    const accepted: MessageAttachment[] = []
    for (const f of Array.from(files)) {
      const mime = (f.type || '').toLowerCase()
      // A2：路由判断集中在 attachments.ts（可单测）；此处只负责 I/O
      const decision = classifyAttachment({ name: f.name, mime, size: f.size })
      if (decision.rejected) { window.alert(decision.rejected); continue }
      // PDF → 交给 Go 提取文本（纯 Go 解析，无 CGO），提取结果按文本附件内联
      if (decision.kind === 'pdf') {
        try {
          const dataUri = await new Promise<string>((resolve, reject) => {
            const r = new FileReader()
            r.onload = () => resolve(String(r.result))
            r.onerror = () => reject(r.error)
            r.readAsDataURL(f)
          })
          const text = await ChatService.ExtractPdfText(dataUri, f.name)
          accepted.push(new MessageAttachment({ type: 'file', name: f.name, mime: 'application/pdf', data: text }))
        } catch (e) {
          // fail informative：明确告知提取失败原因（加密/扫描件/损坏），不静默丢弃
          window.alert(`PDF 文本提取失败：${f.name}\n${String((e as any)?.message ?? e)}`)
        }
        continue
      }
      if (decision.kind === 'image') {
        // A2：超限图片先降采样（浏览器 canvas），再转 data URI
        const dataUri = await maybeScaleImage(f)
        accepted.push(new MessageAttachment({ type: 'image', name: f.name, mime, data: dataUri }))
      } else if (decision.kind === 'text') {
        const text = await f.text()
        accepted.push(new MessageAttachment({ type: 'file', name: f.name, mime, data: text }))
      } else {
        window.alert(`暂不支持的附件类型（仅图片/PDF/文本文件）：${f.name}`)
      }
    }
    if (accepted.length > 0) {
      setPendingAttachments((prev) => [...prev, ...accepted])
    }
  }, [])

  const removeAttachment = useCallback((idx: number) => {
    setPendingAttachments((prev) => prev.filter((_, i) => i !== idx))
  }, [])

  // 长边上限（与 attachments.ts 的 ATTACH_LIMITS.imageScaleEdge 保持一致）
  const ATTACH_EDGE = 2048
  // A2：图片降采样。仅在「体积超限 或 长边超限」时触发；
  // 原图足够小则直接走 FileReader（避免无谓的重编码损失）。
  // 用 canvas 缩放后按 JPEG 输出（质量 0.85）；带透明通道的图回退 PNG。
  const maybeScaleImage = useCallback(async (f: File): Promise<string> => {
    const dataUri = await new Promise<string>((resolve, reject) => {
      const r = new FileReader()
      r.onload = () => resolve(String(r.result))
      r.onerror = () => reject(r.error)
      r.readAsDataURL(f)
    })
    if (!shouldScaleImage(f.size, 0)) {
      // 体积小但可能分辨率极高（如 6000x4000 的手机照）——仍需读尺寸
      try {
        const dim = await readImageDimensions(dataUri)
        if (!shouldScaleImage(f.size, Math.max(dim.w, dim.h))) return dataUri
      } catch {
        return dataUri // 读尺寸失败就按原图走（后面还有 8MB 上限兜底）
      }
    }
    try {
      const img = await loadImage(dataUri)
      const scale = Math.min(1, ATTACH_EDGE / Math.max(img.width, img.height))
      const w = Math.max(1, Math.round(img.width * scale))
      const h = Math.max(1, Math.round(img.height * scale))
      const canvas = document.createElement('canvas')
      canvas.width = w
      canvas.height = h
      const ctx = canvas.getContext('2d')
      if (!ctx) return dataUri
      ctx.drawImage(img, 0, 0, w, h)
      // 透明通道检测：有 alpha 的图用 PNG，否则 JPEG（体积更小）
      const hasAlpha = imageHasAlpha(ctx, w, h)
      const mime = hasAlpha ? 'image/png' : 'image/jpeg'
      const out = canvas.toDataURL(mime, hasAlpha ? undefined : 0.85)
      // 缩放后反而更大（极小图被放大重编码）→ 用原图
      return out.length < dataUri.length ? out : dataUri
    } catch {
      return dataUri // 任何异常都退回原图（degrade-not-block）
    }
  }, [])

  // Prompt 模板（P3-3）：发现 + 展开。
  const [promptTemplates, setPromptTemplates] = useState<{ name: string; description: string }[]>([])
  // 技能（agentskills.io / Pi）：启动只把 name+description 注入 system prompt，
  // /skill:<name> 才拉正文。这里仅用于斜杠命令提示。
  const [skills, setSkills] = useState<{ name: string; description: string }[]>([])
  useEffect(() => {
    const wsDir = workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''
    if (!wsDir) {
      setPromptTemplates([])
      setSkills([])
      return
    }
    ChatService.ListPromptTemplates(wsDir)
      .then((t) => setPromptTemplates((t ?? []).map((x: any) => ({ name: x.name, description: x.description ?? '' }))))
      .catch(() => setPromptTemplates([]))
    // 技能列表（P6）：项目级需已信任，后端已按同一信任策略过滤。
    // trustStatus 必须在依赖里——「信任此目录」的决策会改变 discoverSkills 的结果，
    // 否则用户点完信任后项目技能仍然不可见（列表是信任前的快照）。
    ChatService.ListSkills(wsDir)
      .then((s) => setSkills((s ?? []).map((x: any) => ({ name: x.name, description: x.description ?? '' }))))
      .catch(() => setSkills([]))
  }, [workspaces, currentWorkspaceID, trustStatus])

  // 斜杠命令（P2-2 / P3-3）：/undo /redo 直接触发；/name 展开为 Prompt 模板。
  // /skill:<name>（P6）展开技能正文。
  const runSlashCommand = useCallback((text: string): boolean => {
    const trimmed = text.trim()
    const cmd = trimmed.toLowerCase()
    // /skill:name args → 展开技能正文（agentskills.io / Pi 语义）
    if (trimmed.startsWith('/skill:') && skills.length > 0) {
      const rest = trimmed.slice('/skill:'.length)
      const spaceIdx = rest.indexOf(' ')
      const name = spaceIdx < 0 ? rest : rest.slice(0, spaceIdx)
      const args = spaceIdx < 0 ? '' : rest.slice(spaceIdx + 1)
      const sk = skills.find((s) => s.name.toLowerCase() === name.toLowerCase())
      if (sk) {
        const wsDir = workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''
        ChatService.ExpandSkill(wsDir, sk.name, args)
          .then((body) => setInput(body))
          .catch((e: any) => setError(`技能展开失败：${String(e?.message ?? e)}`))
        return true
      }
    }
    if (cmd === '/undo') {
      // 回滚到「最后一条 assistant 之前」
      let idx = -1
      for (let i = messages.length - 1; i >= 0; i--) {
        if (messages[i].role === 'assistant') { idx = i; break }
      }
      if (idx < 0) {
        setError('没有可撤销的助手回复')
      } else {
        void handleUndo(idx)
      }
      return true
    }
    if (cmd === '/redo') {
      void handleRedo()
      return true
    }
    // A6：计划模式开关（对齐 DSH 的 /plan [off]）
    if (cmd === '/plan' || cmd === '/plan off' || cmd === '/plan on') {
      const off = cmd === '/plan off'
      const sid = currentIDRef.current
      if (!sid) {
        setError('请先选择一个会话再切换计划模式')
        return true
      }
      SessionStore.SetPlanMode(sid, !off)
        .then(() => {
          setPlanModeOn(!off)
          setToolActivity(null)
        })
        .catch((e: any) => setError(`切换计划模式失败：${String(e?.message ?? e)}`))
      return true
    }
    // /<模板名> [参数...] → 展开为用户消息（P3-3）
    if (cmd.startsWith('/') && promptTemplates.length > 0) {
      const spaceIdx = trimmed.indexOf(' ')
      const name = spaceIdx < 0 ? trimmed.slice(1) : trimmed.slice(1, spaceIdx)
      const args = spaceIdx < 0 ? '' : trimmed.slice(spaceIdx + 1)
      const tpl = promptTemplates.find((t) => t.name.toLowerCase() === name.toLowerCase())
      if (tpl) {
        const wsDir = workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''
        ChatService.ExpandPromptTemplate(wsDir, tpl.name, args)
          .then((expanded) => {
            // 展开结果作为新的输入内容放回 composer（用户可再编辑后回车发送）
            setInput(expanded)
          })
          .catch((e: any) => setError(`模板展开失败：${String(e?.message ?? e)}`))
        return true
      }
      // 不是已知模板 → 不是命令，放行为普通消息（可能就是要发 "/x" 文本）
    }
    return false
  }, [messages, handleUndo, handleRedo, promptTemplates, skills, workspaces, currentWorkspaceID])

  // 实际发送（P6：与「读 input / 判 streaming」解耦，供排队消息复用）。
  // sessionID 显式传入：排队消息属于**发起它的会话**，切会话后仍要发回那里。
  const sendPayload = useCallback(async (sessionID: string, text: string, attachments: MessageAttachment[]) => {
    if (!sessionID) return
    // 审计 A9（2026-11-13）：乐观插入只对**当前可见会话**执行。
    // 后台会话 settle 触发排空时（offSettled → drainQueue(sid)），这里的
    // messages 是**可见会话 B** 的列表——把 A 的排队用户消息插进 B 的列表
    // = 幻影消息（刷新即消失），且此后 B 内按 index 的删除/编辑/重新生成
    // 全部错位破坏 store。后台发送不碰可见列表：后端按 sessionID 从存储
    // 构建上下文（见 callStreamChat 注释），切回 A 时 GetMessages 自会带上。
    const isCurrent = sessionID === (currentIDRef.current ?? '')
    const history: UIMessage[] = isCurrent
      ? [...messages, { id: genId(), role: 'user', content: text, attachments }]
      : [{ id: genId(), role: 'user', content: text, attachments }]
    if (isCurrent) setMessages(history)
    setError('')
    // P4：重置并登记**本会话**的流缓冲（其它会话的缓冲互不影响）
    {
      const b = getBuf(sessionID)
      b.text = ''
      b.reason = ''
      b.diffs = []
      b.committed = false
      b.usage = null
    }
    setStreamDiffs([])
    setLastUsage(null)
    updateRunning(sessionID, true)

    // 持久化用户消息（首条消息自动命名会话——后端仅在标题仍为默认值时改名，
    // 因此后台会话传 true 不会覆盖既有标题）；带附件走多模态版本
    try {
      if (attachments.length > 0) {
        await SessionStore.AppendMessageWithAttachments(sessionID, 'user', text, '', attachments, history.length === 1)
      } else {
        await SessionStore.AppendMessage(sessionID, 'user', text, '', history.length === 1)
      }
      await loadSessions()
    } catch (e) {
      console.error(e)
      setError(`用户消息未能保存：${String((e as any)?.message ?? e)}`)
    }

    try {
      await callStreamChat(sessionID, history)
    } catch (e: any) {
      setError(String(e?.message ?? e ?? '发送失败'))
    } finally {
      // 单一出口：成功/错误/取消/停止都保留已生成内容并落盘。
      await finalizeStream(sessionID)
      updateRunning(sessionID, false)
      setScopedReasoner(false) // 「本次 R1」仅本次生效（README 承诺）
      await loadSessions()
    }
  }, [messages, currentID, finalizeStream, loadSessions, callStreamChat])

  // 队列排空：本轮结束后自动把第一条排队消息作为新一轮发出。
  // 用 runningRef（同步）而非 runningSet（渲染期快照）——offSettled 里
  // 先 updateRunning(sid,false) 再同步调用本函数，快照会误判成「还在跑」。
  const drainQueue = useCallback(async (sid: string) => {
    if (!sid) return
    const q = queuedRef.current.get(sid)
    if (!q || q.length === 0) return
    if (runningRef.current.has(sid)) return // 仍有 run 在跑，稍后再试
    const next = q.shift()!
    queuedRef.current.set(sid, q)
    setQueuedCounts((prev) => ({ ...prev, [sid]: q.length }))
    setQueueNotices((prev) => ({ ...prev, [sid]: null }))
    await sendPayload(sid, next.text, next.attachments ?? [])
  }, [sendPayload])
  // 事件回调里调最新实现（effect 依赖为空，闭包会过期）。
  const drainQueueRef = useRef(drainQueue)
  drainQueueRef.current = drainQueue
  const finalizeStreamRef = useRef(finalizeStream)
  finalizeStreamRef.current = finalizeStream

  // 把排队消息退回编辑器（Pi 语义：abort 不吞掉用户已写的内容）。
  // 只处理**当前可见会话**的队列：别的会话的排队消息原地保留，
  // 用户切回去时仍能看到（编辑器只能显示一个会话的内容）。
  const requeueToEditor = useCallback((sid: string) => {
    if (sid !== (currentIDRef.current ?? '')) return
    const q = queuedRef.current.get(sid)
    if (!q || q.length === 0) return
    const first = q[0]
    queuedRef.current.set(sid, q.slice(1))
    setQueuedCounts((prev) => ({ ...prev, [sid]: q.length - 1 }))
    setInput(first.text)
    setPendingAttachments(first.attachments ?? [])
    setQueueNotices((prev) => ({ ...prev, [sid]: null }))
  }, [])
  const requeueToEditorRef = useRef(requeueToEditor)
  requeueToEditorRef.current = requeueToEditor

  // 撤回一条排队消息（按 id）：排错了不必等它发出去。
  // 队头撤回时文本回编辑器（与 abort 同语义），其余直接丢弃。
  const unqueueMessage = useCallback((sid: string, msgId: string) => {
    const q = queuedRef.current.get(sid)
    if (!q) return
    const idx = q.findIndex((x) => x.id === msgId)
    if (idx < 0) return
    const [removed] = q.splice(idx, 1)
    queuedRef.current.set(sid, q)
    setQueuedCounts((prev) => ({ ...prev, [sid]: q.length }))
    if (q.length === 0) setQueueNotices((prev) => ({ ...prev, [sid]: null }))
    if (idx === 0 && sid === (currentIDRef.current ?? '')) {
      setInput(removed.text)
      setPendingAttachments(removed.attachments ?? [])
    }
  }, [])
  const unqueueMessageRef = useRef(unqueueMessage)
  unqueueMessageRef.current = unqueueMessage

  const send = useCallback(async () => {
    const text = input.trim()
    const attachments = pendingAttachments
    if ((!text && attachments.length === 0) || !currentID) return
    // 斜杠命令优先（不产生消息、不调用模型）——流式中同样可用
    if (attachments.length === 0 && runSlashCommand(text)) {
      setInput('')
      return
    }
    // P6：流式中发送 → 排队（steering / followUp），本轮结束后自动发出。
    // 排队归属**当前会话**：切走后再排空也不能把消息发到别的会话里。
    // 审计 F5（2026-11-17）：判定用 runningRef（同步可变 ref）而非渲染期
    // 快照 streaming——settled→排空队列→重渲染之间的一帧内按 Enter 时，
    // streaming 仍为 true，消息入队但本轮已排空 → 滞留到下一轮结束才发出
    //（drainQueue 侧早已用 runningRef 修过同款问题，send 侧漏修）。
    if (runningRef.current.has(currentID)) {
      const q = [...(queuedRef.current.get(currentID) ?? []), { id: genId(), text, attachments }]
      queuedRef.current.set(currentID, q)
      setQueuedCounts((prev) => ({ ...prev, [currentID]: q.length }))
      setInput('')
      setPendingAttachments([])
      setQueueNotices((prev) => ({ ...prev, [currentID]: `已排队：本轮结束后自动发送（队列 ${q.length}）` }))
      return
    }
    setInput('')
    setPendingAttachments([])
    await sendPayload(currentID, text, attachments)
  }, [input, pendingAttachments, currentID, sendPayload, runSlashCommand])

  const newChat = useCallback(async () => {
    // P4：当前会话正在流式生成时**允许**新建会话——两者并行（后端 RunRegistry
    // 按会话隔离，前端 streamsRef 按会话缓冲）。旧实现这里的 `if (streaming) return`
    // 用了按会话派生的 streaming，把「A 运行时开 B」这条 P4 核心能力堵死了。
    if (!currentWorkspaceID) return
    try {
      const id = await SessionStore.CreateSessionInWorkspace(currentWorkspaceID)
      await loadSessions()
      await openSession(id)
    } catch (e) {
      setError(`新建会话失败：${String((e as any)?.message ?? e)}`)
    }
  }, [loadSessions, openSession, currentWorkspaceID])

  const selectSession = useCallback(async (id: string) => {
    // P4：流式中可以切到任意会话（包括切到另一个正在生成的会话）——openSession
    // 会恢复该会话自己的流式缓冲，后台会话的回复由 finalizeStream 落盘呈现。
    if (id === currentID) return
    await openSession(id)
  }, [currentID, openSession])

  const deleteSession = useCallback(async (id: string) => {
    // P4：只禁止删除**正在生成的当前会话**（删它会打断本轮 run）；删除其它
    // 会话与本会话的流式无关，允许并行操作。
    if (id === currentID && streaming) return
    // 审计 F7（2026-11-17）：后台会话正在生成时，删除会让 run 继续跑，
    // settle 时 AppendMessageFull 落库报错（错误条 + delta 写进孤儿缓冲）。
    // 先确认——避免「看着列表点了删、后台还烧着 token」的意外。
    if (runningRef.current.has(id)) {
      if (!window.confirm('该会话正在后台生成，删除后其运行将继续直到本轮结束且结果无法落库。确定删除？')) {
        return
      }
    }
    // 审计 C4（2026-11-16）：删除会话前回收绑定的 worktree——修复前
    // worktree 目录 + 独占分支随会话删除永久残留（无任何自动回收路径）。
    // 有未提交改动时**不自动移除**（不 --force）：agent 的产出不能被会话
    // 删除静默吞掉，由用户经工作树面板手工合并或移除。
    try {
      const changes = await ChatService.WorktreeChanges(id) as any
      if (changes?.path) {
        if (changes.dirty) {
          setError('会话已删除；其 worktree 有未提交改动被保留，可在工作树面板处置')
        } else {
          await ChatService.RemoveWorktree(id)
        }
      }
    } catch (e) { console.error('worktree cleanup', e) }
    try {
      await SessionStore.DeleteSession(id)
      // H2：清理该会话的全部进程内存态（goal-armed/观察窗口/重复调用窗口），
      // 防止删除后残留、也防止新会话复用 id 继承旧状态。
      try { await ChatService.CleanupSession(id) } catch (e) { console.error('runtime cleanup', e) }
      await loadSessions()
    } catch (e) { console.error(e) }
    // 审计 F4（2026-11-17）：删除已确认后，立刻从运行表与流缓冲里摘除该会话——
    // 侧栏「生成中」徽标立即消失（而不是等到本轮 settle 才自愈）；
    // streamsRef/queuedRef 的孤儿条目同步清理，settle 事件到达时按 sid
    // 找不到缓冲自然成为 no-op。
    if (runningRef.current.has(id)) {
      updateRunning(id, false)
    }
    streamsRef.current.delete(id)
    queuedRef.current.delete(id)
    setQueuedCounts((prev) => {
      const next = { ...prev }
      delete next[id]
      return next
    })
    setQueueNotices((prev) => {
      const next = { ...prev }
      delete next[id]
      return next
    })
    if (id === currentID) {
      const list = await SessionStore.ListSessionsByWorkspace(currentWorkspaceID ?? 'ws-default', showArchived) as any[]
      if (list.length > 0) openSession(list[0].id)
      else {
        const nid = await SessionStore.CreateSessionInWorkspace(currentWorkspaceID ?? 'ws-default')
        await loadSessions()
        setCurrentID(nid)
        setMessages([])
      }
    }
  }, [streaming, currentID, loadSessions, openSession, currentWorkspaceID, showArchived])

  // ── 工作区级操作（切换 / 新建 / 重命名 / 删除）──
  const switchWorkspace = useCallback(async (wsID: string) => {
    // 同步更新 ref（loadSessions 读 ref，避免陈旧闭包加载旧工作区）。
    currentWSRef.current = wsID
    showArchivedRef.current = false
    setCurrentWorkspaceID(wsID)
    setShowArchived(false)
    setCurrentID(null)
    setMessages([])
    setSearchTerm('') // 清空搜索，避免旧词过滤掉新区会话
    try {
      // 打开该工作区最近会话（用 wsID 参数，非 state，保证拿到新工作区）
      const list = await SessionStore.ListSessionsByWorkspace(wsID, false) as any[]
      if (list.length > 0) {
        await openSession(list[0].id)
      } else {
        const nid = await SessionStore.CreateSessionInWorkspace(wsID)
        setCurrentID(nid)
        setMessages([])
      }
      // 列表刷新（ref 已是新工作区；若刚新建会话，此调用会把它纳入列表）
      await loadSessions()
    } catch (e) {
      setError(`切换工作区失败：${String((e as any)?.message ?? e)}`)
    }
  }, [openSession, loadSessions])

  const createWorkspace = useCallback(async () => {
    const name = window.prompt('新建工作区名称：', '新工作区')
    if (!name || !name.trim()) return
    // 绑定磁盘目录：优先原生文件夹选择器（修复"选择本地文件夹无效"）；
    // 取消选择 → 留空（不绑定）；选择器不可用（无头/异常）→ 回退手动输入。
    let path = ''
    try {
      const picked = await Dialogs.OpenFile({
        CanChooseDirectories: true,
        CanChooseFiles: false,
        AllowsMultipleSelection: false,
        Title: '选择工作区目录（取消则留空）',
        ButtonText: '选择此文件夹',
      })
      if (picked && typeof picked === 'string') path = picked
    } catch (e) {
      console.error('选择文件夹失败，回退手动输入', e)
      path = window.prompt('无法打开文件夹选择器，手动输入目录路径（可留空）：', '') ?? ''
    }
    try {
      await SessionStore.CreateWorkspace(name.trim(), path.trim())
      await loadWorkspaces()
    } catch (e) { console.error(e) }
  }, [loadWorkspaces])

  const renameWorkspace = useCallback(async () => {
    if (!currentWorkspaceID) return
    const ws = workspaces.find((w) => w.id === currentWorkspaceID)
    if (!ws) return
    const name = window.prompt('重命名工作区：', ws.name)
    if (!name || !name.trim()) return
    try {
      await SessionStore.RenameWorkspace(currentWorkspaceID, name.trim())
      await loadWorkspaces()
    } catch (e) { console.error(e) }
  }, [currentWorkspaceID, workspaces, loadWorkspaces])

  const deleteWorkspace = useCallback(async () => {
    if (!currentWorkspaceID) return
    const ws = workspaces.find((w) => w.id === currentWorkspaceID)
    if (!ws) return
    if (!window.confirm(`删除工作区"${ws.name}"及其所有会话？此操作不可撤销。`)) return
    try {
      await SessionStore.DeleteWorkspace(currentWorkspaceID)
      // 删除当前工作区后必须切到另一个有效区，并打开其最近会话；
      // 旧实现保留失效 id，UI 卡在空列表。
      const remaining = await SessionStore.ListWorkspaces() as WorkspaceModel[]
      if (remaining.length > 0) {
        const next = remaining[0].id
        currentWSRef.current = next
        showArchivedRef.current = false
        setCurrentWorkspaceID(next)
        setShowArchived(false)
        const list = await SessionStore.ListSessionsByWorkspace(next, false) as any[]
        if (list.length > 0) {
          await openSession(list[0].id)
        } else {
          const nid = await SessionStore.CreateSessionInWorkspace(next)
          setCurrentID(nid)
          setMessages([])
        }
      }
      await loadWorkspaces()
      await loadSessions()
    } catch (e) {
      console.error(e)
      window.alert(String((e as any)?.message ?? e))
    }
  }, [currentWorkspaceID, workspaces, loadWorkspaces, loadSessions, openSession])

  // ── 会话级操作（重命名 / 置顶 / 归档）──
  const startEdit = useCallback((s: UISession) => {
    setEditingId(s.id)
    setEditText(s.title)
  }, [])

  const commitEdit = useCallback(async () => {
    if (!editingId) return
    const title = editText.trim() || '未命名对话'
    setSessions((ss) => ss.map((x) => (x.id === editingId ? { ...x, title } : x)))
    setEditingId(null)
    try { await SessionStore.RenameSession(editingId, title) } catch (e) { console.error(e) }
  }, [editingId, editText])

  const handleSetPinned = useCallback(async (id: string, pinned: boolean) => {
    setSessions((ss) => ss.map((x) => (x.id === id ? { ...x, pinned } : x)))
    try { await SessionStore.SetPinned(id, pinned) } catch (e) { console.error(e) }
    await loadSessions() // 重新排序（置顶项回到顶部）
  }, [loadSessions])

  const handleArchiveSession = useCallback(async (id: string, archived: boolean) => {
    try {
      await SessionStore.ArchiveSession(id, archived)
      await loadSessions()
    } catch (e) { console.error(e) }
  }, [loadSessions])

  // ── 消息级操作 ──
  const handleCopy = useCallback(async (content: string) => {
    try {
      await navigator.clipboard.writeText(content)
    } catch {
      // 部分环境（非 HTTPS / 窗口未聚焦）剪贴板 API 不可用，降级到临时 textarea
      const ta = document.createElement('textarea')
      ta.value = content
      ta.style.position = 'fixed'
      ta.style.opacity = '0'
      document.body.appendChild(ta)
      ta.select()
      try { document.execCommand('copy') } catch { /* 忽略 */ }
      document.body.removeChild(ta)
    }
  }, [])

  const handleDelete = useCallback(async (idx: number) => {
    if (streaming || !currentID) return
    setMessages((ms) => ms.filter((_, i) => i !== idx))
    try {
      await SessionStore.DeleteMessage(currentID, idx)
    } catch (e) { console.error(e) }
  }, [streaming, currentID])

  const handleRegenerate = useCallback(async (idx: number) => {
    if (streaming || !currentID) return
    // idx 为待重生成的助手消息；其前一条 messages[idx-1] 是触发它的用户消息。
    if (idx <= 0 || messages[idx - 1]?.role !== 'user') return
    const history: UIMessage[] = messages.slice(0, idx)
    const sessionID = currentID
    setMessages(history)
    setError('')
    {
      const b = getBuf(sessionID)
      b.text = ''
      b.reason = ''
      b.diffs = []
      b.committed = false
      b.usage = null
    }
    setStreamDiffs([])
    setLastUsage(null)
    updateRunning(sessionID, true)
    try {
      await SessionStore.TrimMessages(sessionID, idx)
      await callStreamChat(sessionID, history)
    } catch (e: any) {
      setError(String(e?.message ?? e ?? '重新生成失败'))
    } finally {
      await finalizeStream(sessionID)
      updateRunning(sessionID, false)
      setScopedReasoner(false)
      await loadSessions()
    }
  }, [streaming, currentID, messages, finalizeStream, loadSessions, callStreamChat, getBuf])

  // ── 设置 ──
  const openSettings = () => {
    setDraftSettings({ ...settings })
    setSaveError('')
    setShowKey(false)
    setSettingsTab('general')
    setSettingsOpen(true)
  }
  const closeSettings = () => { setSettingsOpen(false); setDraftSettings(null) }
  const saveSettings = async () => {
    if (!draftSettings) return
    try {
      await SettingsService.SaveSettings(new SettingsModel(draftSettings))
      setSettings({ ...draftSettings })
      closeSettings()
    } catch (e: any) {
      setSaveError(String(e?.message ?? e))
    }
  }

  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) { e.preventDefault(); send() }
  }

  // 全局键盘快捷键（README §4 缺失项）：Ctrl/Cmd+N 新会话、K 聚焦搜索、
  // ',' 打开设置、Escape 关弹窗/停止生成。仅在非输入态拦截 N/K/, 以免打断打字。
  useEffect(() => {
    const onGlobal = (e: globalThis.KeyboardEvent) => {
      const mod = e.ctrlKey || e.metaKey
      const target = e.target as HTMLElement | null
      const typing = !!target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.isContentEditable)
      if (e.key === 'Escape') {
        if (settingsOpen) { closeSettings(); e.preventDefault() }
        else if (backupDialogOpen) { setBackupDialogOpen(false); e.preventDefault() }
        else if (planReviewRef.current || confirmQueueRef.current.length > 0 || questionQueueRef.current.length > 0) {
          // 审计 F4（2026-11-16）：确认/提问/计划审阅模态打开时，Esc 交给
          // 对话框自身的处理器（拒绝/关闭最上层），App 不得同时「停止生成」——
          // 修复前两个 window 监听器都收到 Esc，确认框按 Esc = 拒绝 + 停止
          // 双触发；问题框按 Esc 停止生成且弹窗悬挂。
          // ref 直读（waitingConfirm 等是渲染期派生值，闭包会过期）。
          return
        }
        else if (timelineOpen || branchOpen || worktreeOpen) {
          // 面板类模态同理：Esc 交给各自的关闭处理器（useEscapeClose）。
          return
        }
        else if (streaming) { void stopChat(); e.preventDefault() }
        return
      }
      if (!mod) return
      const k = e.key.toLowerCase()
      if (k === 'n' && !typing) { e.preventDefault(); void newChat() }
      else if (k === 'k' && !typing) {
        e.preventDefault()
        document.querySelector<HTMLInputElement>('.sidebar .search-input')?.focus()
      } else if (k === ',') { e.preventDefault(); openSettings() }
    }
    window.addEventListener('keydown', onGlobal)
    return () => window.removeEventListener('keydown', onGlobal)
  }, [settingsOpen, backupDialogOpen, timelineOpen, branchOpen, worktreeOpen, streaming, newChat, stopChat])

  // ── 插件操作（设置·插件页）──
  const handleRefreshPlugins = useCallback(() => {
    loadPlugins()
    loadHub()
  }, [loadPlugins, loadHub])

  const handleTogglePlugin = useCallback(async (name: string, enabled: boolean) => {
    setPluginBusy(name)
    try {
      await HubService.SetPluginEnabled(name, enabled)
      await loadPlugins()
    } catch (err) { setPluginError(String(err)) } finally { setPluginBusy(null) }
  }, [loadPlugins])

  const handleUninstallPlugin = useCallback(async (name: string) => {
    if (!window.confirm(`卸载插件 ${name}？`)) return
    setPluginBusy(name)
    try {
      await HubService.UninstallPlugin(name)
      await loadPlugins()
      await loadHub()
    } catch (err) { setPluginError(String(err)) } finally { setPluginBusy(null) }
  }, [loadPlugins, loadHub])

  const handleInstallPlugin = useCallback(async (name: string, version: string) => {
    setPluginBusy(name)
    try {
      await HubService.InstallPlugin(name, version)
      await loadPlugins()
      await loadHub()
    } catch (err) { setPluginError(String(err)) } finally { setPluginBusy(null) }
  }, [loadPlugins, loadHub])

  // ── 搜索结果分页 / 定位 ──
  const filteredSessions = searchTerm.trim()
    ? sessions.filter((s) => s.title.toLowerCase().includes(searchTerm.trim().toLowerCase()))
    : sessions

  // 模型目录搜索过滤（网关模式）：按名称/ID/提供方匹配。
  const filteredHubModels = modelSearch.trim()
    ? hubModels.filter((m) => (m.name + ' ' + m.id + ' ' + m.ownedBy).toLowerCase().includes(modelSearch.trim().toLowerCase()))
    : hubModels

  // 当前选中模型的推理档位（网关映射，如 openaiEfforts: none/low/high/max）。
  const currentModelEffort = hubEfforts.find((e) => e.id === settings.model)

  // ── 输入窗口模型切换栏（需求：把模型切换放到输入窗口）──
  // 当前模型显示：网关模式取 hub 目录名称/provider；直连取 MODEL_OPTIONS 标签。
  const currentHubModel = hubModels.find((m) => m.id === settings.model) ?? filteredHubModels.find((m) => m.id === settings.model)
  const currentModelLabel = currentHubModel
    ? currentHubModel.name
    : (MODEL_OPTIONS.find((m) => m.value === settings.model)?.label ?? settings.model)
  const currentModelProvider = currentHubModel?.ownedBy ?? ''
  const modelSwitchable = hubAvailable && settings.useGateway

  // 选择模型：更新本地状态 + 立即持久化（不依赖设置弹窗保存）。
  const selectModel = useCallback(async (mid: string) => {
    if (mid === settings.model) return
    const next = { ...settings, model: mid }
    setSettings(next)
    setModelPanelOpen(false)
    setModelSearch('')
    try {
      await SettingsService.SaveSettings(new SettingsModel(next))
    } catch (e) {
      // 持久化失败回滚本地显示，避免「UI 显示新模型、后端仍是旧模型」。
      setSettings(settings)
      setError(`模型切换保存失败：${String((e as any)?.message ?? e)}`)
    }
  }, [settings])

  const handleClearSearch = useCallback(() => {
    setSearchTerm('')
    setSearchResults([])
  }, [])

  const handleSelectSearchResult = useCallback(async (sessionId: string) => {
    setSearchTerm('')
    setSearchResults([])
    setSearchPage(0)
    if (!sessionId) return
    // 搜索结果可能属于别的工作区：先切区，再打开会话，避免侧栏与内容不一致。
    try {
      const info = await SessionStore.GetSession(sessionId)
      const wsID = info?.workspaceId
      if (wsID && wsID !== currentWSRef.current) {
        await switchWorkspace(wsID)
        return
      }
    } catch (e) { console.error('定位搜索结果工作区失败', e) }
    await selectSession(sessionId)
  }, [selectSession, switchWorkspace])

  const handlePrevSearchPage = useCallback(() => {
    if (searchPage > 0) {
      setSearchPage(searchPage - 1)
    }
  }, [searchPage])

  const handleNextSearchPage = useCallback(() => {
    if ((searchPage + 1) * searchPageSize < searchTotal) {
      setSearchPage(searchPage + 1)
    }
  }, [searchPage, searchPageSize, searchTotal])

  return (
    <div className="app">
      <Sidebar
        sessions={filteredSessions}
        currentID={currentID}
        runningSessions={runningSessions}
        workspaces={workspaces}
        currentWorkspaceID={currentWorkspaceID}
        showArchived={showArchived}
        searchTerm={searchTerm}
        editingId={editingId}
        editText={editText}
        exportingSession={exportingSession}
        streaming={streaming}
        onNewChat={newChat}
        onSearchTermChange={setSearchTerm}
        onSwitchWorkspace={switchWorkspace}
        onCreateWorkspace={createWorkspace}
        onRenameWorkspace={renameWorkspace}
        onDeleteWorkspace={deleteWorkspace}
        onToggleArchived={() => { setShowArchived(!showArchived); setSearchTerm('') }}
        onSelectSession={selectSession}
        onStartEdit={startEdit}
        onEditTextChange={setEditText}
        onCommitEdit={commitEdit}
        onCancelEdit={() => setEditingId(null)}
        onSetPinned={handleSetPinned}
        onArchiveSession={handleArchiveSession}
        onExportSession={handleExportSession}
        onDeleteSession={deleteSession}
      />

      <div className="main-col">
        <Topbar
          model={settings.model}
          modelLabel={currentModelLabel}
          onOpenSettings={openSettings}
          onOpenTimeline={() => setTimelineOpen(true)}
        onOpenBranch={() => setBranchOpen(true)}
          onOpenWorktree={() => setWorktreeOpen(true)}
        />

        <SearchPanel
          searchTerm={searchTerm}
          searching={searching}
          results={searchResults}
          total={searchTotal}
          page={searchPage}
          pageSize={searchPageSize}
          onTermChange={setSearchTerm}
          onClear={handleClearSearch}
          onPrevPage={handlePrevSearchPage}
          onNextPage={handleNextSearchPage}
          onSelectResult={handleSelectSearchResult}
        />

        {/* 项目信任提示条（P3-2）：绑定目录未决策时显示 */}
        {wsDir && trustStatus && !trustStatus.decided && (
          <div className="trust-banner" role="status">
            <span>
              把 <code>{wsDir}</code> 设为工具的工作区？模型将可读写该目录内的文件（每次写入仍需确认）。
            </span>
            <span className="trust-actions">
              <button className="btn-ghost" onClick={() => setTrust(true)}>信任此目录</button>
              <button className="btn-ghost" onClick={() => setTrust(false)}>暂不</button>
            </span>
          </div>
        )}

        <TodoPanel items={todos} />
        <TeamPanel teams={teams} />

        <MessageList
          containerRef={containerRef}
          messages={messages}
          virtualMessages={virtualMessages}
          virtualOffsetTop={virtualOffsetTop}
          virtualOffsetBottom={virtualOffsetBottom}
          onScroll={handleListScroll}
          onScrollCapture={measureContainerHeight}
          measureMessageHeight={measureMessageHeight}
          streaming={streaming}
          streamText={streamText}
          streamReason={streamReason}
          streamDiffs={streamDiffs}
          error={error}
          onDismissError={() => setError('')}
          editingMessageId={editingMessageId}
          editMessageText={editMessageText}
          editingMessageSaving={editingMessageSaving}
          editingMessageError={editingMessageError}
          onEditMessageTextChange={setEditMessageText}
          onSaveEditMessage={handleSaveEditMessage}
          onCancelEditMessage={cancelEditMessage}
          onStartEditMessage={startEditMessage}
          onCopy={handleCopy}
          onRegenerate={handleRegenerate}
          onDelete={handleDelete}
          onRollbackTo={handleUndo}
        />

        {/* P3-1 工具确认三态审批：FIFO 排队，逐个模态弹窗 */}
        {waitingConfirm && (
          <ConfirmDialog
            request={waitingConfirm!}
            remaining={confirmQueueSize}
            onChoice={handleConfirmChoice}
          />
        )}

        {/* A6：计划审阅（exit_plan_mode）——优先级最高：计划是「要不要动手」的关口 */}
        {planReview && (
          <PlanReviewDialog
            request={planReview}
            onRespond={(id, approved, feedback) => {
              planReviewRef.current = null
              setPlanReview(null)
              if (approved) {
                // 立即更新本地状态（不等后端往返）——否则徽标会一直显示，
                // 与 DB 状态不一致（实测踩到）。
                setPlanModeOn(false)
                if (currentIDRef.current) {
                  SessionStore.SetPlanMode(currentIDRef.current, false).catch((e: any) => {
                    console.error('SetPlanMode failed', e)
                    setError(`退出计划模式失败：${String(e?.message ?? e)}`)
                  })
                }
              }
              ChatService.RespondPlanReview(id, approved, feedback).catch((e: any) => {
                console.error(e)
                setError(`计划审阅回填失败：${String(e?.message ?? e)}`)
              })
            }}
          />
        )}

        {/* A1：模型提问（question 工具）——与 ConfirmDialog 互斥渲染：先答完确认再答问题 */}
        {!waitingConfirm && waitingQuestion && (
          <QuestionDialog
            request={waitingQuestion!}
            remaining={questionQueueSize}
            onAnswer={handleQuestionAnswer}
            onDismiss={handleQuestionDismiss}
          />
        )}

        {/* D1：目标横条——目标 active/paused/blocked 时停靠在 composer 上方。
            settled 后刷新（driveGoalAfterSettled 会推进轮次）。 */}
        <GoalBar sessionID={currentID ?? ''} refreshKey={goalRefreshKey} />

        {/* D7：交付物卡片——present 声明的最终文件，点击用系统默认应用打开 */}
        {deliverables.length > 0 && (
          <div className="deliverables" role="region" aria-label="交付文件">
            <span className="deliverables-title">📦 交付文件</span>
            {deliverables.map((d, i) => (
              <button
                key={i}
                className="deliverable"
                title={d.description || d.path}
                onClick={() => { void d; window.alert('打开：' + d.path) }}
              >
                📄 {d.path.split(/[\\/]/).pop()}{d.description ? ` — ${d.description}` : ''}
              </button>
            ))}
          </div>
        )}

        <Composer
          toolActivity={activeTools > 1 ? `${activeTools} 个工具并行执行中…` : toolActivity}
          promptTemplates={promptTemplates}
          pendingAttachments={pendingAttachments}
          onRemoveAttachment={removeAttachment}
          input={input}
          onInputChange={setInput}
          onKeyDown={onKeyDown}
          streaming={streaming}
          onSend={send}
          onStop={stopChat}
          queuedCount={queuedCount}
          queueNotice={queueNotice}
          queuedItems={queuedItems}
          onUnqueue={(id) => unqueueMessageRef.current(currentID ?? '', id)}
          planMode={planModeOn}
          onTogglePlanMode={(on) => {
            const sid = currentIDRef.current
            if (!sid) return
            SessionStore.SetPlanMode(sid, on)
              .then(() => setPlanModeOn(on))
              .catch((e: any) => setError(`切换计划模式失败：${String(e?.message ?? e)}`))
          }}
          fileInputRef={fileInputRef}
          onAttachFiles={handleAttachFiles}
          scopedReasoner={scopedReasoner}
          onScopedReasonerChange={setScopedReasoner}
          contextStats={contextStats}
          lastUsage={lastUsage}
          usageSummary={usageSummary}
          compacting={compacting}
          onCompactContext={handleCompactContext}
          model={{
            open: modelPanelOpen,
            onToggle: () => setModelPanelOpen((o) => !o),
            streaming,
            switchable: modelSwitchable,
            provider: currentModelProvider,
            label: currentModelLabel,
            effort: currentModelEffort,
            search: modelSearch,
            onSearchChange: setModelSearch,
            models: filteredHubModels,
            selectedModel: settings.model,
            onSelect: selectModel,
          }}
        />
      </div>

      {settingsOpen && (
        <SettingsModal
          settings={draftSettings ?? settings}
          onSettingsChange={setDraftSettings}
          tab={settingsTab}
          onTabChange={setSettingsTab}
          showKey={showKey}
          onToggleShowKey={() => setShowKey(!showKey)}
          saveError={saveError}
          onSave={saveSettings}
          onClose={closeSettings}
          general={{
            hubAvailable,
            hubMessage,
            hubBaseURL,
            hubModels,
            hubAccounts,
            hubCheckin,
            hubUsage,
            currentModelEffort,
            onRefreshHub: loadHub,
            onRefreshAccounts: loadAccounts,
            onRefreshCredit: loadCredit,
            modelSearch,
            onModelSearchChange: setModelSearch,
            filteredHubModels,
          }}
          plugins={{
            installed: installedPlugins,
            market: marketPlugins,
            error: pluginError,
            busy: pluginBusy,
            onRefresh: handleRefreshPlugins,
            onToggle: handleTogglePlugin,
            onUninstall: handleUninstallPlugin,
            onInstall: handleInstallPlugin,
            settings: draftSettings ?? settings,
            onSettingsChange: setDraftSettings,
          }}
          mcp={{ onNotify: (msg: string) => console.warn('[mcp]', msg) }}
          update={{ onNotify: (msg: string) => setError(msg) }}
          data={{
            backingUp,
            onBackup: handleBackup,
            backupResult,
            backupError,
            restoring,
            onOpenBackupDialog: () => { setBackupDialogOpen(true); loadBackups() },
            exporting,
            onExport: handleExport,
            exportResult,
            exportError,
            importing,
            onImport: handleImport,
            importResult,
            importError,
            autoBackupConfig,
            autoBackupLoading,
            autoBackupSaving,
            onAutoBackupChange: handleAutoBackupConfigChange,
          }}
          storage={{
            walBusy,
            walLogFrames,
            walCheckpoint,
            vacuuming,
            onVacuum: handleVacuum,
            vacuumResult,
            vacuumError,
            dbSize,
            dbPages,
            dbStats,
          }}
        />
      )}

      {/* 备份管理对话框 */}
      {backupDialogOpen && (
        <BackupDialog
          backups={backups}
          restoring={restoring}
          backupError={backupError}
          onRestore={handleRestore}
          onRequestDelete={handleDeleteBackup}
          onClose={() => setBackupDialogOpen(false)}
        />
      )}

      {/* 撤销栈可视化（P5-3）：文件改动时间线 + 一键回滚 */}
      {timelineOpen && currentID && (
        <TimelineModal
          sessionID={currentID}
          streaming={streaming}
          onRollback={handleUndo}
          onNotify={setError}
          onClose={() => setTimelineOpen(false)}
        />
      )}

      {/* 会话分支（P6 / Pi /tree + /fork）：切叶子、从任意点继续、分叉 */}
      {branchOpen && currentID && (
        <BranchModal
          sessionID={currentID}
          streaming={streaming}
          onNotify={setError}
          onSelectLeaf={handleSelectLeaf}
          onFork={handleForkSession}
          onClone={handleCloneSession}
          onSummarize={handleSummarizeBranch}
          onClose={() => setBranchOpen(false)}
        />
      )}

      {/* Git worktree 隔离（P5-4）：并行会话的文件系统级隔离 */}
      {worktreeOpen && currentID && (
        <WorktreePanel
          sessionID={currentID}
          workspacePath={workspaces.find((w) => w.id === currentWorkspaceID)?.path ?? ''}
          onNotify={setError}
          onClose={() => setWorktreeOpen(false)}
        />
      )}
    </div>
  )
}

export default App
