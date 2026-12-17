#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p icons
swift mac/Icon.swift "$work" "$work" icons
go run github.com/akavel/rsrc@v0.10.2 -arch amd64 -ico icons/PortRelay.ico -o cmd/portrelay/icon_windows_amd64.syso
