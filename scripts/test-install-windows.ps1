# Test the actual file transaction in a private directory. Only shell integration
# and the desktop readiness signal are simulated. No login items are installed.
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install-windows.ps1')
$work = Join-Path ([IO.Path]::GetTempPath()) ('portrelay-setup-' + [guid]::NewGuid().ToString('N'))
$package = Join-Path $work 'package'
$install = Join-Path $work 'destination'
$menu = Join-Path $work 'menu.lnk'
$boot = Join-Path $work 'startup.lnk'
function New-RelayShortcuts($exe, $dest, $startMenu, $login) {
    Set-Content -LiteralPath $startMenu -Value "desktop $version"
    Set-Content -LiteralPath $login -Value "login $version"
}
function Start-RelayDesktop($exe, $dest) {
    if ($failStartup) { throw 'Simulated readiness failure' }
}
function Assert-RelayFile($path, $expected) {
    if ((Get-Content -LiteralPath $path -Raw).Trim() -ne $expected) { throw "Unexpected file $path" }
}
function Test-RelayFailure {
    try {
        Install-RelayPackage $package $install $menu $boot
        throw 'Unexpected success'
    } catch {
        if ($_.Exception.Message -ne 'Simulated readiness failure') { throw }
    }
}
try {
    New-Item -ItemType Directory -Force -Path "$package/android/assets" | Out-Null
    Set-Content "$package/android/assets/client.json" '{"web":"127.0.0.1:16380"}'
    $version = 1
    Set-Content "$package/portrelay.exe" 'one'
    Set-Content "$package/LICENSE" 'old license'
    $failStartup = $true
    Test-RelayFailure
    if ((Get-ChildItem -Force $install) -or (Test-Path $menu) -or (Test-Path $boot)) {
        throw 'Fresh rollback incomplete'
    }
    Install-RelayPackage $package $install $menu $boot -NoStart
    if (Test-Path $boot) { throw 'Unexpected login item' }
    Set-Content "$install/client.json" '{"web":"127.0.0.1:16401"}'
    Set-Content $boot 'old startup'
    $version = 2
    Set-Content "$package/portrelay.exe" 'two'
    Set-Content "$package/LICENSE" 'new license'
    Set-Content "$package/THIRD-PARTY-NOTICES.txt" 'new notices'
    Test-RelayFailure
    Assert-RelayFile "$install/portrelay.exe" 'one'
    Assert-RelayFile "$install/LICENSE" 'old license'
    Assert-RelayFile "$install/client.json" '{"web":"127.0.0.1:16401"}'
    Assert-RelayFile $menu 'desktop 1'
    Assert-RelayFile $boot 'old startup'
    Assert-RelayFile "$install/PortRelay-login.lnk" 'login 1'
    if (Test-Path "$install/THIRD-PARTY-NOTICES.txt") { throw 'Notice not rolled back' }
    $failStartup = $false
    Install-RelayPackage $package $install $menu $boot
    Assert-RelayFile "$install/portrelay.exe" 'two'
    Assert-RelayFile "$install/client.json" '{"web":"127.0.0.1:16401"}'
    Assert-RelayFile "$install/LICENSE" 'new license'
    Assert-RelayFile "$install/THIRD-PARTY-NOTICES.txt" 'new notices'
    Assert-RelayFile $boot 'login 2'
    Assert-RelayFile $menu 'desktop 2'
    Write-Host 'PASS: clean install, no-start, upgrade, settings, login state and both rollback cases.'
} finally {
    if (Test-Path -LiteralPath $work) { Remove-Item -LiteralPath $work -Recurse -Force }
}
