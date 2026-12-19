#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mode=${1:-check}
[[ $mode == check || $mode == apply || $mode == core || $mode == pull || $mode == rollback ]] || exit 2
remote(){ ssh "${args[@]}" "root@$host" "$@"; }
state=/opt/portrelay/state/cores
current(){ remote "cat $state/running.json" </dev/null | python3 -c 'import json,sys;print(int(json.load(sys.stdin)["Build"]))'; }
failed=0
checked=0
while read -r host port via || [[ -n $host ]];do
  [[ -n $host && $host != '#'* ]] || continue
  timeout=10
  if [[ $mode == check && -n $via ]];then
    timeout=20
    if [[ $via == *,* ]];then timeout=35;fi
  fi
  args=(-o BatchMode=yes -o ServerAliveInterval=12 -o ServerAliveCountMax=5 -o StrictHostKeyChecking=yes -o "ConnectTimeout=$timeout" -p "$port")
  if [[ -n $via ]];then args+=(-J "$via");fi
  printf '%s ' "$host"
  if [[ $mode == check ]];then
    checked=$((checked+1))
    if ! remote 'LC_ALL=C sh -s' <<'CHECK' | python3 scripts/fleet-status.py
set -eu
cd /opt/portrelay
systemctl is-active --quiet portrelay
if test -f state/cores/running.json;then
  tr -d '[:space:]' <state/cores/running.json; echo
  pid=$(tr -d '[:space:]' <state/cores/running.json | grep -Eo '"PID":[0-9]+' | cut -d: -f2)
else
  pid=$(systemctl show --property MainPID --value portrelay)
  printf '{"PID":%s}\n' "$pid"
fi
case "$pid" in ''|0|*[!0-9]*) exit 1;; esac
sockets=$(ls -l "/proc/$pid/fd" | sed -n 's/^.*socket:\[\([0-9]*\)\]$/\1/p')
test -n "$sockets"
for proto in tcp udp;do
  state=0A
  if [ "$proto" = udp ];then state=07;fi
  set -- "/proc/net/$proto"
  if test -r "/proc/net/${proto}6";then set -- "$@" "/proc/net/${proto}6";fi
  printf '%s\n' "$sockets" | awk -v proto="$proto" -v state="$state" '
    NR==FNR {owned[$1]=1;next}
    $4==state && ($10 in owned) {split($2,addr,":");print proto,addr[2]}' - "$@"
done
printf 'config %s\n' "$pid"
cat server.json
CHECK
    then
      failed=$((failed+1))
      echo "$host 检查失败，继续下一台" >&2
    fi
    continue
  fi
  remote 'uname -m;systemctl is-active portrelay; /opt/portrelay/portrelay-linux version 2>/dev/null || echo legacy; if test -f /opt/portrelay/state/cores/running.json;then cat /opt/portrelay/state/cores/running.json;fi' </dev/null
  if [[ $mode == apply ]];then
    PORTRELAY_RELEASE=signed ./scripts/deploy.sh "$host" "$port" "$via" </dev/null
    remote 'systemctl is-active --quiet portrelay && /opt/portrelay/portrelay-linux version' </dev/null
  elif [[ $mode == core || $mode == pull || $mode == rollback ]];then
    old=$(current)
    if [[ $mode == core || $mode == pull ]];then
      go run ./cmd/release verify
      id=$(python3 -c 'import json,base64;print(int(json.loads(base64.b64decode(json.load(open("dist/release.json"))["Payload"]))["CoreBuild"]))')
      [[ $id =~ ^[0-9]+$ ]]
      if ((id<=old));then echo "无可升级版本";continue;fi
      case "$(remote uname -m </dev/null)" in
        x86_64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) exit 1 ;;
      esac
      if [[ $mode == pull ]];then
        versions=$(go run ./cmd/release verify-github)
        read -r version _ _ core_id <<< "$versions"
        [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && $core_id == "$id" ]] || exit 1
        manifest=$(shasum -a 256 dist/release.json | awk '{print $1}')
        binary=$(shasum -a 256 "dist/portrelay-linux-$arch" | awk '{print $1}')
        [[ $manifest =~ ^[a-f0-9]{64}$ && $binary =~ ^[a-f0-9]{64}$ ]] || exit 1
        remote "runuser -u portrelay -- sh -se -- $state $version $id $arch $manifest $binary" <<'PULL'
set -eu
umask 077
cd "$1"
tmp=$(mktemp -d ./stage.XXXXXXXX)
trap 'rm -rf "$tmp"' EXIT
base="https://github.com/NianDUI/PortRelay/releases/download/v$2"
fetch() {
  if command -v curl >/dev/null;then
    curl -q -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 10 --max-time 120 --retry 2 "$base/$1" -o "$tmp/$1"
  else
    wget --no-config --https-only --timeout=30 --tries=3 -q -O "$tmp/$1" "$base/$1"
  fi
  printf '%s  %s\n' "$2" "$tmp/$1" | sha256sum -c -
}
fetch release.json "$5"
fetch "portrelay-linux-$4" "$6"
chmod 700 "$tmp/portrelay-linux-$4"
mv "$tmp/portrelay-linux-$4" "core-$3"
mv "$tmp/release.json" pending.json
PULL
      else
        COPYFILE_DISABLE=1 tar -C dist -czf - release.json "portrelay-linux-$arch" | remote "runuser -u portrelay -- sh -ec 'cd $state; tmp=\$(mktemp -d ./stage.XXXXXXXX); tar xzf - -C \$tmp; chmod 700 \$tmp/portrelay-linux-$arch; mv \$tmp/portrelay-linux-$arch core-$id; mv \$tmp/release.json pending.json; rmdir \$tmp'"
      fi
      signal=USR1
    else
      signal=USR2
    fi
    remote "systemctl kill --kill-who=main --signal=$signal portrelay" </dev/null
    for attempt in {1..12};do sleep 2;new=$(current);if [[ $new != "$old" ]];then break;fi;done
    [[ $new != "$old" ]] && [[ $mode == rollback || $new == "$id" ]] || { echo "核心未切换，停止后续操作"; exit 1; }
    echo "核心构建号 $new"
  fi
done < "${2:-scripts/fleet.txt}"

if [[ $mode == check ]];then
  printf '检查 %d 台，失败 %d 台\n' "$checked" "$failed"
  [[ $checked -gt 0 && $failed -eq 0 ]]
fi
