#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
[[ $(uname -sm) == 'Darwin arm64' ]]
mkdir -p dist
w=$(mktemp -d)
trap 'rm -rf "$w"' EXIT
./mac/build.sh
codesign --verify --deep --strict PortRelay.app
ditto -c -k --keepParent PortRelay.app dist/PortRelay-macOS-arm64.zip
mkdir -p "$w"/{scripts,android/assets}
cp scripts/install-windows.ps1 "$w/scripts/"
cp LICENSE "$w/"
cp android/assets/client.json "$w/android/assets/"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags='-s -w' -o "$w/portrelay.exe" .
(cd "$w";zip -q -r win.zip portrelay.exe scripts android LICENSE)
cp "$w/portrelay.exe" dist/core-windows-amd64.exe
cp portrelay-mac dist/core-darwin-arm64
mv "$w/win.zip" dist/PortRelay-windows-amd64.zip
for arch in amd64 arm64;do
 CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -ldflags='-s -w' -o "dist/portrelay-linux-$arch" .
done
./scripts/build-android.sh
go run ./cmd/release sign
