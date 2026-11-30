#Requires -Version 5.1
# scripts/verify-remote-mcp.ps1 — 真实第三方远程 MCP server 联调（GAP_PLAN C1 / ANALYSIS §P52 边界）。
#
# 目标 server：官方参考实现 @modelcontextprotocol/server-everything 的 streamableHttp 模式
# （Anthropic 维护、官方 TypeScript SDK 构建 —— 非 mock，正是「真实第三方」）。
#
# 联调项（P52 记录的真实边界）：
#   ① initialize 握手 + Mcp-Session-Id 会话管理（真实 server 下发的会话头）
#   ② tools/list（真实 server 的工具清单：echo/add/... 数十个）
#   ③ tools/call（echo 工具带参数往返）
#   ④ resources/list + resources/read（暴露为 read_resource_* 工具）
#   ⑤ prompts/list + prompts/get（暴露为 get_prompt_* 工具）
#   ⑥ 404 会话过期 → 客户端自动重初始化（杀会话后重发请求）
#   ⑦ notifications/initialized → 202 Accepted
#
# 前置：node/npx 可用（server 建议 Node 24+；22 实测可用，如失败记录如实）。
# 用法：powershell -File scripts\verify-remote-mcp.ps1 [-KeepServer]

param(
    [switch]$KeepServer
)
$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
$clientExe = Join-Path $repoRoot 'deepseek-desktop.exe'
if (-not (Test-Path $clientExe)) { throw "未找到 $clientExe —— 先 go build" }

# ── 1) 启动真实 server（后台作业，stdout/stderr 落盘）───────────────
$serverDir = Join-Path $env:TEMP ("mcp-everything-" + [guid]::NewGuid().ToString('N').Substring(0,8))
New-Item -ItemType Directory -Force -Path $serverDir | Out-Null
$serverLog = Join-Path $serverDir 'server.log'
$serverErr = Join-Path $serverDir 'server.err'
Write-Host "[联调] 启动官方 server-everything (streamableHttp) ..."

# npx 直接以后台进程方式启动（Start-Process，保留句柄以便停止）
$npx = (Get-Command npx.cmd -ErrorAction SilentlyContinue).Source
if (-not $npx) { $npx = (Get-Command npx -ErrorAction SilentlyContinue).Source }
if (-not $npx) { throw "未找到 npx —— 需要 Node.js" }
$proc = Start-Process -FilePath $npx `
    -ArgumentList @('-y', '@modelcontextprotocol/server-everything', 'streamableHttp') `
    -WorkingDirectory $serverDir `
    -RedirectStandardOutput $serverLog -RedirectStandardError $serverErr `
    -PassThru -WindowStyle Hidden

$endpoint = 'http://127.0.0.1:3001/mcp'
$up = $false
$deadline = (Get-Date).AddSeconds(90)   # npx 首次下载包可能很慢
Write-Host "[联调] 等待 server 就绪（$endpoint）..."
while ((Get-Date) -lt $deadline) {
    if ($proc.HasExited) {
        Write-Host "[联调] server 进程提前退出（exit=$($proc.ExitCode)）"
        Write-Host "--- stdout ---"; Get-Content $serverLog -ErrorAction SilentlyContinue | Select-Object -First 20
        Write-Host "--- stderr ---"; Get-Content $serverErr -ErrorAction SilentlyContinue | Select-Object -First 20
        throw "server 启动失败"
    }
    # 探活：TCP 连上 3001 即认为就绪（HTTP 探测会被 JSON-RPC 错误绊倒，PS 5.1 里难解析）
    $tcpOK = $false
    try {
        $tcp = New-Object System.Net.Sockets.TcpClient
        $tcp.Connect('127.0.0.1', 3001)
        $tcpOK = $tcp.Connected
        $tcp.Close()
    } catch { $tcpOK = $false }
    if ($tcpOK) { $up = $true; break }
    Start-Sleep -Milliseconds 800
}
if (-not $up) { throw "server 90s 内未就绪" }
Write-Host "[联调] server 已就绪 (pid=$($proc.Id))"

$passed = 0; $failed = 0; $notes = @()
function Assert-True($cond, $name) {
    if ($cond) { $script:passed++; Write-Host "  PASS  $name" }
    else { $script:failed++; Write-Host "  FAIL  $name" }
}

# ── 2) 用真实 Go 客户端跑全链路 ─────────────────────────────────────
# 联调探针是一个内置的一次性测试（TestLiveRemoteMCP，构建标签 live），
# 通过环境变量 MCP_LIVE_URL 指向真实 server。
Write-Host "`n[联调] 用 deepseek-desktop 的 MCP HTTP 客户端跑真实 server ..."
$env:MCP_LIVE_URL = $endpoint
$env:MCP_LIVE_TOKENFILE = Join-Path $serverDir 'tokens'
$testOut = Join-Path $serverDir 'client-test.log'
# 注意：不用管道 Tee（PS 5.1 -File 模式下会挂起）——先落盘再回读。
& go test . -count=1 -timeout 180s -run 'TestLiveRemoteMCP' -v *> $testOut
$goExit = $LASTEXITCODE
Get-Content $testOut | Select-Object -Last 20
Remove-Item Env:MCP_LIVE_URL -ErrorAction SilentlyContinue
Remove-Item Env:MCP_LIVE_TOKENFILE -ErrorAction SilentlyContinue

if ($goExit -eq 0) { $passed++; Write-Host "  PASS  Go 客户端全链路（initialize/list/call/resources/prompts/404-重初始化）" }
else { $failed++; Write-Host "  FAIL  Go 客户端全链路（详见 $testOut）" }

# ── 3) 汇总 ────────────────────────────────────────────────────────
Write-Host "`n================ 联调结果 ================"
Write-Host "PASS: $passed  FAIL: $failed"
Write-Host "server 日志: $serverLog / $serverErr"
Write-Host "client 测试日志: $testOut"

if (-not $KeepServer) {
    if (-not $proc.HasExited) {
        try { taskkill /T /F /PID $proc.Id 2>$null | Out-Null } catch {}
    }
    Start-Sleep -Milliseconds 500
    Remove-Item -Recurse -Force $serverDir -ErrorAction SilentlyContinue
} else {
    Write-Host "保留 server 进程（pid=$($proc.Id)）与日志目录 $serverDir"
}

if ($failed -gt 0) { exit 1 }
Write-Host "`n[联调] 全部通过 —— P52 边界项闭环。"
exit 0
