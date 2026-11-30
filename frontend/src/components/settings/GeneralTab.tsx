import { useCallback, useEffect, useState } from 'react'
import { ChatService } from '../../../bindings/deepseek-desktop'
import type {
  HubAccount,
  HubCheckin,
  HubModel,
  HubReasoningEffort,
  HubUsage,
  PricingStatus,
} from '../../../bindings/deepseek-desktop'
import { MODEL_OPTIONS, type UISettings } from '../../types'
import { fmtCtx } from '../../utils'

export interface GeneralTabProps {
  settings: UISettings
  onSettingsChange: (settings: UISettings) => void
  showKey: boolean
  onToggleShowKey: () => void
  saveError: string

  // DSH 网关/账号池/信用（只读）
  hubAvailable: boolean
  hubMessage: string
  hubBaseURL: string
  hubModels: HubModel[]
  hubAccounts: HubAccount[]
  hubCheckin: HubCheckin | null
  hubUsage: HubUsage | null
  currentModelEffort?: HubReasoningEffort
  onRefreshHub: () => void
  onRefreshAccounts: () => void
  onRefreshCredit: () => void

  // 模型目录搜索
  modelSearch: string
  onModelSearchChange: (value: string) => void
  filteredHubModels: HubModel[]
}

// GeneralTab 设置·通用：网关状态、账号池、信用/用量、API Key、模型与工具开关。
export default function GeneralTab({
  settings,
  onSettingsChange,
  showKey,
  onToggleShowKey,
  saveError,
  hubAvailable,
  hubMessage,
  hubBaseURL,
  hubModels,
  hubAccounts,
  hubCheckin,
  hubUsage,
  currentModelEffort,
  onRefreshHub,
  onRefreshAccounts,
  onRefreshCredit,
  modelSearch,
  onModelSearchChange,
  filteredHubModels,
}: GeneralTabProps) {
  return (
    <>
      {/* ── DSH 网关状态卡（连接状态 / 端点 / 模型数）── */}
      <div className={`gateway-card ${hubAvailable ? 'ok' : 'down'}`}>
        <div className="gateway-card-row">
          <span className="gateway-dot" />
          <strong>{hubAvailable ? 'DSH 网关已连接' : 'DSH 网关未连接'}</strong>
          <button className="btn-ghost" style={{ marginLeft: 'auto', padding: '4px 10px' }} onClick={onRefreshHub}>刷新</button>
        </div>
        <div className="gateway-card-meta">
          {hubBaseURL && <span>{hubBaseURL}</span>}
          {hubAvailable && <span>模型 {hubModels.length} 个</span>}
          {hubMessage && <span className="gateway-msg">{hubMessage}</span>}
        </div>
      </div>
      {/* ── DSH 多 provider 账号池（只读，参考 jet-hub 模型）── */}
      {hubAccounts.length > 0 && (
        <div className="field section">
          <div className="field-label">
            <span>账号池（{hubAccounts.length} 个，来自 DSH jet-hub）</span>
            <button className="section-refresh" title="刷新账号池" onClick={onRefreshAccounts}>↻</button>
          </div>
          <div className="account-pool">
            {hubAccounts.map((a) => (
              <div key={a.id} className={`account-row ${a.enabled ? '' : 'disabled'}`}>
                <span className="account-provider">{a.provider}</span>
                <span className="account-nick">{a.nickname || '—'}</span>
                <span className="account-badges">
                  {!a.enabled && <em>停用</em>}
                  {a.refreshable && <em>可刷新</em>}
                  {a.expiresAt > 0 && (
                    <em title={`过期时间 ${new Date(a.expiresAt).toLocaleString()}`}>
                      {a.expiresAt > Date.now() ? '有效' : '已过期'}
                    </em>
                  )}
                </span>
                {a.modelRateLimits && Object.keys(a.modelRateLimits).length > 0 && (
                  <span className="account-ratelimits" title={Object.entries(a.modelRateLimits).map(([m, t]) => `${m}: ${new Date(Number(t)).toLocaleString()}`).join('\n')}>
                    额度 {Object.keys(a.modelRateLimits).length}
                  </span>
                )}
              </div>
            ))}
          </div>
        </div>
      )}
      {/* ── DSH 签到/信用领取 + 用量统计（只读，参考 auto-checkin + codearts-usage）── */}
      <div className="field section">
        <div className="field-label">
          <span>信用（DSH 签到 / 用量，只读）</span>
          <button className="section-refresh" title="刷新信用/用量" onClick={onRefreshCredit}>↻</button>
        </div>
        {hubCheckin && (
          <div className={`checkin-card ${hubCheckin.enabled ? 'ok' : 'down'}`}>
            <div className="checkin-row">
              <span className="checkin-dot" />
              <strong>自动签到{hubCheckin.enabled ? '已开启' : '已关闭'}</strong>
              {hubCheckin.times && hubCheckin.times.length > 0 && (
                <span className="checkin-times">{hubCheckin.times.join(' / ')}</span>
              )}
            </div>
            {hubCheckin.lastResult && (
              <div className="checkin-last" title={hubCheckin.lastAt ? `上次执行 ${new Date(hubCheckin.lastAt).toLocaleString()}` : ''}>
                上次：{hubCheckin.lastResult}
              </div>
            )}
            {hubCheckin.channels && hubCheckin.channels.length > 0 && (
              <div className="checkin-channels">
                {hubCheckin.channels.slice(0, 12).map((ch) => (
                  <span key={ch.provider} className={`checkin-channel ${/已领|处理/.test(ch.text) ? 'done' : /手动/.test(ch.text) ? 'manual' : ''}`} title={ch.text}>
                    {ch.provider}
                  </span>
                ))}
                {hubCheckin.channels.length > 12 && (
                  <span className="checkin-more">+{hubCheckin.channels.length - 12}</span>
                )}
              </div>
            )}
          </div>
        )}
        {hubUsage && hubUsage.days.length > 0 && (
          <div className="usage-table">
            <div className="usage-row usage-head">
              <span>日期</span><span>请求</span><span>总 token</span><span>缓存</span><span>推理</span>
            </div>
            {hubUsage.days.map((d) => (
              <div key={d.date} className="usage-row" title={d.models.map((m) => `${m.name}: ${m.requests} 请求 / ${m.totalTokens} tokens`).join('\n')}>
                <span>{d.date}</span>
                <span>{d.requests}</span>
                <span>{fmtCtx(d.totalTokens)}</span>
                <span>{fmtCtx(d.cachedTokens)}</span>
                <span>{fmtCtx(d.reasoningTokens)}</span>
              </div>
            ))}
          </div>
        )}
        {!hubCheckin && !(hubUsage && hubUsage.days.length > 0) && (
          <div className="checkin-empty">未检测到 DSH 信用数据（~/.dsh/jet-hub/auto-checkin.json / .codearts-usage.json）</div>
        )}
      </div>
      <label className="field">
        <span>API Key{settings.useGateway ? '（网关模式可选）' : ''}</span>
        <div className="key-row">
          <input
            type={showKey ? 'text' : 'password'}
            value={settings.apiKey}
            placeholder={settings.useGateway ? 'DSH 网关自动管理，可留空' : 'sk-...'}
            disabled={settings.useGateway}
            onChange={(e) => onSettingsChange({ ...settings, apiKey: e.target.value })}
          />
          <button className="icon-btn" onClick={onToggleShowKey}>{showKey ? '隐藏' : '显示'}</button>
        </div>
        <small>
          {settings.useGateway
            ? '已启用 DSH 网关：API Key 由网关读取（~/.dsh/openai-gateway/api-key）。仅当网关不可达回退直连时才需要此 Key。'
            : 'Key 仅保存在你电脑的本地配置文件中，不会上传。可在 platform.deepseek.com 申请。'}
        </small>
      </label>
      <label className="field">
        <span>模型</span>
        {hubAvailable && settings.useGateway ? (
          <>
            <input
              className="search-input"
              placeholder="搜索模型（名称 / provider / ID）…"
              value={modelSearch}
              onChange={(e) => onModelSearchChange(e.target.value)}
              style={{ marginTop: 4 }}
            />
            <select
              value={settings.model}
              onChange={(e) => onSettingsChange({ ...settings, model: e.target.value })}
              style={{ marginTop: 6 }}
            >
              {/* 按 provider 分组展示：名称 · 上下文窗口 · 输入模态 · 推理档位 */}
              {Array.from(new Set(filteredHubModels.map((m) => m.ownedBy))).map((owner) => (
                <optgroup key={owner} label={owner}>
                  {filteredHubModels.filter((m) => m.ownedBy === owner).map((m) => (
                    <option key={m.id} value={m.id}>
                      {m.name}（{fmtCtx(m.contextWindow)}{m.hasReasoning ? ' ·R' : ''}）
                    </option>
                  ))}
                </optgroup>
              ))}
            </select>
            <small>
              目录来自 DSH 网关（{filteredHubModels.length}/{hubModels.length} 个，按 provider 分组）。
              {currentModelEffort && currentModelEffort.openaiEfforts?.length > 0 && (
                <> 当前模型推理档位：{currentModelEffort.openaiEfforts.join(' / ')}（默认 {currentModelEffort.default}）。</>
              )}
            </small>
          </>
        ) : (
          <>
            <select value={settings.model} onChange={(e) => onSettingsChange({ ...settings, model: e.target.value })}>
              {MODEL_OPTIONS.map((m) => (<option key={m.value} value={m.value}>{m.label}</option>))}
            </select>
            <small>{hubAvailable ? '' : '网关不可达，回退直连（deepseek-chat / deepseek-reasoner）。'}</small>
          </>
        )}
      </label>
      <label className="field">
        <span>API 地址（高级）</span>
        <input type="text" value={settings.baseURL} onChange={(e) => onSettingsChange({ ...settings, baseURL: e.target.value })} />
      </label>
      <label className="field">
        <span>使用 DSH 网关（dsh-providers-hub）</span>
        <div className="key-row">
          <input type="checkbox" checked={settings.useGateway} onChange={(e) => onSettingsChange({ ...settings, useGateway: e.target.checked })} />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{hubAvailable ? '已连接' : '未连接'}</span>
        </div>
        <small>
          检测到本地网关时自动路由经网关（模型目录/API Key 由网关处理）；不可达时回退直连。
          {hubMessage ? ` 当前：${hubMessage}` : ''}
        </small>
      </label>
      <label className="field">
        <span>工具调用（参考 DSH agent-bridge）</span>
        <div className="key-row">
          <input type="checkbox" checked={settings.useTools} onChange={(e) => onSettingsChange({ ...settings, useTools: e.target.checked })} />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.useTools ? '已启用' : '关闭'}</span>
        </div>
        <small>
          允许模型经工具直接访问工作区文件系统（read / write / edit / bash / ls / grep / find），每次执行前需你确认；bash / write / edit 高风险，默认开启（由确认门禁兜底）。
        </small>
      </label>
      <label className="field">
        <span>上下文压缩（L1 摘要）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={settings.compactionEnabled !== false}
            onChange={(e) => onSettingsChange({ ...settings, compactionEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.compactionEnabled !== false ? '已启用' : '关闭'}</span>
        </div>
        <small>
          会话接近上下文窗口上限时，自动先用<b>确定性修剪</b>压缩旧工具结果（零成本），仍超再用一次
          LLM 调用生成<b>结构化摘要</b>替代旧消息——长会话因此可以一直聊下去。
          关闭后长会话会在达到窗口上限时报错（需手动开新会话）。高级参数（窗口大小 / 保留量 /
          按模型覆盖）可编辑 <code>config.json</code> 的 <code>compaction*</code> 字段调整。默认开启。
        </small>
      </label>
      <label className="field">
        <span>项目指引文件（instruction globs，全局）</span>
        <textarea
          className="settings-textarea"
          rows={3}
          placeholder={'每行一个 glob，如：\ndocs/**/*.md\nAGENTS.md'}
          value={(settings.instructionGlobs ?? []).join('\n')}
          onChange={(e) => onSettingsChange({ ...settings, instructionGlobs: e.target.value.split('\n').map((s: string) => s.trim()).filter((s: string) => s !== '') })}
        />
        <small>
          除 AGENTS.md 外，把这些 glob 命中的文件内容也注入每轮系统提示（项目约定、目录结构、编码规范）。
          支持 <code>**</code> 递归；自动跳过 node_modules / .git 等重目录。项目级覆盖见工作区
          <code>.deepseek-desktop/config.jsonc</code>。每轮请求都会重新收集（5 秒缓存）——
          配置过大（命中上百文件）会显著增加每轮 token 消耗。
        </small>
      </label>
      <label className="field">
        <span>Code Mode（JS 脚本批量调工具）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.codeModeEnabled}
            onChange={(e) => onSettingsChange({ ...settings, codeModeEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.codeModeEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          让模型写一段 <b>JavaScript</b>，在<b>一次调用</b>里完成多个工具操作（批量重构/读取/验证）。
          脚本跑在 goja 沙箱里：只有 <code>tools.call</code> / <code>tools.callAll</code> / <code>console.log</code>，
          <b>没有文件与网络访问</b>——所有副作用仍走工具层的权限确认、快照与输出上限。
        </small>
      </label>
      <label className="field">
        <span>后台子代理（spawn_agent）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.subagentEnabled}
            onChange={(e) => onSettingsChange({ ...settings, subagentEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.subagentEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          允许模型派生<b>后台子代理会话</b>去并行完成独立任务，父会话可继续对话。
          子代理是完整会话，默认启用 <b>worktree 文件隔离</b>（并行改文件不互相覆盖），
          用 <code>agent_status</code> 查进度、<code>agent_result</code> 取结果。
          <b>单层约束</b>：子代理里不再派生子代理，避免无限递归。
          关闭时这三个工具不会出现在工具清单里。
        </small>
      </label>
      <label className="field">
        <span>Agent 团队（team_create）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.teamEnabled}
            onChange={(e) => onSettingsChange({ ...settings, teamEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.teamEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          允许模型把<b>多个独立任务</b>交给一组并行子代理，它们<b>共享同一个目标</b>、各自独立工作（每个成员默认 worktree 隔离）。
          一次最多 8 个成员、同时最多 2 个运行，结果按任务顺序汇总——完成顺序不影响汇总。
          用 <code>team_status</code> 查进度、<code>team_results</code> 取汇总、<code>team_cancel</code> 取消。
          团队成员继承单层约束，不能建子团队。默认关闭（一个团队会占用并发配额与 API 额度）。
        </small>
      </label>
      <label className="field">
        <span>定时任务（schedule_create）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.jobEnabled}
            onChange={(e) => onSettingsChange({ ...settings, jobEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.jobEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          允许模型登记<b>到点触发</b>的任务（一次性 / 每天 HH:MM / 每 N 分钟）。
          到点后任务内容作为一条消息发进所属会话并执行——结果留在会话历史里，用户回来直接看；
          工具调用照常走权限确认。<b>作业重启后仍生效</b>（存 DB，与子代理的内存状态相反）。
          应用关闭期间错过的任务只补最近 24h 内的一次性触发。
          默认关闭（任务会在用户不在场时消耗 API 额度）。
        </small>
      </label>      <label className="field">
        <span>持久 shell（bash / powershell）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.persistentShellEnabled}
            onChange={(e) => onSettingsChange({ ...settings, persistentShellEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.persistentShellEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          让 shell 跨调用保持 <b>cwd</b> 与 <b>环境变量</b>（例如 <code>cd</code>、激活 venv、<code>set VAR=…</code>）。
          实现方式是「观察而非解析」：每条命令后追加一段探针 dump 出最终状态，下次调用应用回去——
          因此 venv / conda 激活脚本造成的 PATH 改动也能被捕获。
          状态按会话隔离、仅存在于内存（重启后从工作区重新开始）。
        </small>
      </label>
      <label className="field">
        <span>Windows ACL 沙箱（仅 Windows）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={!!settings.sandboxAclEnabled}
            onChange={(e) => onSettingsChange({ ...settings, sandboxAclEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.sandboxAclEnabled ? '已启用' : '关闭'}</span>
        </div>
        <small>
          用 Windows 受限令牌把 bash / powershell 的<b>写</b>限制在工作区与私有临时目录内（读不受限，
          shell 仍能正常使用系统工具）。防止模型误写到工作区之外（如 <code>npm i -g</code>、
          <code>git clean</code> 跑错目录）。<b>开启后若令牌创建失败，命令不会被执行</b>（不会退化为无约束）。
          需要时会用到内置技能 <code>diagnose-windows-sandbox-acl</code> 诊断 ACL 问题。
        </small>
      </label>
      <label className="field">
        <span>写入前先读守卫（read-before-edit）</span>
        <div className="key-row">
          <input
            type="checkbox"
            checked={settings.observationGuardEnabled !== false}
            onChange={(e) => onSettingsChange({ ...settings, observationGuardEnabled: e.target.checked })}
          />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.observationGuardEnabled !== false ? '已启用' : '关闭'}</span>
        </div>
        <small>
          要求模型在 <code>write</code> / <code>edit</code> 一个文件之前先 <code>read</code> 过它；
          若读取后文件又被外部改动，写入会被拒绝并提示重新读取（版本守卫）。
          防止模型<b>盲写覆盖</b>它从未见过的内容（合并冲突式事故）。
          观察状态按会话隔离、仅存内存——会话恢复后需要重新读取。默认开启。
        </small>
      </label>
      <label className="field">
        <span>Pi CLI 模式（可选）</span>
        <div className="key-row">
          <input type="checkbox" checked={settings.usePiCLI} onChange={(e) => onSettingsChange({ ...settings, usePiCLI: e.target.checked })} />
          <span style={{ fontSize: 12, opacity: 0.7 }}>{settings.usePiCLI ? '已启用' : '关闭'}</span>
        </div>
        <small>
          启用后由本机安装的 Pi（earendil-works/pi）接管对话与工具执行，输出仍在本窗口流式显示。
          需要 Node 22.19+ 与 <code>npm i -g @earendil-works/pi-coding-agent</code>，并由 Pi 自行配置模型凭据。
          注意：Pi 自主执行工具，不经过上方内置工具的逐次确认门禁。
        </small>
      </label>
      <label className="field section">
        <span>界面主题</span>
        <select
          value={settings.theme}
          onChange={(e) => onSettingsChange({ ...settings, theme: e.target.value as UISettings['theme'] })}
        >
          <option value="system">跟随系统</option>
          <option value="dark">深色</option>
          <option value="light">浅色</option>
        </select>
        <small>切换后立即生效；「跟随系统」会实时响应系统外观变化（P5-6）。</small>
      </label>
      <label className="field section">
        <span>工具输出上限</span>
        <div style={{ display: 'flex', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>最大行数</span>
          <input
            type="number" min="50" max="100000"
            value={settings.toolOutputMaxLines}
            onChange={(e) => onSettingsChange({ ...settings, toolOutputMaxLines: parseInt(e.target.value, 10) || 2000 })}
            style={{ width: 90 }}
          />
          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>最大字节</span>
          <input
            type="number" min="1024" max="4194304" step="1024"
            value={settings.toolOutputMaxBytes}
            onChange={(e) => onSettingsChange({ ...settings, toolOutputMaxBytes: parseInt(e.target.value, 10) || 51200 })}
            style={{ width: 110 }}
          />
        </div>
        <small>
          单次工具结果的截断上限（默认 2000 行 / 51200 字节，对齐 Pi 的 tool_output），
          避免一次命令输出吃掉模型窗口。命令行输出再压到上限的 1/3（P1-3）。
        </small>
      </label>
      <label className="field section">
        <span>自动重试</span>
        <div style={{ display: 'flex', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
          <label style={{ display: 'flex', gap: 6, alignItems: 'center', fontSize: 13 }}>
            <input
              type="checkbox"
              checked={settings.retryEnabled}
              onChange={(e) => onSettingsChange({ ...settings, retryEnabled: e.target.checked })}
            />
            开启
          </label>
          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>最多重试</span>
          <input
            type="number" min="0" max="10"
            value={settings.retryMaxAttempts}
            onChange={(e) => onSettingsChange({ ...settings, retryMaxAttempts: parseInt(e.target.value, 10) || 0 })}
            style={{ width: 70 }}
          />
          <span style={{ fontSize: 12, color: 'var(--text-dim)' }}>基础退避毫秒</span>
          <input
            type="number" min="100" max="60000" step="100"
            value={settings.retryBaseDelayMs}
            onChange={(e) => onSettingsChange({ ...settings, retryBaseDelayMs: parseInt(e.target.value, 10) || 1000 })}
            style={{ width: 90 }}
          />
        </div>
        <small>
          仅重试<strong>尚未向用户输出任何内容</strong>的provider错误（HTTP 429/5xx、建连失败），
          指数退避。<strong>工具一旦执行过就不会重跑</strong>——bash/powershell 有副作用，
          整体重跑会让命令二次执行；流式中段失败同理（用户已看到半成品）。对齐 Pi 的 retry.*。
        </small>
      </label>
      {settings.usePiCLI && (
        <label className="field">
          <span>Pi 可执行文件</span>
          <input
            type="text"
            value={settings.piBinary}
            onChange={(e) => onSettingsChange({ ...settings, piBinary: e.target.value })}
            placeholder="pi（默认，从 PATH 查找）或绝对路径"
          />
          <small>GUI 启动时 PATH 可能不含 npm 全局 bin；找不到时请填写绝对路径，如 C:\Users\you\AppData\Roaming\npm\pi.cmd。</small>
        </label>
      )}
      <PricingSection />
      {saveError && <div className="modal-error">{saveError}</div>}
    </>
  )
}

// PricingSection 费用估算定价表的状态与重新加载（P0-5）。
//
// 为什么这里只做「只读展示 + 重新加载」而**不做在线编辑**：
//   定价表是用户自己的账，规则可能几十条、字段也多（三种单价 + 币种 + 备注），
//   塞进设置弹窗里做一个富表格编辑器成本远高于收益，而**直接改 pricing.json
//   再用这里重载**更快、也更不容易改错。所以这里承担的是「告诉你文件在哪、
//   现在生效几条、有没有加载失败」这三件事——恰恰是手改 JSON 时最缺的信息。
//
// 特别注意：**加载失败要显式展示**。价格表解析失败会静默退回示例表，
// 若不把 loadErr 显示出来，用户会以为「我改的价格没生效」却无从排查。
function PricingSection() {
  const [status, setStatus] = useState<PricingStatus | null>(null)
  const [reloading, setReloading] = useState(false)
  const [err, setErr] = useState('')

  const load = useCallback(async () => {
    try {
      setStatus((await ChatService.PricingInfo()) as PricingStatus)
    } catch (e: any) {
      setErr(String(e?.message ?? e))
    }
  }, [])

  useEffect(() => {
    load()
  }, [load])

  const reload = async () => {
    setReloading(true)
    setErr('')
    try {
      setStatus((await ChatService.ReloadPricing()) as PricingStatus)
    } catch (e: any) {
      setErr(`重新加载失败：${String(e?.message ?? e)}`)
    } finally {
      setReloading(false)
    }
  }

  const ruleCount = status?.rules?.length ?? 0
  return (
    <div className="field section">
      <span>费用估算定价表</span>
      <div className="pricing-status">
        <span>已生效规则：<strong>{ruleCount}</strong> 条</span>
        {status?.currency && <span>主币种：{status.currency}</span>}
        <button type="button" className="btn-ghost pricing-reload" onClick={reload} disabled={reloading}>
          {reloading ? '重新加载中…' : '重新加载'}
        </button>
      </div>
      {status?.path && (
        <small>
          价格表路径：<code className="pricing-path">{status.path}</code>
          ——直接编辑该文件后点「重新加载」（无需重启）。匹配不到的模型<strong>不显示金额</strong>，
          而不是显示 0；金额只是「token 数 × 单价」的线性估算，不含阶梯价与最低消费。
        </small>
      )}
      {status?.loadErr && <small className="pricing-err">⚠ {status.loadErr}（当前使用示例表）</small>}
      {ruleCount === 0 && !err && <small>未读到任何规则：费用将不会显示。</small>}
      {err && <small className="pricing-err">⚠ {err}</small>}
    </div>
  )
}
