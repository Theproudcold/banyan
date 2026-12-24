param(
    [ValidatePattern('^[a-zA-Z0-9][a-zA-Z0-9._+-]*$')]
    [string]$Version = 'dev',
    [string]$DesktopBinary,
    [string]$Compiler = 'ISCC.exe',
    [switch]$SmokeTest
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$bin = Join-Path $root 'bin'
if ($Compiler -eq 'ISCC.exe' -and !(Get-Command $Compiler -ErrorAction SilentlyContinue)) {
    $Compiler = @(
        "$env:LOCALAPPDATA\Programs\Inno Setup 6\ISCC.exe"
        "$([Environment]::GetFolderPath('ProgramFilesX86'))\Inno Setup 6\ISCC.exe"
    ) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
    if (!$Compiler) { throw 'Install Inno Setup 6, or specify -Compiler <path to ISCC.exe>.' }
}

if (!$DesktopBinary) {
    & "$PSScriptRoot\build-desktop.ps1" -Target windows -Version $Version
    $DesktopBinary = Join-Path $bin 'banyan-desktop.exe'
}
New-Item -ItemType Directory -Force -Path $bin | Out-Null
$portable = Join-Path $bin 'Banyan-Portable.exe'
if ((Resolve-Path -LiteralPath $DesktopBinary).Path -ne $portable) {
    Copy-Item -LiteralPath $DesktopBinary -Destination $portable -Force
}
$numericVersion = '0.0.0.0'
if ($Version -match '^v?(\d+)\.(\d+)(?:\.(\d+))?(?:\.(\d+))?') {
    $major = [int]$Matches[1]
    $minor = [int]$Matches[2]
    $patch = if ($Matches[3]) { [int]$Matches[3] } else { 0 }
    $build = if ($Matches[4]) { [int]$Matches[4] } else { 0 }
    $numericVersion = "$major.$minor.$patch.$build"
}
$options = @("/DAppVersion=$Version", "/DAppNumericVersion=$numericVersion", "/O$bin")
if ($SmokeTest) { $options += '/DSmokeTest' }
& $Compiler /Q @options "$PSScriptRoot\windows\Banyan.iss"
if ($LASTEXITCODE -ne 0) { throw "ISCC failed with exit code $LASTEXITCODE" }
$name = if ($SmokeTest) { 'Banyan.SetupTest' } else { 'Banyan' }
Get-Item -LiteralPath "$bin\$name-Setup.exe", $portable
