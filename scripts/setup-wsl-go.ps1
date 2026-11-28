# 在 WSL 内安装 / 更新 Go 工具链（免 sudo，装到用户目录）。
#
# 用法：
#   pwsh -File scripts/setup-wsl-go.ps1 [-Distro Ubuntu-26.04]
#
# 幂等：已安装且版本可运行就直接返回。
param(
    [string]$Distro = ""
)

$ErrorActionPreference = "Stop"

function Resolve-Distro {
    param([string]$Requested)
    if ($Requested -ne "") { return $Requested }
    $names = & wsl.exe -l -q 2>$null
    foreach ($name in $names) {
        $clean = ($name -replace "`0", "").Trim()
        if ($clean -ne "" -and -not $clean.StartsWith("wsl:")) { return $clean }
    }
    throw "没有检测到 WSL 发行版，请先安装 WSL。"
}

$target = Resolve-Distro -Requested $Distro

$check = @'
set -e
GO="$HOME/.dsh-wsl-shift/toolchain/go/bin/go"
if [ -x "$GO" ]; then "$GO" version; else echo MISSING; fi
'@

$b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($check))
$result = & wsl.exe -d $target -- bash -c "echo $b64 | base64 -d | bash" 2>&1
if ($LASTEXITCODE -ne 0) { throw "无法在 WSL ($target) 内执行命令：$result" }
if (($result -join "`n") -notmatch "MISSING") {
    Write-Host "WSL Go 已就绪：$($result -join ' ')"
    exit 0
}

Write-Host "在 WSL ($target) 内安装 Go 工具链到 ~/.dsh-wsl-shift/toolchain/go ..."

$install = @'
set -euo pipefail
ROOT="$HOME/.dsh-wsl-shift"
mkdir -p "$ROOT/toolchain"
cd "$ROOT/toolchain"
json=$(curl -fsSL --retry 3 --max-time 60 'https://go.dev/dl/?mode=json')
pick() {
  printf '%s' "$json" | python3 -c 'import json,sys
key=sys.argv[1]
d=json.load(sys.stdin)
for r in d:
    if not r.get("stable"): continue
    for f in r["files"]:
        if f["os"]=="linux" and f["arch"]=="amd64" and f["kind"]=="archive":
            print(f[key]); sys.exit(0)
raise SystemExit("no archive")' "$1"
}
FILE=$(pick filename)
SHA=$(pick sha256)
echo "target=$FILE"
curl -fL --retry 3 --max-time 600 -o "$FILE" "https://go.dev/dl/$FILE"
echo "$SHA  $FILE" | sha256sum -c -
rm -rf go
tar -xzf "$FILE"
rm -f "$FILE"
"$ROOT/toolchain/go/bin/go" version
echo DONE
'@

$b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($install))
& wsl.exe -d $target -- bash -c "echo $b64 | base64 -d | bash"
if ($LASTEXITCODE -ne 0) { throw "WSL 内安装 Go 失败。" }
Write-Host "Go 安装完成。"