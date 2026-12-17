param([switch]$NoStart)

function New-RelayShortcuts($exe, $dest, $startMenu, $login) {
    $shell = New-Object -ComObject WScript.Shell
    foreach ($file in @($startMenu, $login)) {
        $shortcut = $shell.CreateShortcut($file)
        $shortcut.TargetPath = $exe
        $shortcut.WorkingDirectory = $dest
        $shortcut.Arguments = if ($file -eq $login) { '--login' } else { '--desktop' }
        $shortcut.IconLocation = "$exe,0"
        $shortcut.Save()
    }
}

function Start-RelayDesktop($exe, $dest) {
    $eventName = 'Local\PortRelay.Setup.' + [guid]::NewGuid().ToString('N')
    $ready = [Threading.EventWaitHandle]::new($false, [Threading.EventResetMode]::ManualReset, $eventName)
    try {
        $process = Start-Process -PassThru -WorkingDirectory $dest -FilePath $exe -ArgumentList @('--desktop', $eventName)
        for ($i = 0; $i -lt 160; $i++) {
            if ($ready.WaitOne(250)) { break }
            if ($process.HasExited) { throw 'Client exited during startup. Check desktop.log.' }
        }
        if (-not $ready.WaitOne(0)) {
            if (-not $process.HasExited) { $process.Kill(); $process.WaitForExit() }
            throw 'Desktop did not become ready. Check desktop.log.'
        }
    } finally {
        $ready.Dispose()
    }
}

function Install-RelayPackage($root, $dest, $startMenu, $startup, [switch]$NoStart) {
    $ErrorActionPreference = 'Stop'
    New-Item -ItemType Directory -Force -Path $dest | Out-Null
    $exe = Join-Path $dest 'portrelay.exe'
    $config = Join-Path $dest 'client.json'
    $login = Join-Path $dest 'PortRelay-login.lnk'
    if (Get-Process portrelay -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe }) {
        throw 'Exit PortRelay from the tray before upgrading.'
    }
    $stage = Join-Path $dest ([guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $stage | Out-Null
    $staged = Join-Path $stage 'portrelay.exe'
    $backups = @{}
    $swapping = $false
    $keepBackup = $false
    Push-Location $root
    try {
        if (Test-Path -LiteralPath 'portrelay.exe') {
            Copy-Item -LiteralPath 'portrelay.exe' -Destination $staged
        } else {
            go build -tags desktop -ldflags '-H=windowsgui -s -w' -o $staged ./cmd/portrelay
            if ($LASTEXITCODE -ne 0) { throw 'Go build failed' }
        }
        $fresh = -not (Test-Path -LiteralPath $config)
        $sourceConfig = if ($fresh) { 'android/assets/client.json' } else { $config }
        $web = (Get-Content -LiteralPath $sourceConfig -Raw -Encoding UTF8 | ConvertFrom-Json).web
        $address = [regex]::Match($web, '^127\.0\.0\.1:([1-9][0-9]{0,4})$')
        if (-not $address.Success -or [int]$address.Groups[1].Value -gt 65535) {
            throw 'Invalid local management address in client.json.'
        }
        $wasEnabled = Test-Path -LiteralPath $startup
        $files = @($exe, $startMenu, $login)
        if ($wasEnabled) { $files += $startup }
        foreach ($notice in @('LICENSE','THIRD-PARTY-NOTICES.txt')) {
            if (Test-Path -LiteralPath $notice) { $files += Join-Path $dest $notice }
        }
        if ($fresh) { $files += $config }
        foreach ($file in $files) {
            if (Test-Path -LiteralPath $file) {
                $copy = Join-Path $stage ([guid]::NewGuid().ToString('N'))
                Copy-Item -LiteralPath $file -Destination $copy
                $backups[$file] = $copy
            }
        }
        $swapping = $true
        if ($fresh) { Copy-Item -LiteralPath $sourceConfig -Destination $config }
        Copy-Item -LiteralPath $staged -Destination $exe -Force
        New-RelayShortcuts $exe $dest $startMenu $login
        if ($wasEnabled) { Copy-Item -LiteralPath $login -Destination $startup -Force }
        foreach ($file in @('LICENSE','THIRD-PARTY-NOTICES.txt')) {
            if (Test-Path -LiteralPath $file) { Copy-Item -LiteralPath $file -Destination $dest -Force }
        }
        if (-not $NoStart) { Start-RelayDesktop $exe $dest }
    } catch {
        if ($swapping) {
            $keepBackup = $true
            $restoreFailed = $false
            foreach ($file in $files) {
                try {
                    if ($backups.ContainsKey($file)) {
                        Copy-Item -LiteralPath $backups[$file] -Destination $file -Force
                    } elseif (Test-Path -LiteralPath $file -PathType Leaf) {
                        Remove-Item -LiteralPath $file -Force
                    }
                } catch {
                    $restoreFailed = $true
                    Write-Warning "Could not restore $file. $_"
                }
            }
            $keepBackup = $restoreFailed
        }
        throw
    } finally {
        Pop-Location
        if ($keepBackup) { Write-Warning "Recovery files retained at $stage" }
        else { Remove-Item -LiteralPath $stage -Recurse -Force }
    }
}

if ($MyInvocation.InvocationName -ne '.') {
    $ErrorActionPreference = 'Stop'
    $root = Split-Path -Parent $PSScriptRoot
    $dest = Join-Path $env:LOCALAPPDATA 'PortRelay'
    $startMenu = Join-Path ([Environment]::GetFolderPath('Programs')) 'PortRelay.lnk'
    $startup = Join-Path ([Environment]::GetFolderPath('Startup')) 'PortRelay.lnk'
    Install-RelayPackage $root $dest $startMenu $startup -NoStart:$NoStart
}
