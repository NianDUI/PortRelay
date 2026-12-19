#!/usr/bin/env bash
# Local-only fixtures. No SSH connections or changes to the running service.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -r "$work"' EXIT
export PATH="$work:$PATH" FIXTURE="$work"
mkdir -p "$work/state/cores" "$work/proc/net" "$work/proc/17/fd"
cat > "$work/ssh" <<'MOCK'
#!/bin/sh
case "$*" in
  *root@bad*) cat >/dev/null; exit 255;;
  *root@good*) ;;
  *) exit 19;;
esac
cd "$FIXTURE"
sed 's:/opt/portrelay:.:g; s:/proc/:./proc/:g' | sh -s
MOCK
printf '%s\n' '#!/bin/sh' 'exit 0' > "$work/systemctl"
printf '%s\n' '#!/bin/sh' 'echo test' > "$work/portrelay-linux"
chmod +x "$work"/{ssh,systemctl,portrelay-linux}
printf '{"Build":24,"PID":17}\n' > "$work/state/cores/running.json"
printf '{"mode":"server","host":"127.0.0.1","ports":[32001,33000],"control":32000, "controlBackup":31999, "quic":true}\n' > "$work/server.json"
printf 'good 22' > "$work/one"
printf 'bad 22\ngood 22\n' > "$work/two"
for i in 1 2 3 4;do ln -s "socket:[$i]" "$work/proc/17/fd/$i";done
entry(){ printf ' 0: 00000000:%s 00000000:0000 %s a b c d e %s\n' "$1" "$2" "$3"; }
entry 7D00 0A 1 > "$work/proc/net/tcp"
entry 7CFF 0A 2 > "$work/proc/net/tcp6"
entry 7D00 07 3 > "$work/proc/net/udp"
entry 7CFF 07 4 > "$work/proc/net/udp6"
scripts/fleet.sh check "$work/one" > "$work/log"
grep -q 'controlBackup 31999 udp 已监听' "$work/log"
if scripts/fleet.sh check "$work/two" > "$work/log" 2>&1;then exit 1;fi
grep -q '检查 2 台，失败 1 台' "$work/log"
grep -q 'control 32000 tcp 已监听' "$work/log"
entry 7CFF 07 999 > "$work/proc/net/udp6"
if scripts/fleet.sh check "$work/one" > "$work/log" 2>&1;then exit 1;fi
grep -q 'controlBackup 31999 udp 未监听' "$work/log"
printf '{"mode":"server","host":"127.0.0.1","ports":[32001,33000],"Control":32000}\n' > "$work/server.json"
scripts/fleet.sh check "$work/one" > "$work/log"
grep -q 'controlBackup 未配置' "$work/log"
grep -q 'control 32000 tcp 已监听' "$work/log"
for invalid in '{"mode":"server"' '{}' '{"mode":"server","host":"x","ports":[32001,33000]}' '{"mode":"server","host":"x","ports":[32001,33000],"control":32000,"Control":32001}';do
  printf '%s' "$invalid" > "$work/server.json"
  if scripts/fleet.sh check "$work/one" > "$work/log" 2>&1;then exit 1;fi
done
printf '%s' '{"mode":"server","host":"x","ports":[32000,32000]}' > "$work/server.json"
scripts/fleet.sh check "$work/one" > "$work/log"
grep -q '固定端口 32000 tcp 已监听' "$work/log"
echo 'fleet check passed'
