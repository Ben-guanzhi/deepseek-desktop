# scripts/lib/ui-harness.ps1 —— UI 自动化与断言的公共工具
#
# 由 scripts/*.ps1 通过 `. $PSScriptRoot\lib\ui-harness.ps1` 引入。
# 各测试脚本不应各自复制这些 helper（复制粘贴会让修复只落在一处）。
#
# 依赖：.NET UIAutomationClient/Types、System.Windows.Forms、python3（读 sqlite）。
# 平台：Windows（Wails WebView2）。

$script:Results = @{ Pass = 0; Fail = 0 }

function Write-Ok([string]$m) { $script:Results.Pass++; Write-Host "  [PASS] $m" -ForegroundColor Green }
function Write-Bad([string]$m) { $script:Results.Fail++; Write-Host "  [FAIL] $m" -ForegroundColor Red }
function Write-Warn([string]$m) { Write-Host "  [WARN] $m" -ForegroundColor Yellow }
function Write-Step([string]$m) { Write-Host ""; Write-Host "==> $m" -ForegroundColor Cyan }

function Assert-True([bool]$cond, [string]$name, [string]$detail) {
  if ($cond) { Write-Ok $name } else { Write-Bad "$name —— $detail" }
}

Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type -AssemblyName System.Windows.Forms
Add-Type -TypeDefinition @'
using System; using System.Runtime.InteropServices; using System.Text;
public class UiHarness {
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

$script:Auto = [System.Windows.Automation.AutomationElement]
$script:Walker = [System.Windows.Automation.TreeWalker]::ControlViewWalker

function Get-AppWindow([int]$appPid) {
  $cond = New-Object System.Windows.Automation.PropertyCondition($script:Auto::ProcessIdProperty, $appPid)
  return $script:Auto::RootElement.FindFirst([System.Windows.Automation.TreeScope]::Children, $cond)
}
function Bring-ToFront([int]$appPid) {
  $h = [UiHarness]::FindWindow($appPid)
  if ($h -eq [IntPtr]::Zero) { return $false }
  [UiHarness]::ShowWindow($h, 9) | Out-Null
  [UiHarness]::SetForegroundWindow($h) | Out-Null
  Start-Sleep -Milliseconds 400
  return $true
}

# Find-Element：精确匹配 name + ControlType 正则。
function Find-Element([int]$appPid, [string]$name, [string]$type) {
  $win = Get-AppWindow $appPid
  if (-not $win) { return $null }
  $script:hit = $null; $script:hitType = $type; $script:hitName = $name
  function Walk($el, $d) {
    if ($d -gt 18 -or $script:hit) { return }
    $c = $script:Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.Name -eq $script:hitName -and $c.Current.ControlType.ProgrammaticName -match $script:hitType) { $script:hit = $c; return }
      Walk $c ($d + 1); $c = $script:Walker.GetNextSibling($c)
    }
  }
  Walk $win 0
  return $script:hit
}

