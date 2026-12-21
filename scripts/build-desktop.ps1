param(
    [ValidateSet('all', 'windows', 'darwin', 'linux', 'windows/amd64', 'darwin/arm64', 'darwin/amd64', 'linux/amd64', 'linux/arm64')]
    [string]$Target = 'all',
    [ValidatePattern('^[a-zA-Z0-9][a-zA-Z0-9._+-]*$')]
    [string]$Version
)

$ErrorActionPreference = 'Stop'
$targets = [ordered]@{
    'windows/amd64' = 'banyan-desktop.exe'
    'darwin/arm64'  = 'banyan-desktop-darwin-arm64'
    'darwin/amd64'  = 'banyan-desktop-darwin-amd64'
    'linux/amd64'   = 'banyan-desktop-linux-amd64'
    'linux/arm64'   = 'banyan-desktop-linux-arm64'
}
$root = Split-Path -Parent $PSScriptRoot
$bin = Join-Path $root 'bin'
New-Item -ItemType Directory -Path $bin -Force | Out-Null

$previousOS, $previousArch, $previousCGO = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
Push-Location (Join-Path $root 'desktop')
try {
    $env:CGO_ENABLED = '0'
    foreach ($platform in $targets.Keys) {
        $osName, $architecture = $platform.Split('/')
        if ($Target -ne 'all' -and $Target -ne $osName -and $Target -ne $platform) {
            continue
        }
        $env:GOOS, $env:GOARCH = $osName, $architecture
        $flags = '-s -w'
        if ($osName -eq 'windows') {
            $flags = '-s -w -H=windowsgui'
        }
        if ($Version) { $flags += " -X banyan/internal/version.Version=$Version" }
        $output = Join-Path $bin $targets[$platform]
        Write-Host "正在构建 $platform"
        go build -trimpath -ldflags $flags -o $output .
        if ($LASTEXITCODE -ne 0) {
            throw "构建失败：$platform（退出码 $LASTEXITCODE）"
        }
        Write-Host "已生成 $output"
    }
}
finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $previousOS, $previousArch, $previousCGO
    Pop-Location
}
