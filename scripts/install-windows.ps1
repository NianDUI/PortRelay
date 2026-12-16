param([switch]$NoStart)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$dest = Join-Path $env:LOCALAPPDATA 'PortRelay'
New-Item -ItemType Directory -Force -Path $dest | Out-Null
$exe = Join-Path $dest 'portrelay.exe'
if (Get-Process portrelay -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe }) {
    throw 'Stop the running PortRelay client before upgrading.'
}
Push-Location $root
try {
    if (Test-Path 'portrelay.exe') {
        Copy-Item -LiteralPath 'portrelay.exe' -Destination $exe -Force
    } else {
        go build -o $exe .
        if ($LASTEXITCODE -ne 0) { throw 'Go build failed' }
    }
    $config = Join-Path $dest 'client.json'
    if (-not (Test-Path $config)) {
        Copy-Item -LiteralPath 'android/assets/client.json' -Destination $config
    }
    $shortcut = (New-Object -ComObject WScript.Shell).CreateShortcut((Join-Path ([Environment]::GetFolderPath('Programs')) 'PortRelay.lnk'))
    $shortcut.TargetPath = $exe
    $shortcut.WorkingDirectory = $dest
    $shortcut.Arguments = 'client.json'
    $shortcut.Save()
    if (-not $NoStart) {
        $process = Start-Process -PassThru -WorkingDirectory $dest -FilePath $exe -ArgumentList 'client.json'
        Start-Sleep -Seconds 2
        if ($process.HasExited) { throw 'Client failed to start.' }
        $web = (Get-Content $config -Raw -Encoding UTF8 | ConvertFrom-Json).web
        if ($web -match '^127\.0\.0\.1:[0-9]+$') { Start-Process "http://$web/" }
    }
} finally { Pop-Location }
