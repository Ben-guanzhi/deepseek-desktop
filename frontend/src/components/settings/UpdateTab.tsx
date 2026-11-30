import { useCallback, useEffect, useState } from 'react'
import { UpdateService } from '../../../bindings/deepseek-desktop'
import type { UpdateInfo, UpdateSettings, UpdateDownloadInfo } from '../../../bindings/deepseek-desktop'

// UpdateTab 自动更新设置（P5-5）。
//
// 安全模型（前后端一致）：
//   ① 清单签名（Ed25519，公钥内置）→ 保证版本号/下载地址/哈希没被篡改
//   ② 产物 SHA-256 → 保证下载到的字节与清单声明一致
//   ③ Authenticode（WinVerifyTrust）→ 额外证明代码签名证书持有者身份
//
// 未配置发布渠道时后端返回 Available=false + 原因，本页如实展示，
// **不伪造**「已是最新」。
export interface UpdateTabProps {
  onNotify: (msg: string) => void
}

// fmtBytes 把字节数格式化为 26.3 MB。
function fmtBytes(n: number): string {
  if (!n || n <= 0) return '—'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} kB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

// fmtTime 把毫秒时间戳渲染为本地日期时间。
function fmtTime(ms: number): string {
  if (!ms) return '—'
  try {
    const d = new Date(ms)
    const p = (x: number) => String(x).padStart(2, '0')
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
  } catch {
    return '—'
  }
}

export default function UpdateTab({ onNotify }: UpdateTabProps) {
  const [info, setInfo] = useState<UpdateInfo | null>(null)
  const [settings, setSettings] = useState<UpdateSettings | null>(null)
  const [download, setDownload] = useState<UpdateDownloadInfo | null>(null)
  const [checking, setChecking] = useState(false)
  const [downloading, setDownloading] = useState(false)
  const [applying, setApplying] = useState(false)

  const load = useCallback(async () => {
    try {
      const [i, s] = await Promise.all([
        UpdateService.LastUpdateInfo(),
        UpdateService.GetUpdateSettings(),
      ])
      setInfo(i ?? null)
      setSettings(s ?? null)
    } catch (e: any) {
      onNotify(`加载更新状态失败：${String(e?.message ?? e)}`)
    }
  }, [onNotify])

  useEffect(() => {
    void load()
  }, [load])

  const save = async (next: UpdateSettings) => {
    try {
      await UpdateService.SaveUpdateSettingsBinding(next)
      setSettings(next)
      onNotify('已保存更新设置')
    } catch (e: any) {
      onNotify(`保存失败：${String(e?.message ?? e)}`)
    }
  }

  const check = async () => {
    setChecking(true)
    try {
      const r = await UpdateService.CheckForUpdate()
      setInfo(r ?? null)
      if (r?.available) {
        onNotify(`发现新版本 ${r.latestVersion}`)
      } else {
        onNotify(r?.reason || '检查完成')
      }
    } catch (e: any) {
      onNotify(`检查更新失败：${String(e?.message ?? e)}`)
    } finally {
      setChecking(false)
    }
  }

  const doDownload = async () => {
    setDownloading(true)
    try {
      const r = await UpdateService.DownloadUpdateArtifact()
      setDownload(r ?? null)
      onNotify(`已下载 ${fmtBytes(r?.bytes ?? 0)}，校验通过`)
    } catch (e: any) {
      onNotify(`下载失败：${String(e?.message ?? e)}`)
    } finally {
      setDownloading(false)
    }
  }

  const apply = async () => {
    setApplying(true)
    try {
      await UpdateService.ApplyDownloadedUpdate()
      onNotify('已替换程序，正在重启…')
    } catch (e: any) {
      onNotify(`替换失败：${String(e?.message ?? e)}`)
      setApplying(false)
    }
  }

  const st = settings ?? { enabled: false, manifestUrl: '', autoCheck: false }
  const configured = !!info?.configured

  return (
    <div className="update-tab">
      <div className="field section">
        <span>当前版本</span>
        <div className="update-current">
          <code>{info?.currentVersion ?? '—'}</code>
          {info?.checkedAtMs ? (
            <span className="update-checked">上次检查：{fmtTime(info.checkedAtMs)}</span>
          ) : null}
        </div>
      </div>

      <div className="field section">
        <span>更新源</span>
        <input
          type="text"
          placeholder="https://example.com/manifest.json（留空则使用内置地址）"
          value={st.manifestUrl ?? ''}
          onChange={(e) => setSettings({ ...st, manifestUrl: e.target.value })}
        />
        <small>
          更新清单地址必须是 <code>https</code>。清单由发布方用 Ed25519 私钥签名，
          客户端用<strong>内置公钥</strong>验签——下载地址与哈希都写在被签名的清单里，
          因此即使下载源被攻破也无法投递被篡改的产物。
        </small>
      </div>

      <label className="scoped-toggle update-toggle">
        <input
          type="checkbox"
          checked={st.enabled}
          onChange={(e) => void save({ ...st, enabled: e.target.checked })}
          aria-label="启用自动更新检查"
        />
        <span>启用自动更新检查</span>
      </label>
      <label className="scoped-toggle update-toggle">
        <input
          type="checkbox"
          checked={st.autoCheck}
          onChange={(e) => void save({ ...st, autoCheck: e.target.checked })}
          aria-label="定期自动检查"
        />
        <span>定期自动检查</span>
      </label>

      <div className="update-actions">
        <button className="btn-ghost" onClick={() => void check()} disabled={checking}>
          {checking ? '检查中…' : '检查更新'}
        </button>
        {info?.available && (
          <button className="btn-primary" onClick={() => void doDownload()} disabled={downloading}>
            {downloading ? '下载中…' : '下载更新'}
          </button>
        )}
        {download && (
          <button className="btn-primary" onClick={() => void apply()} disabled={applying}>
            {applying ? '替换中…' : '安装并重启'}
          </button>
        )}
      </div>

      {info && !info.available && (
        <div className="update-note">
          {info.reason || '尚未检查更新'}
          {!info.signingReady && (
            <div className="update-warn">
              未内置发布公钥，无法验证更新清单签名——自动更新保持关闭。
            </div>
          )}
        </div>
      )}

      {info?.available && (
        <div className="update-card">
          <div className="update-card-head">
            <span className="update-ver">{info.latestVersion}</span>
            <span className="update-date">{fmtTime(info.releasedAtMs)}</span>
          </div>
          {info.notes && <pre className="update-notes">{info.notes}</pre>}
          <div className="update-card-meta">
            产物大小 {fmtBytes(info.exeSize)}
          </div>
        </div>
      )}

      {download && (
        <div className="update-card">
          <div className="update-card-head">
            <span className="update-ver">已下载并校验</span>
            <span className="update-date">{fmtBytes(download.bytes)}</span>
          </div>
          <div className="update-card-meta">
            SHA-256：<code className="update-hash">{download.sha256}</code>
          </div>
          <div className="update-card-meta">
            Authenticode：{download.authenticodeValid ? '有效' : download.authenticodeNote || '未校验'}
          </div>
        </div>
      )}

      {!configured && (
        <div className="update-note update-warn">
          本构建未配置发布渠道（内置清单地址与内置公钥均为空），自动更新处于关闭状态。
          发布时由发布方用 <code>cmd/updater-sign</code> 签发清单并把公钥填入构建。
        </div>
      )}
    </div>
  )
}
