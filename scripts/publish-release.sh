#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
host=${1:-${PORTRELAY_PUBLISH_HOST:-}}
if [[ -z "$host" && -f scripts/publish-host ]]; then host=$(<scripts/publish-host); fi
: "${host:?请指定发布主机}"
go run ./cmd/release verify
COPYFILE_DISABLE=1 tar -C dist -cf - release.json core-darwin-arm64 core-windows-amd64.exe PortRelay-android-arm64.apk PortRelay-macOS-arm64.zip PortRelay-windows-amd64.zip portrelay-linux-{arm64,amd64} |
 ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -p "${2:-22}" "root@$host" 'set -eu
 cd /opt/portrelay/state
 umask 077
 tmp=$(mktemp -d ./stage.XXXXXXXX)
 trap "rm -rf $tmp" EXIT
 tar xf - -C "$tmp"
 install -d -m 750 -g "$(id -gn portrelay)" releases
 chgrp "$(id -gn portrelay)" "$tmp"/*
 chmod 640 "$tmp"/*
 for f in "$tmp"/core-* "$tmp"/PortRelay-* "$tmp"/portrelay-linux-*;do mv "$f" releases/;done
 mv "$tmp/release.json" releases/
 runuser -u portrelay -- test -r releases/release.json'

if [[ $(uname -sm) == "Darwin arm64" && ${PORTRELAY_SKIP_MAC_INSTALL:-0} != 1 ]]; then
  python3 scripts/update-local-mac.py || { echo "通道已更新，本机更新失败" >&2; exit 1; }
fi
