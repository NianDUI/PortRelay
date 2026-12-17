#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
app=PortRelay.app/Contents
mkdir -p "$app/MacOS" "$app/Resources"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/PortRelay.iconset"
swift mac/Icon.swift "$work/PortRelay.iconset" "$app/Resources"
iconutil -c icns "$work/PortRelay.iconset" -o "$app/Resources/PortRelay.icns"
go build -o portrelay-mac ./cmd/portrelay
cp android/assets/client.json "$app/Resources/starter.json"
cp portrelay-mac LICENSE "$app/Resources/"
swiftc -O mac/main.swift mac/AppView.swift -o "$app/MacOS/PortRelay"
cat > "$app/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>local.portrelay.menu</string>
<key>CFBundleExecutable</key><string>PortRelay</string>
<key>CFBundleName</key><string>PortRelay</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>1.1.13</string>
<key>CFBundleVersion</key><string>18</string>
<key>CFBundleIconFile</key><string>PortRelay.icns</string>
<key>LSUIElement</key><true/>
</dict></plist>
PLIST
codesign --force --sign - PortRelay.app
