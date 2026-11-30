# scripts/branch-test.ps1 —— /clone 与 LLM 分支说明的实机验证（可重复执行）
#
# 用法：
#   powershell -File scripts/branch-test.ps1            # 跑完自动清理
#   powershell -File scripts/branch-test.ps1 -Keep      # 保留现场
#
# 退出码：0 全过 / 1 有失败 / 2 环境或 harness 错误。
#
# 验证目标（对齐 Pi）：
#   1. /clone：复制**当前活动分支**（root → 当前叶子）到新会话，新 uid
#   2. /fork ：从指定叶子复制（与 clone 同构，叶子由用户指定）
#   3. branch summary：LLM 为分支生成说明，落库为 branch_summary 条目，
#      且**只在被标注分支被激活时**注入模型上下文

[CmdletBinding()]
param(
  [switch]$Keep,
  [string]$TestHome,
  [string]$ApiKeyFile = 'C:\Users\11518\.dsh\openai-gateway\api-key',
  [int]$StartTimeoutSec = 40,
  [int]$RunTimeoutSec = 300
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'lib\ui-harness.ps1')

if (-not (Test-Path $ApiKeyFile)) { Write-Bad '找不到 API Key' $ApiKeyFile; exit 2 }
if (-not (Get-Command python -ErrorAction SilentlyContinue)) { Write-Bad '找不到 python' ''; exit 2 }
$apiKey = (Get-Content $ApiKeyFile -Raw).Trim()
if (-not $TestHome) { $TestHome = Join-Path $PSScriptRoot ('..\.verify-branch-' + (Get-Date -Format 'yyyyMMdd-HHmmss')) }
$TestHome = [System.IO.Path]::GetFullPath($TestHome)

Write-Step '环境检查'
Write-Ok "API Key 就绪（len=$($apiKey.Length)）"

