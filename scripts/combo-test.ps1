# scripts/combo-test.ps1 —— 跨特性组合压测（可重复执行）
#
# 目的：把「并行会话 + 排队消息 + 上下文压缩」三个特性**同时**跑起来，
# 验证它们在交互边界上不会互相破坏。这类缺陷靠单特性测试发现不了
# （ANALYSIS §P28/§P30 的 4 个缺陷都是组合场景才暴露的）。
#
# 用法：
#   powershell -File scripts/combo-test.ps1              # 跑完自动清理
#   powershell -File scripts/combo-test.ps1 -Keep        # 保留现场（排查用）
#   powershell -File scripts/combo-test.ps1 -NoColor     # 无颜色输出
#
# 退出码：0 = 全部断言通过；1 = 有断言失败；2 = 环境/ harness 错误。
#
# 依赖：应用已构建（deepseek-desktop.exe）、python3（读 sqlite）、真实网关 API Key
#      （默认从 C:\Users\11518\.dsh\openai-gateway\api-key 读取，可用 -ApiKeyFile 覆盖）。
#
# 场景设计：
#   1. 小压缩窗口（600）→ 几轮长消息必然触发压缩
#   2. 会话 A 连发 3 批清单 + 1 篇长文
#   3. 长文流式期间**排队**一条消息（不切会话）
#   4. 全程不切会话，等所有 run 结束
#   5. 断言：回复无丢失、排队消息归属正确、压缩触发且摘要含关键数据、无跨会话泄漏

[CmdletBinding()]
param(
  [switch]$Keep,
  [switch]$NoColor,
  [string]$TestHome,
  [string]$ApiKeyFile = 'C:\Users\11518\.dsh\openai-gateway\api-key',
  [string]$ExePath = 'D:\tools\db\deepseek-desktop\deepseek-desktop.exe',
  [int]$StartTimeoutSec = 40,
  [int]$RunTimeoutSec = 420,
  [int]$CompactionWindow = 600,
  [int]$CompactionReserve = 200,
  [int]$CompactionKeep = 100
)

$ErrorActionPreference = 'Stop'
$script:Results = @{ Pass = 0; Fail = 0 }

function Write-Ok($m) { if ($NoColor) { Write-Host "  [PASS] $m" } else { Write-Host "  [PASS] $m" -ForegroundColor Green } }
function Write-Bad($m) { if ($NoColor) { Write-Host "  [FAIL] $m" } else { Write-Host "  [FAIL] $m" -ForegroundColor Red } }
function Write-Warn($m) { if ($NoColor) { Write-Host "  [WARN] $m" } else { Write-Host "  [WARN] $m" -ForegroundColor Yellow } }
function Write-Step($m) { Write-Host ""; Write-Host "==> $m" -ForegroundColor Cyan }

function Assert($cond, $name, $detail) {
  if ($cond) { $script:Results.Pass++; Write-Ok $name }
  else { $script:Results.Fail++; Write-Bad "$name —— $detail" }
}

# ─────────────────────────── 环境检查 ───────────────────────────
Write-Step '环境检查'
if (-not (Test-Path $ExePath)) { Write-Bad '找不到应用' "$ExePath 不存在，请先 go build"; exit 2 }
if (-not (Test-Path $ApiKeyFile)) { Write-Bad '找不到 API Key' $ApiKeyFile; exit 2 }
if (-not (Get-Command python -ErrorAction SilentlyContinue)) { Write-Bad '找不到 python' 'DB 校验需要 python3'; exit 2 }
$apiKey = (Get-Content $ApiKeyFile -Raw).Trim()
if ($apiKey.Length -lt 10) { Write-Bad 'API Key 内容异常' "len=$($apiKey.Length)"; exit 2 }
Write-Ok "应用与 API Key 就绪（key len=$($apiKey.Length)）"

if (-not $TestHome) {
  # 默认放工作区内：%TEMP%（C:）的 ACL 在某些机器上不允许子进程创建子目录
  # （实测报 "mkdir ...\sessions: Access is denied"），放 D: 工作区更稳。
  $TestHome = Join-Path $PSScriptRoot ('..\.verify-combo-' + (Get-Date -Format 'yyyyMMdd-HHmmss'))
}
$TestHome = [System.IO.Path]::GetFullPath($TestHome)
$appDir = Join-Path $TestHome 'deepseek-desktop'
$wsDir = Join-Path $TestHome 'workspace'
$dbPath = Join-Path $appDir 'sessions\sessions.db'

