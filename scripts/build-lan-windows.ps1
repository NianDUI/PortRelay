# This tool runs on the build machine, not in the desktop installer.
param([string]$CertificateThumbprint, [switch]$Preview)
$ErrorActionPreference = 'Stop'
if (!$Preview -and !$CertificateThumbprint) { throw 'Supply a code signing certificate or use -Preview' }
$root = Split-Path $PSScriptRoot -Parent
Push-Location $root
try {
    $out = if ($Preview) { 'dist/preview' } else { 'dist' }
    New-Item -ItemType Directory -Force -Path $out | Out-Null
    $exe = Join-Path $out 'PortRelayLAN.exe'
    $env:GOARCH = 'amd64'
    $env:GOOS = 'windows'
    $env:CGO_ENABLED = '0'
    go build -trimpath -ldflags '-s -w' -o $exe ./cmd/portrelay-lan
    if ($LASTEXITCODE -ne 0) { throw 'LAN helper build failed' }
    if ($Preview) { return }
    if ($CertificateThumbprint -notmatch '^[a-f0-9]{40}$') { throw 'Invalid certificate thumbprint' }
    $cert = Get-Item -LiteralPath "Cert:\CurrentUser\My\$CertificateThumbprint"
    $sig = Set-AuthenticodeSignature -FilePath $exe -Certificate $cert -HashAlgorithm SHA256
    if ($sig.Status -ne 'Valid') { throw $sig.StatusMessage }
    Get-FileHash -Algorithm SHA256 -LiteralPath $exe
} finally {
    Pop-Location
}