$app = $null
try {
  Write-Step '启动隔离现场'
  $config = @{
    compactionEnabled = $false
    model             = 'aggregate/deepseek-v4-pro'
    usePiCLI          = $false
    useGateway        = $true
    theme             = 'dark'
    apiKey            = $apiKey
    baseURL           = 'https://api.deepseek.com'
    useTools          = $false
  }
  $app = Start-TestApp $TestHome $config $apiKey $StartTimeoutSec
  $appPid = $app.Pid
  Write-Ok "应用就绪 pid=$appPid"

  # 首次启动会自建一个空会话；再建一个用于本测试
  Click-NewChat $appPid | Out-Null
  Start-Sleep -Seconds 3
  $db = $app.DbPath

  Write-Step '场景：连发 2 轮，构造可摘要的分支内容'
  $msgs = @(
    '我们在做一个分布式键值存储。先讨论一致性与可用性的取舍，请给出你的建议。',
    '好的，就按最终一致性做。现在说说数据分片策略。'
  )
  foreach ($m in $msgs) {
    Bring-ToFront $appPid | Out-Null
    Type-Message $appPid $m | Out-Null
    Send-Enter
    # 轮询等回复，而不是固定 sleep（真实模型一轮 60–120s）
    $got = Wait-For-Assistant $db ([regex]::Escape($mainSid)) $RunTimeoutSec
    if (-not $got) { Write-Warn "一轮未在 ${RunTimeoutSec}s 内收到回复，继续下一条" }
  }
  # 再确认一次全部落盘（前面的 $mainSid 是发送前查的，这里重新取）
  $sessions = Read-Db $db "SELECT substr(id,-6) AS sid, title FROM sessions ORDER BY created_at"
  $main = $sessions | Where-Object { $_.title -and $_.title -ne '新对话' } | Select-Object -Last 1
  $mainSid = $main.sid
  $messages = Read-Db $db "SELECT substr(session_id,-6) AS sid, role, content FROM messages WHERE entry_type='message' ORDER BY created_at"
  $mainMsgs = @($messages | Where-Object { $_.sid -eq $mainSid })
  Assert-True ($mainMsgs.Count -ge 4) '主会话有 4 条消息（2 轮）' "实际 $($mainMsgs.Count)"

  # ── /clone ──────────────────────────────────────────────
  Write-Step '验证 /clone：复制当前活动分支到新会话'
  Bring-ToFront $appPid | Out-Null
  $branchBtn = Find-Element $appPid '会话分支' 'Button'
  Assert-True ($branchBtn -ne $null) '分支面板入口存在' '找不到顶栏「会话分支」按钮'
  if ($branchBtn) {
    $r = $branchBtn.Current.BoundingRectangle
    [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
    Start-Sleep -Seconds 3
  }
  $cloneBtn = Find-Element $appPid '克隆当前分支' 'Button'
  Assert-True ($cloneBtn -ne $null) '面板有「克隆当前分支」按钮' '未找到'
  if ($cloneBtn) {
    $r = $cloneBtn.Current.BoundingRectangle
    [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
    Start-Sleep -Seconds 4
  }
  $after = Read-Db $db "SELECT substr(id,-6) AS sid, title FROM sessions ORDER BY created_at"
  # 注意：CloneSession **不改标题**（只有 ForkSession 加 "(fork)" 后缀），
  # 所以不能按标题找克隆——按「非主会话且消息数与主会话一致」找。
  $others = @($after | Where-Object { $_.sid -ne $mainSid })
  $cloneOk = $false
  foreach ($o in $others) {
    $n = @((Read-Db $db "SELECT substr(session_id,-6) AS sid FROM messages WHERE entry_type='message' AND session_id LIKE '%$($o.sid)'")).Count
    if ($n -eq $mainMsgs.Count -and $n -gt 0) { $cloneOk = $true; $clonedSid = $o.sid; break }
  }
  Assert-True ($others.Count -ge 1) '克隆产生新会话' "实际 $($others.Count) 个其它会话"
  Assert-True $cloneOk '克隆会话消息数与原会话一致' "未找到消息数=$($mainMsgs.Count) 的克隆会话"
  if ($cloneOk) {
    $raw = (Read-Db $db "SELECT uid FROM messages WHERE session_id LIKE '%$clonedSid' LIMIT 1")[0].uid
    $mainRaw = (Read-Db $db "SELECT uid FROM messages WHERE session_id LIKE '%$mainSid' LIMIT 1")[0].uid
    Assert-True ($raw -ne $mainRaw) '克隆条目使用新 uid' '复用了原 uid'
  }

  # ── LLM 分支说明 ────────────────────────────────────────
  Write-Step '验证 branch summary：LLM 生成说明并落库'
  # 回到主会话
  Bring-ToFront $appPid | Out-Null
  $mainRow = Find-ElementLike $appPid ([regex]::Escape($main.title.Substring(0, [Math]::Min(12, $main.title.Length)))) 'Text'
  if ($mainRow) {
    $r = $mainRow.Current.BoundingRectangle
    [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
    Start-Sleep -Seconds 3
  }
  $branchBtn2 = Find-Element $appPid '会话分支' 'Button'
  if ($branchBtn2) {
    $r = $branchBtn2.Current.BoundingRectangle
    [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
    Start-Sleep -Seconds 3
  }
  # 对当前叶子（最后一个节点）生成说明。
  # 网关会**间歇性**回 401（同一 key 时好时坏，实测多次），因此按钮要点到
  # 成功为止：先点一次，轮询 DB；超时未落库就再点，最多 3 次。
  $sumOk = $false
  $lastLen = 0
  for ($attempt = 1; $attempt -le 3 -and -not $sumOk; $attempt++) {
    $sumBtn = Find-Element $appPid '生成分支说明' 'Button'
    if (-not $sumBtn) { Write-Warn "第 $attempt 次：找不到「生成分支说明」按钮"; continue }
    $r = $sumBtn.Current.BoundingRectangle
    [UiHarness]::Click([int]($r.X + $r.Width / 2), [int]($r.Y + $r.Height / 2))
    Write-Host "    第 $attempt 次点击「生成分支说明」"
    $deadline = (Get-Date).AddSeconds(90)
    while ((Get-Date) -lt $deadline) {
      Start-Sleep -Seconds 5
      $rows = Read-Db $db "SELECT content FROM messages WHERE entry_type='branch_summary' ORDER BY created_at DESC LIMIT 1"
      if ($rows -and $rows.Count -gt 0 -and $rows[0].content) { $sumOk = $true; $lastLen = $rows[0].content.Length; break }
    }
  }
  Assert-True $sumOk 'branch_summary 落库' '点击 3 次后仍无 branch_summary 条目（可能是网关 401 或按钮未触发）'
  if ($sumOk) {
    $sum = (Read-Db $db "SELECT content FROM messages WHERE entry_type='branch_summary' ORDER BY created_at DESC LIMIT 1")[0].content
    Write-Host "    摘要内容：$sum"
    Assert-True ($sum.Length -ge 20) '摘要有实质内容' "len=$($sum.Length)"
    Assert-True ($sum -match '一致性|分片|键值|目标') '摘要抓住了分支主题' '摘要与分支内容无关'
  }
}
catch {
  $script:Results.Fail++
  Write-Bad '执行异常' $_.Exception.Message
  Write-Host $_.ScriptStackTrace
}
finally {
  if ($app) {
    Write-Step '结果'
    Write-Host "  PASS=$($script:Results.Pass)  FAIL=$($script:Results.Fail)"
    try { Stop-Process -Id $app.Pid -Force -ErrorAction SilentlyContinue } catch {}
    if (-not $Keep) { Remove-Item -LiteralPath $TestHome -Recurse -Force -ErrorAction SilentlyContinue }
    else { Write-Host "  现场保留：$TestHome" }
  }
}
if ($script:Results.Fail -gt 0) { exit 1 }
if ($script:Results.Pass -eq 0) { exit 2 }
exit 0
