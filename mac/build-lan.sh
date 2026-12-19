#!/bin/bash
# Independent administrator package. Never run the helper from the app bundle.
set -euo pipefail
cd "$(dirname "$0")/.."
preview=false
case "${1:-}" in
 --preview) preview=true ;;
 '') : "${PORTRELAY_APP_IDENTITY:?Developer ID Application identity required}"
     : "${PORTRELAY_INSTALLER_IDENTITY:?Developer ID Installer identity required}" ;;
 *) exit 2 ;;
esac
work=$(mktemp -d)
trap 'rm -r "$work"' EXIT
mkdir -p "$work/root" dist/preview
name=local.portrelay.lan
flags=''
if ! $preview; then flags='-X main.installerBuild=signed'; fi
go build -trimpath -ldflags "$flags" -o "$work/root/$name" ./cmd/portrelay-lan
chmod 0755 "$work/root/$name" "$work/root"
if $preview; then
 # No installer and no privileged functionality from a preview.
 cp "$work/root/$name" dist/preview/PortRelayLAN-check
 exit
fi
codesign --force --sign "$PORTRELAY_APP_IDENTITY" --options runtime --timestamp "$work/root/$name"
codesign --verify --strict -R='anchor apple generic and certificate leaf[field.1.2.840.113635.100.6.1.13] exists' "$work/root/$name"
version=$(awk '/^const Version = /{gsub(/"/,"",$4); print $4}' internal/release/release.go)
pkgbuild --root "$work/root" --install-location /Library/PrivilegedHelperTools \
 --ownership recommended --identifier "$name" --version "$version" \
 --sign "$PORTRELAY_INSTALLER_IDENTITY" --timestamp "$work/PortRelay-LAN.pkg"
pkgutil --check-signature "$work/PortRelay-LAN.pkg"
mv "$work/PortRelay-LAN.pkg" dist/PortRelay-LAN.pkg