# ─────────────────────────── 现场搭建 ───────────────────────────
Write-Step "搭建隔离现场：$TestHome"
if (Test-Path $TestHome) { Remove-Item -LiteralPath $TestHome -Recurse -Force }
New-Item -ItemType Directory -Path $appDir -Force | Out-Null
New-Item -ItemType Directory -Path $wsDir -Force | Out-Null

$cfg = [ordered]@{
  compactionEnabled      = $true
  compactionContextWindow = $CompactionWindow
  compactionReserveTokens = $CompactionReserve
  compactionKeepRecentTokens = $CompactionKeep
  model                  = 'aggregate/deepseek-v4-pro'
  usePiCLI               = $false
  useGateway             = $true
  theme                  = 'dark'
  apiKey                 = $apiKey
  baseURL                = 'https://api.deepseek.com'
  useTools               = $false
  retryEnabled           = $true
  retryMaxAttempts       = 3
  retryBaseDelayMs       = 1000
}
# 必须无 BOM：PS 5.1 的 Set-Content -Encoding UTF8 会写 BOM，
# 而 Go 侧的 config 解析虽然容忍 BOM，这里保持一致免得混淆。
$cfgObj = [ordered]@{}
foreach ($k in $cfg.Keys) { $cfgObj[$k] = $cfg[$k] }
[System.IO.File]::WriteAllText((Join-Path $appDir 'config.json'), ($cfgObj | ConvertTo-Json), (New-Object System.Text.UTF8Encoding $false))

