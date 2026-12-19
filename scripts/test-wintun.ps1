# Only run as an explicit workflow step in an ephemeral hosted runner.
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:PORTRELAY_WINTUN_TEST -ne 'isolated') {
    throw 'Disposable GitHub-hosted Windows runner required'
}
$work = Join-Path $env:RUNNER_TEMP ([guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work | Out-Null
$zip = Join-Path $work 'wintun.zip'
Invoke-WebRequest -Uri 'https://www.wintun.net/builds/wintun-0.14.1.zip' -OutFile $zip -TimeoutSec 45
if ((Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ne '07c256185d6ee3652e09fa55c0b673e2624b565e02c4b9091c79ca7d2f24ef51') {
    throw 'Unexpected Wintun archive'
}
Expand-Archive -LiteralPath $zip -DestinationPath $work
$dll = Join-Path $work 'wintun/bin/amd64/wintun.dll'
if ((Get-FileHash -LiteralPath $dll -Algorithm SHA256).Hash -ne 'e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce') {
    throw 'Unexpected Wintun binary'
}
Copy-Item -LiteralPath $dll -Destination $work
$fixture = Join-Path $work 'TestLAN.exe'
go test -c -o $fixture ./cmd/portrelay-lan
if ($LASTEXITCODE -ne 0) { throw 'LAN test build failed' }
# PowerShell splits unquoted dotted options. Require the named test to
# actually pass, since go's testing package also exits zero on a skip.
$log = Join-Path $work 'wintun-test.log'
& $fixture '-test.v' '-test.timeout=80s' '-test.run=^TestIsolatedWintun$' | Tee-Object -FilePath $log
if ($LASTEXITCODE -ne 0) { throw 'Wintun regression failed' }
if (!(Select-String -LiteralPath $log -Pattern '^--- PASS: TestIsolatedWintun ' -Quiet)) { throw 'Wintun test did not run' }
