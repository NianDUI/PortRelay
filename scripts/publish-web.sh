#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
host=${1:-${PORTRELAY_PUBLISH_HOST:-}}
if [[ -z "$host" && -f scripts/publish-host ]]; then host=$(<scripts/publish-host); fi
: "${host:?请指定发布主机}"
node --check web/live.js
go run ./cmd/release web
ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -p "${2:-22}" "root@$host" 'set -eu
cd /opt/portrelay/state/releases
tmp=$(mktemp .web.XXXXXXXX)
trap "rm -f $tmp" EXIT
cat > "$tmp"
chgrp "$(id -gn portrelay)" "$tmp"
chmod 640 "$tmp"
mv "$tmp" release.json' < dist/release.json
