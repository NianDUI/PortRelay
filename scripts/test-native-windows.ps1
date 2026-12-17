# Exercise Windows Shell COM shortcuts and the packaged installer without
# touching the user's actual installation, Start Menu, or Startup folder.
param([string]$Package = (Join-Path $PSScriptRoot '..\dist\preview\PortRelay-windows-amd64.zip'))
$ErrorActionPreference = 'Stop'
$work = Join-Path ([IO.Path]::GetTempPath()) ('PortRelay setup ' + [guid]::NewGuid().ToString('N'))
$source = Join-Path $work 'package'
$install = Join-Path $work 'installed'
$menu = Join-Path $work 'menu.lnk'
$boot = Join-Path $work 'startup.lnk'
$login = Join-Path $install 'PortRelay-login.lnk'
$binary = Join-Path $install 'portrelay.exe'
$config = Join-Path $install 'client.json'
function Assert-RelayLink($path, $mode) {
    if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { throw "Missing $mode link" }
    $item = (New-Object -ComObject WScript.Shell).CreateShortcut($path)
    if ($item.TargetPath -ne $binary -or $item.WorkingDirectory -ne $install -or $item.Arguments -ne $mode) {
        throw "Invalid shortcut for $mode"
    }
}
try {
    Expand-Archive -LiteralPath $Package -DestinationPath $source
    $installer = Join-Path $PSScriptRoot 'install-windows.ps1'
    if ((Get-FileHash -LiteralPath $installer).Hash -ne (Get-FileHash -LiteralPath "$source/scripts/install-windows.ps1").Hash) {
        throw 'Installer mismatch. Rebuild the package from this checkout.'
    }
    . $installer
    Install-RelayPackage $source $install $menu $boot -NoStart
    Assert-RelayLink $menu '--desktop'
    Assert-RelayLink $login '--login'
    if (Test-Path -LiteralPath $boot) { throw 'Fresh install enabled login' }
    Copy-Item -LiteralPath $login -Destination $boot
    $custom = '{"web":"127.0.0.1:17019","mode":"client","routes":[]}'
    [IO.File]::WriteAllText($config, $custom)
    $saved = @{}
    foreach ($file in @($menu, $login, $boot, $binary, $config)) {
        $saved[$file] = (Get-FileHash -LiteralPath $file).Hash
    }
    # An invalid image must fail before desktop readiness. No app is launched.
    $candidate = Join-Path $source 'portrelay.exe'
    [IO.File]::WriteAllText($candidate, 'invalid test image')
    $realStarter = (Get-Command Start-RelayDesktop).ScriptBlock
    $script:reachedStartup = $false
    function Start-RelayDesktop($exe, $dest) {
        if ([IO.File]::ReadAllText($exe) -ne 'invalid test image') { throw 'Staged image not installed' }
        $script:reachedStartup = $true
        & $realStarter $exe $dest
    }
    $failed = $false
    try { Install-RelayPackage $source $install $menu $boot }
    catch { if (-not $script:reachedStartup) { throw }; $failed = $true }
    if (-not $failed) { throw 'Invalid image accepted' }
    foreach ($file in $saved.Keys) {
        if ((Get-FileHash -LiteralPath $file).Hash -ne $saved[$file]) { throw "Failed to restore $file" }
    }
    Copy-Item -LiteralPath $binary -Destination $candidate -Force
    Set-Content -LiteralPath $boot -Value 'stale shortcut'
    Install-RelayPackage $source $install $menu $boot -NoStart
    Assert-RelayLink $boot '--login'
    if ([IO.File]::ReadAllText($config) -ne $custom) { throw 'Config changed' }
    Write-Host 'PASS: native desktop and login shortcuts, initial install, rollback and upgrade.'
} finally {
    if (Test-Path -LiteralPath $work) { Remove-Item -LiteralPath $work -Recurse -Force }
}