# Find-ElementLike：子串匹配。UI 文案常带动态后缀（如「已排队：…（队列 N）」），
# 断言一律用这个，否则精确匹配永远为假。
function Find-ElementLike([int]$appPid, [string]$substring, [string]$type) {
  $win = Get-AppWindow $appPid
  if (-not $win) { return $null }
  $script:hitLike = $null
  function WalkLike($el, $d) {
    if ($d -gt 18 -or $script:hitLike) { return }
    $c = $script:Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.Name -like "*$substring*" -and $c.Current.ControlType.ProgrammaticName -match $type) { $script:hitLike = $c; return }
      WalkLike $c ($d + 1); $c = $script:Walker.GetNextSibling($c)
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
    $c = $script:Walker.GetFirstChild($el)
    while ($null -ne $c) {
      if ($c.Current.ControlType.ProgrammaticName -match 'Edit' -and ($c.Current.Name -like '*输入消息*' -or $c.Current.Name -like '*回复生成中*')) { $script:comp = $c; return }
      WalkComp $c ($d + 1); $c = $script:Walker.GetNextSibling($c)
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

# Type-Message：剪贴板粘贴（SendKeys 直打中文会被 IME 弄乱）。
# 内置重试：WebView 流式重渲染期间 UIA 树偶发拿不到 composer。
function Type-Message([int]$appPid, [string]$text) {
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
function Send-Enter { [System.Windows.Forms.SendKeys]::SendWait('{ENTER}'); Start-Sleep -Seconds 2 }
function Click-NewChat([int]$appPid) {
  $b = Find-Element $appPid '+ 新建对话' 'Button'
  if (-not $b) { return $false }
  $r = $b.Current.BoundingRectangle
  [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
  return $true
}

# Wait-For-Assistant：轮询 DB 直到指定会话出现新的助手回复（或超时）。
#
# 为什么必须轮询而不是 sleep：真实模型一轮要 60–120s，固定 sleep 必然
# 要么等不够（断言读到旧状态、误报失败），要么白等（测试变慢）。
function Wait-For-Assistant([string]$dbPath, [string]$sidSuffix, [int]$timeoutSec, [int]$pollSec = 5) {
  $deadline = (Get-Date).AddSeconds($timeoutSec)
  $before = 0
  try {
    $rows = Read-Db $dbPath "SELECT COUNT(*) AS n FROM messages WHERE entry_type='message' AND role='assistant' AND session_id LIKE '%$sidSuffix'"
    if ($rows -and $rows[0].n) { $before = [int]$rows[0].n }
  } catch { }
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Seconds $pollSec
    try {
      $rows = Read-Db $dbPath "SELECT COUNT(*) AS n FROM messages WHERE entry_type='message' AND role='assistant' AND session_id LIKE '%$sidSuffix'"
      if ($rows -and $rows[0].n -and [int]$rows[0].n -gt $before) { return $true }
    } catch { }
  }
  return $false
}

# Read-Db：把会话/条目导出为 JSON（python 读 sqlite，避免在 PS 里重复实现）。
function Read-Db([string]$dbPath, [string]$query) {
  $py = Join-Path $env:TEMP 'dsd-harness-db.py'
  @'
import sqlite3, sys, io, json
sys.stdout = io.TextIOWrapper(sys.stdout.buffer, encoding='utf-8')
c = sqlite3.connect(sys.argv[1])
c.row_factory = sqlite3.Row
rows = [dict(r) for r in c.execute(sys.argv[2])]
print(json.dumps(rows, ensure_ascii=False))
'@ | Set-Content -LiteralPath $py -Encoding UTF8
  $json = python $py $dbPath $query 2>$null
  if (-not $json) { return @() }
  return @($json | ConvertFrom-Json)
}

# Start-TestApp：搭隔离现场并启动应用，返回 @{Pid; Home; DbPath}
function Start-TestApp([string]$testHome, [hashtable]$config, [string]$apiKey, [int]$timeoutSec) {
  if (Test-Path $testHome) { Remove-Item -LiteralPath $testHome -Recurse -Force }
  $appDir = Join-Path $testHome 'deepseek-desktop'
  $wsDir = Join-Path $testHome 'workspace'
  New-Item -ItemType Directory -Path $appDir -Force | Out-Null
  New-Item -ItemType Directory -Path $wsDir -Force | Out-Null
  $cfgObj = [ordered]@{}
  foreach ($k in $config.Keys) { $cfgObj[$k] = $config[$k] }
  [System.IO.File]::WriteAllText((Join-Path $appDir 'config.json'), ($cfgObj | ConvertTo-Json), (New-Object System.Text.UTF8Encoding $false))
  $env:DEEPSEEK_DESKTOP_HOME = $testHome
  $proc = Start-Process -FilePath 'D:\tools\db\deepseek-desktop\deepseek-desktop.exe' `
    -WorkingDirectory 'D:\tools\db\deepseek-desktop' -PassThru `
    -RedirectStandardOutput (Join-Path $testHome 'app.out.log') -RedirectStandardError (Join-Path $testHome 'app.err.log')
  $dbPath = Join-Path $appDir 'sessions\sessions.db'
  $ready = $false
  foreach ($i in 1..([int]($timeoutSec / 4))) {
    Start-Sleep -Seconds 4
    if (Find-Element $proc.Id '+ 新建对话' 'Button') { $ready = $true; break }
  }
  if (-not $ready) { throw "应用启动超时（${timeoutSec}s）" }
  Bring-ToFront $proc.Id | Out-Null
  return @{ Pid = $proc.Id; Home = $testHome; DbPath = $dbPath; WsDir = $wsDir }
}
