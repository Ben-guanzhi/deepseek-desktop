# scripts/flake-hunt.ps1 —— 抓取偶发测试失败的用例名（可后台长跑）
#
# 背景：ANALYSIS §P25 记录了一次未定位的 `go test` 偶发失败（约 1/90 概率，
# 82s vs 常规 44–53s）。当时没开 -v，没抓到用例名。此脚本把它变成
# 「挂上就不用管」的循环：一旦失败，立刻把用例名、堆栈与完整输出落盘。
#
# 用法：
#   powershell -File scripts/flake-hunt.ps1 -MaxRuns 100     # 最多 100 轮
#   powershell -File scripts/flake-hunt.ps1 -MaxRuns 0      # 无限跑（Ctrl+C 停）
#   powershell -File scripts/flake-hunt.ps1 -Package ./...   # 全部包（默认只跑根包，更快）
#
# 产出：
#   .flake-<时间戳>.txt   失败瞬间的完整 go test -v 输出（含用例名与堆栈）
#   .flake-summary.log    每轮一行汇总（PASS/FAIL + 用例数 + 耗时），供趋势观察
#
# 退出码：0 = 达到轮数上限仍无失败；1 = 抓到失败；2 = 参数/环境错误。

[CmdletBinding()]
param(
  [int]$MaxRuns = 50,
  [string]$Package = '.',
  [string]$OutDir = 'D:\tools\db\deepseek-desktop',
  [switch]$Race
)

$ErrorActionPreference = 'Continue'
# 审计 H 组遗留：本项目不参与父目录 go.work 工作区——不设 GOWORK=off 时
# go test 会因「不在 workspace 模块列表」直接 setup failed（伪失败）。
$env:GOWORK = 'off'
if ($MaxRuns -lt 1) { Write-Host 'MaxRuns 必须 >= 1（0 表示无限，请用 0 之外负数无效）'; exit 2 }

$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$summary = Join-Path $OutDir ".flake-summary.log"
Write-Host "flake-hunt：最多 $MaxRuns 轮（package=$Package race=$Race）"
Write-Host "汇总日志：$summary"

for ($i = 1; $i -le $MaxRuns; $i++) {
  $sw = [System.Diagnostics.Stopwatch]::StartNew()
  $args = @('test', $Package, '-count=1', '-v')
  if ($Race) { $args += '-race' }
  $out = & go @args 2>&1
  $sw.Stop()
  $code = $LASTEXITCODE
  $passN = ($out | Select-String -Pattern '^--- PASS').Count
  $skipN = ($out | Select-String -Pattern '^--- SKIP').Count
  $fails = $out | Select-String -Pattern '^--- FAIL'

  if ($code -ne 0 -or $fails) {
    $dump = Join-Path $OutDir ".flake-$stamp-run$i.txt"
    $out | Set-Content -LiteralPath $dump -Encoding UTF8
    $line = "{0} run {1}: FAILED exit={2} dur={3}s dump={4}" -f (Get-Date -Format 'HH:mm:ss'), $i, $code, [int]$sw.Elapsed.TotalSeconds, $dump
    Add-Content -LiteralPath $summary -Value $line
    Write-Host $line -ForegroundColor Red
    Write-Host '--- 失败用例 ---'
    $fails | ForEach-Object { Write-Host $_.Line }
    Write-Host '--- 关键输出 ---'
    $out | Select-String -Pattern '^\s+\S+\.go:\d+:|panic:|Error Trace|Error:|expected|actual' |
      Select-Object -First 20 | ForEach-Object { Write-Host $_.Line }
    exit 1
  }
  $line = "{0} run {1}: ok pass={2} skip={3} dur={4}s" -f (Get-Date -Format 'HH:mm:ss'), $i, $passN, $skipN, [int]$sw.Elapsed.TotalSeconds
  Add-Content -LiteralPath $summary -Value $line
  Write-Host $line
}
Write-Host "完成 $MaxRuns 轮无失败。"
exit 0
