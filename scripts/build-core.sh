#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
[[ $(uname -sm) == 'Darwin arm64' ]]
go build -o dist/core-darwin-arm64 .
codesign --force --sign - dist/core-darwin-arm64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags='-H=windowsgui -s -w' -o dist/core-windows-amd64.exe .
for arch in amd64 arm64;do
 CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -ldflags='-s -w' -o "dist/portrelay-linux-$arch" .
done
go run ./cmd/release core
