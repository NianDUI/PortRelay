#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
[[ $(uname -sm) == 'Darwin arm64' ]]
mkdir -p dist
./mac/build.sh
codesign --verify --deep --strict PortRelay.app
ditto -c -k --keepParent PortRelay.app dist/PortRelay-macOS-arm64.zip
./scripts/build-windows.sh dist
cp portrelay-mac dist/core-darwin-arm64
for arch in amd64 arm64;do
 CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -ldflags='-s -w' -o "dist/portrelay-linux-$arch" ./cmd/portrelay
done
./scripts/build-android.sh
go run ./cmd/release sign
