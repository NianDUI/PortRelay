# Run on a Windows x64 desktop with PortRelay closed. No installer or startup changes.
param([string]$Package = (Join-Path $PSScriptRoot '..\dist\preview\PortRelay-windows-amd64.zip'))
$ErrorActionPreference = 'Stop'
if (Get-Process portrelay -ErrorAction SilentlyContinue) {
    throw 'Close PortRelay before running the isolated desktop test.'
}
$work = Join-Path ([IO.Path]::GetTempPath()) ('PortRelay-test-' + [guid]::NewGuid().ToString('N'))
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
    $tray = Start-Process -FilePath $exe -ArgumentList '--login' -WorkingDirectory $work -PassThru
    $before = Get-RelayStatus
    if (-not $before.forwarding) { throw 'Unexpected fresh installation state.' }
    $duplicate = Start-Process -FilePath $exe -ArgumentList '--login' -WorkingDirectory $work -PassThru
    if (-not $duplicate.WaitForExit(5000)) { throw 'Second instance did not exit.' }
    if ((Get-RelayStatus).pid -ne $before.pid) { throw 'Duplicate launched a new core.' }
    Invoke-RelayControl 'runtime' '{"forwarding":false}'
    if ((Get-RelayStatus).forwarding) { throw 'Pause failed.' }
    Invoke-RelayControl 'restart' '{}'
    $after = Get-RelayStatus -Previous $before.pid
    if ($after.forwarding) { throw 'Restart lost pause state.' }
    Invoke-RelayControl 'runtime' '{"forwarding":true}'
    Invoke-RelayControl 'disconnect' '{}'
    if (-not (Get-RelayStatus).forwarding) { throw 'Disconnect disabled forwarding.' }
    Write-Host 'PASS: silent launch, duplicate protection, pause, restart, resume and disconnect.'
} finally {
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
