#!/usr/bin/env bash
# No arguments builds a local preview and leaves signed release artifacts intact.
set -euo pipefail
cd "$(dirname "$0")/.."
out=${1:-dist/preview}
mkdir -p "$out"
w=$(mktemp -d)
trap 'rm -rf "$w"' EXIT
mkdir -p "$w"/{scripts,android/assets}
cp scripts/install-windows.ps1 "$w/scripts/"
cp LICENSE "$w/"
cp android/assets/client.json "$w/android/assets/"
export CGO_ENABLED=0 GOOS=windows GOARCH=amd64
go build -tags desktop -ldflags='-H=windowsgui -s -w' -o "$w/portrelay.exe" ./cmd/portrelay
go build -ldflags='-H=windowsgui -s -w' -o "$w/core-windows-amd64.exe" ./cmd/portrelay
go list -tags desktop -deps -f '{{if .Module}}{{if not .Module.Main}}{{.Module.Path}} {{.Module.Version}} {{.Module.Dir}}{{end}}{{end}}' ./cmd/portrelay |
  LC_ALL=C sort -u | while read -r name version dir; do
    [[ -n "$name" ]] || continue
    printf '\n%s %s\n' "$name" "$version"
    for f in LICENSE LICENSE.md NOTICE LICENSE-BSD3 LICENSES/*.txt webviewloader/sdk/LICENSE.txt; do
      for path in "$dir"/$f; do
        if [[ -f "$path" ]]; then cat "$path"; printf '\n'; fi
      done
    done
  done > "$w/THIRD-PARTY-NOTICES.txt"
(cd "$w";zip -q -r win.zip portrelay.exe scripts android LICENSE THIRD-PARTY-NOTICES.txt)
mv "$w/core-windows-amd64.exe" "$out/"
mv "$w/win.zip" "$out/PortRelay-windows-amd64.zip"
