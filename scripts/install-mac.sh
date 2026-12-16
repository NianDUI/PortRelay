#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
app="$HOME/Applications/PortRelay.app"
data="$HOME/Library/Application Support/PortRelay"
mkdir -p "$HOME/Applications"
mkdir -p -m 700 "$data"
./mac/build.sh
codesign --verify --deep --strict PortRelay.app
if [[ ! -e "$data/client.json" ]]; then
  install -m 600 android/assets/client.json "$data/client.json"
fi
if [[ -e "$app" ]]; then
  [[ $(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$app/Contents/Info.plist") == local.portrelay.menu ]] || exit 1
  if pgrep -f "^$app/Contents/MacOS/PortRelay$" >/dev/null; then
    echo '请退出已安装的 PortRelay 后再更新，避免中断传输'; exit 1
  fi
fi
ditto PortRelay.app "$app"
codesign --verify --deep --strict "$app"
echo "配置目录 $data"
if [[ ${1:-} != --no-start ]]; then open "$app"; fi
