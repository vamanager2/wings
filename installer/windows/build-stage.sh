#!/bin/sh
# Prepares what the Windows installers package, from the Linux release assets in DIST
# (installer/build-release.sh):
#
#   DIST/windows-{cloud,selfhosted}/  vamanager2-node-svc.exe  vamanager2-tray.exe
#                                     vamanager2-rootfs.tar.gz linux/{vamanager2-node,...}
#
#   installer/windows/build-stage.sh [DIST]     (needs Go and Docker)
# Then on Windows: iscc /DEdition=cloud /DAppVersion=X /DStage=DIST\windows-cloud VAManager2Node.iss
set -eu
cd "$(dirname "$0")/../.."
DIST="${1:-dist}"
[ -f "$DIST/vamanager2-rootfs.tar.gz" ] || DIST="$DIST" installer/windows/build-rootfs.sh

BIN="$(mktemp -d)"
trap 'rm -rf "$BIN"' EXIT
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$BIN/vamanager2-node-svc.exe" ./cmd/vamanager2-node-svc
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w -H windowsgui" -o "$BIN/vamanager2-tray.exe" ./cmd/vamanager2-tray

for edition in cloud selfhosted; do
  st="$DIST/windows-$edition"
  rm -rf "$st"
  mkdir -p "$st/linux"
  cp "$BIN/vamanager2-node-svc.exe" "$BIN/vamanager2-tray.exe" "$st/"
  ln -f "$DIST/vamanager2-rootfs.tar.gz" "$st/" 2> /dev/null || cp "$DIST/vamanager2-rootfs.tar.gz" "$st/"
  install -m 0755 "$DIST/vamanager2-node-$edition-linux-amd64" "$st/linux/vamanager2-node"
  install -m 0755 "$DIST/vamanager2-fetch-agents.sh" "$st/linux/vamanager2-fetch-agents.sh"
  install -m 0644 "$DIST/vamanager2-node.service" "$st/linux/vamanager2-node.service"
done
echo "Staged $DIST/windows-cloud and $DIST/windows-selfhosted"