# ─────────────────────────── UIA 工具 ───────────────────────────
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type -AssemblyName System.Windows.Forms
Add-Type -TypeDefinition @'
using System; using System.Runtime.InteropServices; using System.Text;
public class ComboHarness {
  [StructLayout(LayoutKind.Sequential)] public struct RECT { public int L,T,R,B; }
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr h, out RECT r);
  [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint p);
  [DllImport("user32.dll")] public static extern bool EnumWindows(EnumProc cb, IntPtr l);
  [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr h);
  [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetClassName(IntPtr h, StringBuilder sb, int max);
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
  [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr h, int cmd);
  [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
  [DllImport("user32.dll")] public static extern void mouse_event(uint f, uint dx, uint dy, uint d, UIntPtr e);
  public delegate bool EnumProc(IntPtr h, IntPtr l);
  public static IntPtr FindWindow(int pid) {
    IntPtr best = IntPtr.Zero;
    EnumWindows((h, l) => {
      uint p = 0; GetWindowThreadProcessId(h, out p);
      if ((int)p != pid || !IsWindowVisible(h)) return true;
      var sb = new StringBuilder(64); GetClassName(h, sb, 64);
      if (sb.ToString() == "WailsWebviewWindow") { best = h; return false; }
      return true;
    }, IntPtr.Zero);
    return best;
  }
  public static void Click(int x, int y) {
    SetCursorPos(x, y); System.Threading.Thread.Sleep(200);
    mouse_event(2,0,0,0,UIntPtr.Zero); System.Threading.Thread.Sleep(60);
    mouse_event(4,0,0,0,UIntPtr.Zero);
  }
}
'@

$Auto = [System.Windows.Automation.AutomationElement]
$Walker = [System.Windows.Automation.TreeWalker]::ControlViewWalker

function Get-AppWindow([int]$appPid) {
  $cond = New-Object System.Windows.Automation.PropertyCondition($Auto::ProcessIdProperty, $appPid)
  return $Auto::RootElement.FindFirst([System.Windows.Automation.TreeScope]::Children, $cond)
}
function Bring-ToFront([int]$appPid) {
  $h = [ComboHarness]::FindWindow($appPid)
  if ($h -eq [IntPtr]::Zero) { return $false }
  [ComboHarness]::ShowWindow($h, 9) | Out-Null
  [ComboHarness]::SetForegroundWindow($h) | Out-Null
  Start-Sleep -Milliseconds 400
  return $true
}
function Find-Element([int]$appPid, [string]$name, [string]$type) {
  $win = Get-AppWindow $appPid
  if (-not $win) { return $null }
  $script:hit = $null
  $script:hitType = $type
  $script:hitName = $name
  function Walk($el, $d) {
    if ($d -gt 18 -or $script:hit) { return }
    $c = $Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.Name -eq $script:hitName -and $c.Current.ControlType.ProgrammaticName -match $script:hitType) { $script:hit = $c; return }
      Walk $c ($d + 1); $c = $Walker.GetNextSibling($c)
    }
  }
  Walk $win 0
  return $script:hit
}
# 子串匹配版本：提示文案会带动态后缀（如「已排队：…（队列 N）」），
# 精确匹配会漏。断言 UI 文案一律用这个。
function Find-ElementLike([int]$appPid, [string]$substring, [string]$type) {
  $win = Get-AppWindow $appPid
  if (-not $win) { return $null }
  $script:hitLike = $null
  function WalkLike($el, $d) {
    if ($d -gt 18 -or $script:hitLike) { return }
    $c = $Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.Name -like "*$substring*" -and $c.Current.ControlType.ProgrammaticName -match $type) { $script:hitLike = $c; return }
      WalkLike $c ($d + 1); $c = $Walker.GetNextSibling($c)
    }
  }
  WalkLike $win 0
  return $script:hitLike
}
function Find-Composer([int]$appPid) {
  $win = Get-AppWindow $appPid
  if (-not $win) { return $null }
  $script:comp = $null
  function WalkComp($el, $d) {
    if ($d -gt 18 -or $script:comp) { return }
    $c = $Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.ControlType.ProgrammaticName -match 'Edit' -and ($c.Current.Name -like '*输入消息*' -or $c.Current.Name -like '*回复生成中*')) { $script:comp = $c; return }
      WalkComp $c ($d + 1); $c = $Walker.GetNextSibling($c)
    }
  }
  WalkComp $win 0
  return $script:comp
}
function Get-ComposerText([int]$appPid) {
  $c = Find-Composer $appPid
  if (-not $c) { return $null }
  try { return $c.GetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern).Current.Value } catch { return $null }
}
function Type-Message([int]$appPid, [string]$text) {
  # 重试：WebView 在流式重渲染期间 UIA 树可能短暂拿不到 composer，
  # 实测偶发「composer 未找到 / 粘贴失败」。重试比直接判失败更有信息量。
  $lastErr = ''
  for ($attempt = 1; $attempt -le 3; $attempt++) {
    $c = Find-Composer $appPid
    if (-not $c) { $lastErr = "composer 未找到（第 $attempt 次）"; Start-Sleep -Seconds 2; continue }
    $c.SetFocus()
    Start-Sleep -Milliseconds 600
    [System.Windows.Forms.Clipboard]::SetText($text)
    Start-Sleep -Milliseconds 250
    [System.Windows.Forms.SendKeys]::SendWait('^v')
    Start-Sleep -Milliseconds 800
    $v = Get-ComposerText $appPid
    $len = 0; if ($v) { $len = $v.Length }
    if ($len -gt 0) { return $len }
    $lastErr = "粘贴失败（第 $attempt 次，len=$len）"
    Start-Sleep -Seconds 2
  }
  throw $lastErr
}
function Send-Enter([int]$appPid) { [System.Windows.Forms.SendKeys]::SendWait('{ENTER}'); Start-Sleep -Seconds 2 }
function Click-NewChat([int]$appPid) {
  $b = Find-Element $appPid '+ 新建对话' 'Button'
  if (-not $b) { return $false }
  $r = $b.Current.BoundingRectangle
  [ComboHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
  return $true
}
function Wait-NotStreaming([int]$appPid, [int]$timeoutSec) {
  $deadline = (Get-Date).AddSeconds($timeoutSec)
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Seconds 4
    $c = Find-Composer $appPid
    if (-not $c) { continue }
    # 流式中 placeholder 变成「回复生成中…」；据此判断
    if ($c.Current.Name -notlike '*回复生成中*') { return $true }
  }
  return $false
}

