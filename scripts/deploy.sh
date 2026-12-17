#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
host=${1:?用法 deploy.sh 主机 [SSH端口] [跳板用户@地址]}
port=${2:-22}
[[ "$host" =~ ^[a-zA-Z0-9][a-zA-Z0-9.-]*$ && "$port" =~ ^[0-9]+$ ]] || exit 2
default_home="$PWD"
if [[ "$(uname)" = Darwin && -d "$HOME/Library/Application Support/PortRelay" ]]; then
  default_home="$HOME/Library/Application Support/PortRelay"
fi
data=${PORTRELAY_HOME:-$default_home}
mkdir -p "$data"
data=$(cd "$data" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
sshargs=(-o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -p "$port")
if [[ -n ${3:-} ]]; then sshargs+=(-J "$3"); fi
remote(){ ssh "${sshargs[@]}" "root@$host" "$@"; }
case "$(remote uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "无法确定 Linux 架构"; exit 1 ;;
esac
if [[ ! -d "$data/keys" ]]; then
  go build -o "$work/core" ./cmd/portrelay
  (cd "$work" && ./core init)
  mkdir -m 700 "$data/keys"
  cp "$work"/keys/client.{key,crt} "$data/keys/"
fi
test -s "$data/keys/client.key"
cp "$data/keys/client.crt" "$work/"
if [[ ${PORTRELAY_ROLE:-relay} == exit ]];then
  cp exit.json "$work/server.json"
  remote 'test ! -f /opt/portrelay/server.json || grep -Eq "bondExit[[:punct:]][[:space:]]*:[[:space:]]*true" /opt/portrelay/server.json'
else
  cp server.json "$work/server.json"
  remote 'test ! -f /opt/portrelay/server.json || ! grep -Eq "bondExit[[:punct:]][[:space:]]*:[[:space:]]*true" /opt/portrelay/server.json'
fi
cp portrelay.service scripts/server-install.sh "$work/"
if [[ ${PORTRELAY_RELEASE:-} == signed ]];then
  go run ./cmd/release verify
  cp "dist/portrelay-linux-$arch" "$work/portrelay-linux"
else
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -ldflags="-s -w" -o "$work/portrelay-linux" ./cmd/portrelay
fi
COPYFILE_DISABLE=1 tar -C "$work" -czf - portrelay-linux server.json portrelay.service client.crt server-install.sh |
  remote 'set -eu; umask 077; stage=$(mktemp -d); trap '\''rm -rf "$stage"'\'' EXIT; cd "$stage"; tar xzf -; chmod 700 portrelay-linux; bash server-install.sh' > "$work/peer.crt"
openssl x509 -in "$work/peer.crt" -noout -checkend 0
cd "$data/keys"
if [[ -f "$host.crt" ]] && ! cmp -s "$host.crt" "$work/peer.crt"; then
  echo "服务端身份已变更，请先核对证书"; exit 1
fi
cp "$work/peer.crt" "$host.crt"
if [[ ${PORTRELAY_ROLE:-relay} == exit ]];then
  echo "聚合出口部署完成，公钥证书保存在 $PWD/$host.crt"
  exit 0
fi
if ! grep -Fq "$(sed -n '2p' "$host.crt")" server.crt 2>/dev/null; then
  bundle=$(mktemp ./bundle.XXXXXX)
  if [[ -f server.crt ]]; then cat server.crt > "$bundle"; fi
  cat "$host.crt" >> "$bundle"
  mv "$bundle" server.crt
fi
echo "部署完成 ${host}，客户端证书目录 $PWD"
