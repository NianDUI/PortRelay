#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mode=${1:-check}
[[ $mode == check || $mode == apply || $mode == core || $mode == rollback ]] || exit 2
remote(){ ssh "${args[@]}" "root@$host" "$@"; }
state=/opt/portrelay/state/cores
current(){ remote "cat $state/running.json" </dev/null | python3 -c 'import json,sys;print(int(json.load(sys.stdin)["Build"]))'; }
while read -r host port via;do
  [[ -n $host && $host != '#'* ]] || continue
  args=(-o BatchMode=yes -o ServerAliveInterval=12 -o ServerAliveCountMax=5 -o StrictHostKeyChecking=yes -o ConnectTimeout=10 -p "$port")
  if [[ -n $via ]];then args+=(-J "$via");fi
  printf '%s ' "$host"
  remote 'uname -m;systemctl is-active portrelay; /opt/portrelay/portrelay-linux version 2>/dev/null || echo legacy; if test -f /opt/portrelay/state/cores/running.json;then cat /opt/portrelay/state/cores/running.json;fi' </dev/null
  if [[ $mode == apply ]];then
    PORTRELAY_RELEASE=signed ./scripts/deploy.sh "$host" "$port" "$via" </dev/null
    remote 'systemctl is-active --quiet portrelay && /opt/portrelay/portrelay-linux version' </dev/null
  elif [[ $mode == core || $mode == rollback ]];then
    old=$(current)
    if [[ $mode == core ]];then
      go run ./cmd/release verify
      id=$(python3 -c 'import json,base64;print(int(json.loads(base64.b64decode(json.load(open("dist/release.json"))["Payload"]))["CoreBuild"]))')
      [[ $id =~ ^[0-9]+$ ]]
      if ((id<=old));then echo "无可升级版本";continue;fi
      case "$(remote uname -m </dev/null)" in
        x86_64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) exit 1 ;;
      esac
      COPYFILE_DISABLE=1 tar -C dist -czf - release.json "portrelay-linux-$arch" | remote "runuser -u portrelay -- sh -ec 'cd $state; tmp=\$(mktemp -d ./stage.XXXXXXXX); tar xzf - -C \$tmp; chmod 700 \$tmp/portrelay-linux-$arch; mv \$tmp/portrelay-linux-$arch core-$id; mv \$tmp/release.json pending.json; rmdir \$tmp'"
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
