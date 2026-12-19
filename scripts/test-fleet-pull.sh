#!/usr/bin/env bash
# Exercise the remote download stage without SSH, root or a real release.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export PATH="$work:$PATH"
sed -n "/<<'PULL'$/,/^PULL$/p" scripts/fleet.sh | sed '1d;$d' > "$work/download"
cat > "$work/curl" <<'MOCK'
#!/bin/sh
while [ "$#" -gt 0 ];do
  if [ "$1" = -o ];then printf '%s' "${2##*/}" > "$2";exit;fi
  shift
done
exit 1
MOCK
chmod +x "$work/curl"
if ! command -v sha256sum >/dev/null;then
  printf '%s\n' '#!/bin/sh' 'exec shasum -a 256 "$@"' > "$work/sha256sum"
  chmod +x "$work/sha256sum"
fi
hash(){ printf '%s' "$1" | shasum -a 256 | awk '{print $1}'; }
cd "$work"
manifest=$(hash release.json)
binary=$(hash portrelay-linux-amd64)
bad=$(hash corrupt)
download(){ sh -se -- "$work" 1.2.0 24 amd64 "$1" "$2" < download; }
for part in manifest binary; do
  if [[ $part == manifest ]]; then args=("$bad" "$binary");else args=("$manifest" "$bad");fi
  if download "${args[@]}" >/dev/null 2>&1; then exit 1;fi
  [[ ! -e pending.json && ! -e core-24 ]]
  if compgen -G './stage.*' >/dev/null; then exit 1;fi
done
download "$manifest" "$binary"
[[ -x core-24 && $(cat core-24) == portrelay-linux-amd64 && $(cat pending.json) == release.json ]]

# Exercise the Wget path even if the build host has curl installed.
sed 's/if command -v curl >\/dev\/null;then/if false;then/' download > wget-stage
grep -q 'if false;then' wget-stage
sed 's/= -o/= -O/' curl > wget
chmod +x wget
sh -se -- "$work" 1.2.0 25 arm64 "$manifest" "$(hash portrelay-linux-arm64)" < wget-stage
[[ -x core-25 && $(cat core-25) == portrelay-linux-arm64 ]]