# ─────────────────────────── 启动应用 ───────────────────────────
Write-Step '启动应用'
$env:DEEPSEEK_DESKTOP_HOME = $TestHome
$proc = Start-Process -FilePath $ExePath -WorkingDirectory (Split-Path $ExePath -Parent) `
  -PassThru -RedirectStandardOutput (Join-Path $TestHome 'app.out.log') -RedirectStandardError (Join-Path $TestHome 'app.err.log')
$appPid = $proc.Id
Write-Host "  pid=$appPid"

$ready = $false
foreach ($i in 1..($StartTimeoutSec / 4)) {
  Start-Sleep -Seconds 4
  if (Find-Element $appPid '+ 新建对话' 'Button') { $ready = $true; break }
}
if (-not $ready) {
  Write-Bad '应用启动超时' "等待 ${StartTimeoutSec}s 仍未出现主界面"
  if (-not $Keep) { Stop-Process -Id $appPid -Force -ErrorAction SilentlyContinue; Remove-Item $TestHome -Recurse -Force -ErrorAction SilentlyContinue }
  exit 2
}
Bring-ToFront $appPid | Out-Null
Write-Ok "应用就绪（$($StartTimeoutSec - ($StartTimeoutSec % 4))s 内）"

try {
  # ─────────────────────── 场景执行 ───────────────────────
  Write-Step '场景：会话 A 连发 3 批清单'
  Click-NewChat $appPid | Out-Null
  Start-Sleep -Seconds 3
  $batches = @(
    '请记住第一批清单：n1x1, n2x2, n3x3, n4x4, n5x5, n6x6, n7x7, n8x8, n9x9, n10x10, n11x11, n12x12, n13x13, n14x14, n15x15。复述一遍即可。',
    '请记住第二批清单：m1y1, m2y2, m3y3, m4y4, m5y5, m6y6, m7y7, m8y8, m9y9, m10y10, m11y11, m12y12, m13y13, m14y14, m15y15。复述一遍即可。',
    '请记住第三批清单：p1z1, p2z2, p3z3, p4z4, p5z5, p6z6, p7z7, p8z8, p9z9, p10z10, p11z11, p12z12, p13z13, p14z14, p15z15。复述一遍即可。'
  )
  foreach ($b in $batches) {
    Bring-ToFront $appPid | Out-Null
    Type-Message $appPid $b | Out-Null
    Send-Enter $appPid
    Start-Sleep -Seconds 4
  }
  Write-Ok '3 批清单已发送'

  Write-Step '场景：长文流式期间排队一条消息（不切会话）'
  Bring-ToFront $appPid | Out-Null
  Type-Message $appPid 'please write a 1200-word article about consensus protocols.' | Out-Null
  Send-Enter $appPid
  Start-Sleep -Seconds 6
  $composer = Find-Composer $appPid
  $streaming = $false
  if ($composer -and $composer.Current.Name -like '*回复生成中*') { $streaming = $true }
  Assert $streaming '长文进入流式状态' '6 秒后 composer 未显示「回复生成中」'
  if ($streaming) {
    Type-Message $appPid 'QUEUED-COMBO: summarize in one sentence.' | Out-Null
    Send-Enter $appPid
    Start-Sleep -Seconds 2
    $hint = Find-ElementLike $appPid '已排队' 'Text'
    Assert ($hint -ne $null) '排队提示出现' '未找到「已排队：本轮结束后自动发送」'
  } else {
    $script:Results.Fail++; Write-Bad '跳过排队断言' '长文未流式'
  }

  Write-Step "等待全部 run 结束（最长 ${RunTimeoutSec}s）"
  $settled = Wait-NotStreaming $appPid $RunTimeoutSec
  Assert $settled '所有生成完成' "等待 ${RunTimeoutSec}s 后仍在流式"
  Start-Sleep -Seconds 4

  # ─────────────────────── 数据断言 ───────────────────────
  Write-Step '数据库断言'
  if (-not (Test-Path $dbPath)) {
    Assert $false '数据库存在' "$dbPath 不存在"
  } else {
    # 先停应用，保证 WAL 落盘
    Stop-Process -Id $appPid -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 3

    $py = Join-Path $env:TEMP 'dsd-combo-check.py'
    @'
import sqlite3, sys, io, json
sys.stdout = io.TextIOWrapper(sys.stdout.buffer, encoding='utf-8')
c = sqlite3.connect(sys.argv[1])
sessions = [dict(zip(['sid','title','leaf'], r)) for r in c.execute("SELECT substr(id,-6), title, active_leaf_uid FROM sessions")]
msgs = [dict(zip(['sid','role','content','ts'], r)) for r in c.execute(
    "SELECT substr(session_id,-6), role, content, created_at FROM messages WHERE entry_type='message' ORDER BY created_at")]
comp = [dict(zip(['sid','content','tokens_before','first_kept'], r)) for r in c.execute(
    "SELECT substr(session_id,-6), content, tokens_before, first_kept_uid FROM messages WHERE entry_type='compaction'")]
print(json.dumps({'sessions': sessions, 'messages': msgs, 'compaction': comp}, ensure_ascii=False))
'@ | Set-Content -LiteralPath $py -Encoding UTF8
    $json = python $py $dbPath
    $data = $json | ConvertFrom-Json

    # 断言 1：主会话至少 8 条消息（3 批 ×2 + 文章 ×2 + 排队 ×2）
    $mainSid = ($data.sessions | Where-Object { $_.title -notlike '新对话*' -and $_.title } | Select-Object -First 1).sid
    Assert ($mainSid -ne $null) '找到主会话' '没有非空会话'
    $mainMsgs = @($data.messages | Where-Object { $_.sid -eq $mainSid })
    Assert ($mainMsgs.Count -ge 8) '主会话消息完整（≥8 条）' "实际 $($mainMsgs.Count) 条"

    # 断言 2：没有「只有 user 没有 assistant」的悬空轮次
    $userCount = @($mainMsgs | Where-Object { $_.role -eq 'user' }).Count
    $asstCount = @($mainMsgs | Where-Object { $_.role -eq 'assistant' }).Count
    Assert ($asstCount -ge $userCount) '每轮都有助手回复' "user=$userCount assistant=$asstCount"

    # 断言 3：回复长度合理（长文 > 1000，排队回复 > 30）
    $longest = ($mainMsgs | Where-Object { $_.role -eq 'assistant' } | ForEach-Object { $_.content.Length } | Measure-Object -Maximum).Maximum
    Assert ($longest -gt 1000) '长文回复完整（>1000 字符）' "最长回复 $longest"
    $queuedReply = @($mainMsgs | Where-Object { $_.role -eq 'assistant' -and $_.content.Length -lt 400 }).Count
    Assert ($queuedReply -ge 1) '排队消息有简短回复' "未找到短回复"

    # 断言 4：排队消息确实归主会话（不泄漏到别的会话）
    $queuedUser = @($data.messages | Where-Object { $_.content -like '*QUEUED-COMBO*' })
    Assert ($queuedUser.Count -eq 1) '排队消息恰好一条' "实际 $($queuedUser.Count) 条"
    Assert ($queuedUser[0].sid -eq $mainSid) '排队消息归属主会话' "实际在 $($queuedUser[0].sid)，主会话 $mainSid"

    # 断言 5：压缩触发且超阈值（threshold = window - reserve，reserve 经钳制）
    Assert ($data.compaction.Count -ge 1) '压缩被触发' '没有 compaction 条目'
    if ($data.compaction.Count -ge 1) {
      $threshold = $CompactionWindow - [Math]::Min($CompactionReserve, ($CompactionWindow / 4))
      $tb = $data.compaction[0].tokens_before
      Assert ($tb -gt $threshold) "压缩超阈值触发（tokens_before=$tb > $threshold）" "tokens_before=$tb"
      $sum = $data.compaction[0].content
      Assert ($sum -match 'Critical Context') '摘要含 Critical Context 段' '摘要结构不完整'
      Assert ($sum -match 'n1x1') '摘要保留了第一批清单数据' '关键数据丢失'
    }

    # 断言 6：除主会话外没有别的事件泄漏
    $others = @($data.messages | Where-Object { $_.sid -ne $mainSid -and $_.sid })
    Assert ($others.Count -eq 0) '无跨会话泄漏' "其他会话出现 $($others.Count) 条消息"
  }
}
catch {
  $script:Results.Fail++
  Write-Bad '执行异常' $_.Exception.Message
  Write-Host $_.ScriptStackTrace
  try { Stop-Process -Id $appPid -Force -ErrorAction SilentlyContinue } catch {}
}

# ─────────────────────────── 汇总 ───────────────────────────
Write-Step '结果'
Write-Host "  PASS=$($script:Results.Pass)  FAIL=$($script:Results.Fail)"
if (-not $Keep) {
  Write-Host '  清理现场…'
  Remove-Item -LiteralPath $TestHome -Recurse -Force -ErrorAction SilentlyContinue
} else {
  Write-Host "  现场保留：$TestHome"
}
if ($script:Results.Fail -gt 0) { exit 1 }
if ($script:Results.Pass -eq 0) { exit 2 }
exit 0
