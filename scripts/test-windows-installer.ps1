param(
    [Parameter(Mandatory)][string]$Version,
    [string]$ExpectedHash
)

$ErrorActionPreference = 'Stop'
$name = 'Banyan.SetupTest'
$bin = Join-Path (Split-Path -Parent $PSScriptRoot) 'bin'
$setup = Join-Path $bin "$name-Setup.exe"
if (!$ExpectedHash) { $ExpectedHash = (Get-FileHash "$bin\Banyan-Portable.exe").Hash }
$app = Join-Path $env:LOCALAPPDATA 'Programs\Banyan Setup Test'
$exe = "$app\Banyan.exe"
$profileDir = Join-Path $env:APPDATA $name
$menu = Join-Path ([Environment]::GetFolderPath('Programs')) "$name.lnk"
$desktop = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) "$name.lnk"
$uninstallKey = "HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\$name.Desktop_is1"
$run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$loginArgs = ' --login --config "C:\Custom Folder\banyan.json"'

function Invoke-SetupTestProcess([string]$File, [string]$Options) {
    $process = Start-Process -FilePath $File -WindowStyle Hidden -Wait -PassThru -ArgumentList (
        "/VERYSILENT /NORESTART /SUPPRESSMSGBOXES $Options"
    )
    if ($process.ExitCode) { throw "$File returned $($process.ExitCode)" }
}

function Get-TestLogin {
    if (Test-Path -LiteralPath $run) { (Get-Item -LiteralPath $run).GetValue($name) }
}

foreach ($path in $app, $profileDir, $menu, $desktop, $uninstallKey) {
    if (Test-Path -LiteralPath $path) { throw "Test path already in use: $path" }
}
if ($null -ne (Get-TestLogin)) { throw 'Test login value already in use' }
try {
    New-Item -ItemType Directory -Path $profileDir | Out-Null
    Set-Content -LiteralPath "$profileDir\banyan.json" -Value 'keep-core'
    Set-Content -LiteralPath "$profileDir\desktop.json" -Value 'keep-desktop'
    if (!(Test-Path -LiteralPath $run)) { New-Item -Path $run | Out-Null }
    Set-ItemProperty -LiteralPath $run -Name $name -Value ('"C:\Old Folder\Banyan-Portable.exe"' + $loginArgs)
    $installLog = Join-Path $bin 'setup-test.log'
    Invoke-SetupTestProcess $setup ('/DIR="' + $app + '" /TASKS=desktopicon /LOG="' + $installLog + '"')
    $label = Select-String -LiteralPath $installLog -Pattern 'BanyanDiskSpaceLabel=(.*)' |
        Select-Object -First 1
    if (!$label -or $label.Matches[0].Groups[1].Value -notmatch '\d+(?:[.,]\d+)? (?:MB|GB)\b' -or
        $label.Line -match '%\d|\[(?:mb|gb)\]') {
        throw "Missing or unexpanded disk space label: $label"
    }
    Write-Host $label.Matches[0].Groups[1].Value
    if ((Get-FileHash $exe).Hash -ne $ExpectedHash) { throw 'Installed file differs from portable' }
    if ((Get-TestLogin) -ne ('"' + $exe + '"' + $loginArgs)) { throw 'Login migration failed' }
    if ((Get-ItemPropertyValue $uninstallKey DisplayVersion) -ne $Version) { throw 'Wrong installed version' }
    foreach ($path in $menu, $desktop) {
        if (!(Test-Path -LiteralPath $path)) { throw "Missing shortcut: $path" }
    }
    Write-Host 'Install, shortcuts, registration and login migration passed'

    # Model an older unversioned Go binary and upgrade without repeating /DIR.
    Set-Content -LiteralPath $exe -Value 'old'
    Invoke-SetupTestProcess $setup ''
    if ((Get-FileHash $exe).Hash -ne $ExpectedHash) { throw 'In-place upgrade failed' }
    Invoke-SetupTestProcess "$app\unins000.exe" ''
    foreach ($path in $exe, $menu, $desktop, $uninstallKey) {
        if (Test-Path -LiteralPath $path) { throw "Uninstall left behind: $path" }
    }
    if ($null -ne (Get-TestLogin)) { throw 'Orphan login entry' }
    if ((Get-Content "$profileDir\banyan.json") -ne 'keep-core' -or
        (Get-Content "$profileDir\desktop.json") -ne 'keep-desktop') { throw 'Profile changed' }
    Write-Host 'Upgrade, silent uninstall and config retention passed'

    Invoke-SetupTestProcess $setup ('/DIR="' + $app + '" /TASKS=""')
    if ((Test-Path -LiteralPath $desktop) -or $null -ne (Get-TestLogin)) {
        throw 'Unexpected desktop shortcut or automatic login'
    }
    $otherLogin = '"C:\Other Folder\Banyan-Portable.exe"' + $loginArgs
    Set-ItemProperty -LiteralPath $run -Name $name -Value $otherLogin
    Invoke-SetupTestProcess "$app\unins000.exe" ''
    if ((Get-TestLogin) -ne $otherLogin) { throw 'Uninstaller removed another copy''s login entry' }
    Write-Host 'Optional shortcut and independent portable login passed'
} finally {
    if (Test-Path "$app\unins000.exe") { Invoke-SetupTestProcess "$app\unins000.exe" '' }
    Remove-ItemProperty -LiteralPath $run -Name $name -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath "$profileDir\banyan.json", "$profileDir\desktop.json" -ErrorAction SilentlyContinue
    if (Test-Path -LiteralPath $profileDir) { [IO.Directory]::Delete($profileDir) }
}
