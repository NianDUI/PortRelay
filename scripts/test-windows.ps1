# Run on a Windows x64 desktop with PortRelay closed. No installer or startup changes.
param([string]$Package = (Join-Path $PSScriptRoot '..\dist\preview\PortRelay-windows-amd64.zip'), [switch]$CheckWindow)
$ErrorActionPreference = 'Stop'
if (Get-Process portrelay -ErrorAction SilentlyContinue) {
    throw 'Close PortRelay before running the isolated desktop test.'
}
$work = Join-Path ([IO.Path]::GetTempPath()) ('PortRelay-test-' + [guid]::NewGuid().ToString('N'))
$originalAppData = $env:APPDATA
$ready = $null
$tray = $null
$duplicate = $null
$client = New-Object Net.WebClient
$client.Proxy = $null
function Get-RelayStatus([int]$Previous = 0) {
    for ($i = 0; $i -lt 60; $i++) {
        if ($tray.HasExited) { throw 'Desktop exited before becoming ready.' }
        try {
            $status = $client.DownloadString("$origin/api/menu") | ConvertFrom-Json
            if ($status.pid -gt 0 -and $status.pid -ne $Previous) { return $status }
        } catch { }
        Start-Sleep -Milliseconds 250
    }
    throw 'Core did not respond in time.'
}
function Invoke-RelayControl([string]$Action, [string]$Body) {
    $client.Headers['Origin'] = $origin
    $client.Headers['X-PortRelay'] = 'save'
    $client.Headers['Content-Type'] = 'application/json'
    $null = $client.UploadString("$origin/api/$Action", 'POST', $Body)
}
function Get-RelayWindow {
    Get-Process portrelay -ErrorAction SilentlyContinue | Where-Object {
        $_.Path -eq $exe -and $_.MainWindowHandle -ne 0 -and $_.MainWindowTitle -eq 'PortRelay'
    }
}
function Test-RelayWindow {
    $launch = Start-Process -FilePath $exe -ArgumentList '--desktop' -WorkingDirectory $work -PassThru
    try {
        if (-not $launch.WaitForExit(5000)) { throw 'Activation did not reach the tray.' }
        for ($i = 0; $i -lt 100; $i++) {
            $window = @(Get-RelayWindow)
            if ($window.Count -gt 1) { throw 'Multiple app windows' }
            if ($window.Count -eq 1 -and (Test-Path -LiteralPath "$work/WebView2")) {
                $webView = Get-CimInstance Win32_Process -Filter "ParentProcessId=$($window[0].Id) AND Name='msedgewebview2.exe'"
                if (-not $webView) { Start-Sleep -Milliseconds 200; continue }
                if (-not $window[0].CloseMainWindow() -or -not $window[0].WaitForExit(10000)) {
                    throw 'Window failed to close'
                }
                if ((Get-RelayStatus).pid -ne $after.pid) { throw 'Closing window restarted core' }
                return
            }
            Start-Sleep -Milliseconds 200
        }
        throw 'Native PortRelay window and WebView2 profile not detected.'
    } finally {
        if (-not $launch.HasExited) { $launch.Kill() }
    }
}
try {
    Expand-Archive -LiteralPath $Package -DestinationPath $work
    $exe = Join-Path $work 'portrelay.exe'
    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $port = $listener.LocalEndpoint.Port
    $listener.Stop()
    $origin = "http://127.0.0.1:$port"
    $cfg = Get-Content -LiteralPath (Join-Path $work 'android\assets\client.json') -Encoding UTF8 -Raw | ConvertFrom-Json
    $cfg.web = "127.0.0.1:$port"
    [IO.File]::WriteAllText((Join-Path $work 'client.json'), ($cfg | ConvertTo-Json -Depth 10), [Text.UTF8Encoding]::new($false))
    $env:APPDATA = Join-Path $work 'profile'
    $boot = Join-Path $env:APPDATA 'Microsoft/Windows/Start Menu/Programs/Startup/PortRelay.lnk'
    $login = Join-Path $work 'PortRelay-login.lnk'
    . (Join-Path $PSScriptRoot 'install-windows.ps1')
    New-RelayShortcuts $exe $work (Join-Path $work 'menu.lnk') $login
    $eventName = 'Local\PortRelay.Setup.' + [guid]::NewGuid().ToString('N')
    $ready = [Threading.EventWaitHandle]::new($false, [Threading.EventResetMode]::ManualReset, $eventName)
    $tray = Start-Process -FilePath $exe -ArgumentList @('--login', $eventName) -WorkingDirectory $work -PassThru
    if (-not $ready.WaitOne(35000) -or $tray.HasExited) { throw 'Tray readiness failed' }
    if (@(Get-RelayWindow).Count) { throw 'Silent launch opened a window' }
    $before = Get-RelayStatus
    if (-not $before.forwarding) { throw 'Unexpected fresh installation state.' }
    $duplicate = Start-Process -FilePath $exe -ArgumentList '--login' -WorkingDirectory $work -PassThru
    if (-not $duplicate.WaitForExit(5000)) { throw 'Second instance did not exit.' }
    if ((Get-RelayStatus).pid -ne $before.pid) { throw 'Duplicate launched a new core.' }
    Invoke-RelayControl 'runtime' '{"autoStart":true}'
    if ((Get-FileHash -LiteralPath $boot).Hash -ne (Get-FileHash -LiteralPath $login).Hash) { throw 'Wrong login item' }
    Invoke-RelayControl 'runtime' '{"forwarding":false}'
    if ((Get-RelayStatus).forwarding) { throw 'Pause failed.' }
    Invoke-RelayControl 'restart' '{}'
    $after = Get-RelayStatus -Previous $before.pid
    if ($after.forwarding) { throw 'Restart lost pause state.' }
    if (-not $after.autoStart) { throw 'Restart lost the login preference' }
    Invoke-RelayControl 'runtime' '{"autoStart":false}'
    if (Test-Path -LiteralPath $boot) { throw 'Login item not removed' }
    Invoke-RelayControl 'runtime' '{"forwarding":true}'
    Invoke-RelayControl 'disconnect' '{}'
    if (-not (Get-RelayStatus).forwarding) { throw 'Disconnect disabled forwarding.' }
    if ($CheckWindow) {
        Test-RelayWindow
        Test-RelayWindow
        Write-Host 'PASS: WebView2 window opens, closes and reopens with the same core.'
    }
    Write-Host 'PASS: tray readiness, login toggle, silent launch, duplicate protection, pause, restart, resume and disconnect.'
} finally {
    $env:APPDATA = $originalAppData
    if ($null -ne $ready) { $ready.Dispose() }
    $client.Dispose()
    foreach ($child in @($duplicate, $tray)) {
        if ($null -ne $child -and -not $child.HasExited) {
            $child.Kill()
            $null = $child.WaitForExit(5000)
        }
    }
    if (Test-Path -LiteralPath $work) {
        for ($i = 0; $i -lt 20; $i++) {
            try { Remove-Item -LiteralPath $work -Recurse -Force; break }
            catch { if ($i -eq 19) { throw }; Start-Sleep -Milliseconds 250 }
        }
    }
}
