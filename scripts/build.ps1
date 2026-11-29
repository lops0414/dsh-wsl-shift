# 构建 dsh-wsl-shift 的三个产物：
#   dist/dsh-wsl-shift-server.exe   Windows HTTP 中转服务
#   dist/libdshhook.so              WSL 侧 LD_PRELOAD 拦截库（c-shared）
#   dist/dsh-wsl-shift-wslagent     WSL 侧事件循环（阶段三，存在时才构建）
#
# 用法：pwsh -File scripts/build.ps1 [-Distro Ubuntu-26.04] [-SkipHook]
param(
    [string]$Distro = "",
    [switch]$SkipHook
)

$ErrorActionPreference = "Stop"
$repo = Split-Path -Parent $PSScriptRoot
$dist = Join-Path $repo "dist"
New-Item -ItemType Directory -Force -Path $dist | Out-Null

Write-Host "== Windows server =="
Push-Location $repo
try {
    & go build -trimpath -ldflags "-s -w" -o (Join-Path $dist "dsh-wsl-shift-server.exe") ./cmd/dsh-wsl-shift-server
    if ($LASTEXITCODE -ne 0) { throw "构建 server 失败" }
} finally {
    Pop-Location
}

if (-not $SkipHook) {
    Write-Host "== WSL hook (.so) =="
    $selfExe = (Get-Process -Id $PID).Path
    $setup = Join-Path $PSScriptRoot "setup-wsl-go.ps1"
    if ($Distro -ne "") {
        & $selfExe -NoProfile -ExecutionPolicy Bypass -File $setup -Distro $Distro
    } else {
        # 空字符串经 -File 传参会整段丢失（Missing an argument），所以干脆不传。
        & $selfExe -NoProfile -ExecutionPolicy Bypass -File $setup
    }
    if ($LASTEXITCODE -ne 0) { throw "准备 WSL Go 工具链失败" }

    $target = $Distro
    if ($target -eq "") {
        $target = (& wsl.exe -l -q 2>$null | ForEach-Object { ($_ -replace "`0", "").Trim() } | Where-Object { $_ -ne "" } | Select-Object -First 1)
    }
    if ($target -eq "") { throw "没有可用的 WSL 发行版" }

    $repoPosix = "/mnt/" + $repo.Substring(0, 1).ToLower() + ($repo.Substring(2) -replace '\\', '/')
    $build = @"
set -e
export PATH="`$HOME/.dsh-wsl-shift/toolchain/go/bin:`$PATH"
export GOFLAGS=-mod=mod
export GOCACHE="`$HOME/.cache/go-build"
export GOTOOLCHAIN=local
cd '$repoPosix'
mkdir -p dist
go build -buildmode=c-shared -ldflags '-s -w' -o dist/libdshhook.so ./cmd/hook
ls -l dist/libdshhook.so
"@
    $b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($build))
    & wsl.exe -d $target -- bash -c "echo $b64 | base64 -d | bash"
    if ($LASTEXITCODE -ne 0) { throw "构建 libdshhook.so 失败" }

    Write-Host "== WSL agent (optional) =="
    $agentDir = Join-Path $repo "cmd/dsh-wsl-shift-wslagent"
    $hasAgent = (Get-ChildItem -Path $agentDir -Filter *.go -ErrorAction SilentlyContinue | Measure-Object).Count -gt 0
    if ($hasAgent) {
        $env:GOOS = "linux"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
        try {
            & go build -trimpath -ldflags "-s -w" -o (Join-Path $dist "dsh-wsl-shift-wslagent") ./cmd/dsh-wsl-shift-wslagent
            if ($LASTEXITCODE -ne 0) { throw "构建 wslagent 失败" }
        } finally {
            Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
        }
    } else {
        Write-Host "（阶段三尚未实现 wslagent，跳过）"
    }
}

Write-Host "== 同步到 plugin/dist（打包安装用） =="
$pluginDist = Join-Path $repo "plugin\dist"
New-Item -ItemType Directory -Force -Path $pluginDist | Out-Null
Get-ChildItem (Join-Path $dist "*.exe"), (Join-Path $dist "*.so") -ErrorAction SilentlyContinue |
    Copy-Item -Destination $pluginDist -Force

Write-Host "== 产物 =="
Get-ChildItem $dist | Select-Object Name, Length | Format-Table -AutoSize