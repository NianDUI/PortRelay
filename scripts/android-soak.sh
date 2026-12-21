#!/system/bin/sh
# Run on Android as the adb shell user. Capture no addresses, device names or keys.
set -eu
umask 077
mode=${1:-}
case "$mode" in
    battery|baseline) duration=${2:-28800}; interval=600 ;;
    switch) duration=${2:-180}; interval=2 ;;
    *) echo 'Usage: sh android-soak.sh battery|baseline|switch [seconds]' >&2; exit 2 ;;
esac
case "$duration" in ''|*[!0-9]*) exit 2;; esac
[ "$duration" -ge "$interval" ] && [ "$duration" -le 86400 ] || exit 2
device=physical
if [ "$(getprop ro.kernel.qemu)" = 1 ] || [ "$(getprop ro.boot.qemu)" = 1 ]; then
    device=emulator
    [ "$mode" = switch ] || { echo 'Physical Android device required' >&2; exit 1; }
fi
build=$(dumpsys package local.portrelay | awk -F '[= ]+' '/versionCode=/{for(i=1;i<NF;i++)if($i=="versionCode"){if(!found++)print $(i+1)}}')
[ -n "$build" ] || { echo "PortRelay is not installed" >&2; exit 1; }
uptime_s() { cut -d. -f1 /proc/uptime; }
battery() {
    dumpsys battery | awk '
    /UPDATES STOPPED/{invalid=1}
    /powered: true/{charging=1}
    /powered: false/{unplugged=1}
    /Charge counter:/{charge=$3}
    /level:/{level=$2}
    /scale:/{scale=$2}
    /temperature:/{temp=$2}
    END{if(invalid || charging || !unplugged || level=="" || scale!=100) exit 1
        print level "," charge "," temp}'
}
idle_state() {
    # Only sample in the two low-frequency battery runs. Never change idle policy.
    dumpsys deviceidle | awk '
    BEGIN{screen=state=forced="unknown"}
    {for(i=1;i<=NF;i++){
        if($i ~ /^mScreenOn=(true|false)$/) screen=($i=="mScreenOn=true" ? "on" : "off")
        if($i ~ /^mState=[A-Z_]+$/) state=substr($i,8)
        if($i ~ /^mForceIdle=(true|false)$/) forced=substr($i,12)
    }}
    END{print screen "," state "," forced}'
}
transport() {
    dumpsys connectivity | awk '
    /Active default network:/{active=$NF}
    /NetworkAgentInfo/ && /network\{[0-9]+\}/{
        id=$0;sub(/^.*network\{/,"",id);sub(/\}.*/,"",id)
        if(/ni\{WIFI|Transports: WIFI/)t[id]="wifi"
        if(/ni\{MOBILE|Transports: CELLULAR/)t[id]="mobile"
        if(/ni\{VPN|Transports: VPN/)t[id]="vpn"
    }
    END{print (active in t ? t[active] : "unknown")}'
}
digest() {
    printf 'GET /api/links HTTP/1.1\r\nHost: 127.0.0.1:16380\r\nConnection: close\r\n\r\n' |
        timeout 3 nc -w 2 127.0.0.1 16380 2>/dev/null |
        sed -n 's/.*"network":"\([a-f0-9]*\)".*/\1/p'
}
echo 'elapsed,device,build,mode,level,charge_uAh,temp_tenths_C,core_pid,transport,network,screen,deep_state,forced_idle'
start=$(uptime_s)
while :; do
    now=$(uptime_s)
    elapsed=$((now-start))
    pid=$(ps -A -o UID,PID,NAME | awk '$3=="local.portrelay"{app=$1} $3=="libportrelay.so"{pid[$1]=$2} END{if(app in pid)print pid[app]}')
    if [ "$mode" = baseline ]; then
        [ -z "$pid" ] || { echo 'PortRelay is running during baseline' >&2;exit 1; }
    elif [ -z "$pid" ]; then
        echo 'PortRelay core unavailable' >&2;exit 1
    fi
    reading=,,
    idle=,,
    hash=
    if [ "$mode" = switch ]; then
        hash=$(digest)
    else
        reading=$(battery) || { echo 'Charging, simulated or missing battery reading' >&2; exit 1; }
        idle=$(idle_state)
    fi
    echo "$elapsed,$device,$build,$mode,$reading,$pid,$(transport),$hash,$idle"
    [ "$elapsed" -lt "$duration" ] || break
    delay=$((duration-elapsed))
    [ "$delay" -le "$interval" ] || delay=$interval
    sleep "$delay"
done
