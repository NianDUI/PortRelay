#!/usr/bin/env bash
# Run from the private staging directory created by deploy.sh.
set -euo pipefail
umask 077
exec 3>&1 >&2
base=/opt/portrelay
unit=/etc/systemd/system/portrelay.service
[[ $(id -u) == 0 && -f client.crt && -x portrelay-linux ]]
if [[ -f "$base/keys/client.crt" ]] && ! cmp -s "$base/keys/client.crt" client.crt; then
  echo "客户端证书与已部署身份不一致，已停止"; exit 1
fi
if [[ -f "$unit" ]] && ! grep -q '^ExecStart=/opt/portrelay/portrelay-linux ' "$unit"; then
  echo "检测到其他同名服务，已停止"; exit 1
fi
getent passwd portrelay >/dev/null || useradd --system --no-create-home --shell /sbin/nologin portrelay
group=$(id -gn portrelay)
install -d -m 750 -g "$group" "$base"
install -d -m 700 -o portrelay -g "$group" "$base/state"
if [[ ! -d "$base/keys" ]]; then
  ./portrelay-linux init
  install -d -m 750 -g "$group" "$base/keys"
  install -m 640 -g "$group" keys/server.key keys/server.crt client.crt "$base/keys/"
fi
for file in client.crt server.crt server.key; do test -s "$base/keys/$file"; done
if [[ ! -f "$base/server.json" ]]; then
  install -m 640 -g "$group" server.json "$base/server.json"
fi
if cmp -s portrelay-linux "$base/portrelay-linux" && cmp -s portrelay.service "$unit" && systemctl is-active --quiet portrelay; then
  echo "服务已运行，保留配置和密钥"
else
  if systemctl is-active --quiet portrelay; then
    cp -p "$base/portrelay-linux" previous
    cp -p "$unit" previous.service
  fi
  install -m 755 portrelay-linux "$base/.next"
  mv -f "$base/.next" "$base/portrelay-linux"
  install -m 644 portrelay.service "$unit"
  systemctl daemon-reload
  systemctl enable portrelay
  if ! (systemctl restart portrelay && sleep 2 && systemctl is-active --quiet portrelay); then
    if [[ -f previous ]]; then
      mv previous "$base/portrelay-linux"
      install -m 644 previous.service "$unit"
      systemctl daemon-reload
      systemctl restart portrelay
    fi
    echo "启动失败，请检查 journalctl -u portrelay"; exit 1
  fi
fi
cat "$base/keys/server.crt" >&3
