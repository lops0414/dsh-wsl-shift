# e2e 编排：起 Server → 推 .so 进 WSL → 跑 WSL 侧断言 → 停 Server。
#
# 用法：pwsh -File scripts/e2e.ps1 [-Distro Ubuntu-26.04]
param(
    [string]$Distro = ""
)

$ErrorActionPreference = "Stop"
$repo = Split-Path -Parent $PSScriptRoot
$dist = Join-Path $repo "dist"
$serverExe = Join-Path $dist "dsh-wsl-shift-server.exe"
$hookSo = Join-Path $dist "libdshhook.so"
if (-not (Test-Path $serverExe)) { throw "缺少 $serverExe，请先运行 scripts/build.ps1" }
if (-not (Test-Path $hookSo)) { throw "缺少 $hookSo，请先运行 scripts/build.ps1" }

if ($Distro -eq "") {
    $Distro = (& wsl.exe -l -q 2>$null | ForEach-Object { ($_ -replace "`0", "").Trim() } | Where-Object { $_ -ne "" } | Select-Object -First 1)
}
if ($Distro -eq "") { throw "没有可用的 WSL 发行版" }

$stateDir = Join-Path $env:TEMP "dsh-wsl-shift-e2e"
New-Item -ItemType Directory -Force -Path $stateDir | Out-Null
$stateFile = Join-Path $stateDir "server.json"
Remove-Item $stateFile -ErrorAction SilentlyContinue
$logFile = Join-Path $stateDir "server.log"

$token = -join ((1..32) | ForEach-Object { "{0:x}" -f (Get-Random -Maximum 16) })
$proc = Start-Process -FilePath $serverExe `
    -ArgumentList @("--listen", "127.0.0.1:0", "--token", $token, "--state-file", $stateFile, "--log-level", "debug") `
    -PassThru -WindowStyle Hidden -RedirectStandardError $logFile -RedirectStandardOutput "$logFile.out"

try {
    $deadline = (Get-Date).AddSeconds(15)
    while (-not (Test-Path $stateFile)) {
        if ((Get-Date) -gt $deadline) { throw "等待 server 端口回传超时，日志：$logFile" }
        Start-Sleep -Milliseconds 100
    }
    $state = Get-Content $stateFile -Raw | ConvertFrom-Json
    Write-Host "server: 127.0.0.1:$($state.port) pid=$($state.pid)"

    $repoPosix = "/mnt/" + $repo.Substring(0, 1).ToLower() + ($repo.Substring(2) -replace '\\', '/')
    $endpoint = "http://127.0.0.1:$($state.port)"
    $script = @"
set -e
export DSH_SHIFT_ENDPOINT='$endpoint'
export DSH_SHIFT_TOKEN='$token'
mkdir -p "`$HOME/.dsh-wsl-shift/lib"
cp -f '$repoPosix/dist/libdshhook.so' "`$HOME/.dsh-wsl-shift/lib/libdshhook.so"
chmod 700 "`$HOME/.dsh-wsl-shift/lib/libdshhook.so"
umask 077
printf '{"endpoint":"%s","token":"%s","version":1}\n' '$endpoint' '$token' > "`$HOME/.dsh-wsl-shift/config.json"
chmod 600 "`$HOME/.dsh-wsl-shift/config.json"
bash '$repoPosix/scripts/e2e.sh'
"@
    $b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($script))
    & wsl.exe -d $Distro -- bash -c "echo $b64 | base64 -d | bash"
    $code = $LASTEXITCODE
} finally {
    if (-not $proc.HasExited) {
        try { $proc.Kill() } catch {}
    }
    Remove-Item $stateFile -ErrorAction SilentlyContinue
}

if ($code -ne 0) {
    Write-Host "e2e 失败；server 日志尾部："
    Get-Content $logFile -Tail 20 -ErrorAction SilentlyContinue
    exit 1
}
Write-Host "e2e 全部通过。"