#!/bin/sh
# Prepares what the Windows installers package:
#
#   DIST/windows-{cloud,selfhosted}/  vamanager2-node.exe  vamanager2-node-svc.exe  vamanager2-tray.exe
#
#   installer/windows/build-stage.sh VERSION [DIST]     (needs Go)
# Then on Windows: iscc /DEdition=cloud /DAppVersion=X /DStage=DIST\windows-cloud VAManager2Node.iss
#
# The node is the native Windows build: game servers run as Windows processes, with no
# WSL or Docker. The relay agents are not staged; Setup downloads them (winnode/agents.go).
set -eu
VERSION="${1:?usage: build-stage.sh VERSION [DIST]}"
VERSION="${VERSION#v}"
DIST="${2:-dist}"
CLOUD_BACKEND="${CLOUD_BACKEND:-https://manager.shiftytech.dev}"
cd "$(dirname "$0")/../.."

PKG=github.com/pterodactyl/wings
build() {
  CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath "$@"
}

BIN="$(mktemp -d)"
trap 'rm -rf "$BIN"' EXIT
build -ldflags="-s -w -X $PKG/system.Version=$VERSION" -o "$BIN/vamanager2-node-svc.exe" ./cmd/vamanager2-node-svc
build -ldflags="-s -w -H windowsgui -X $PKG/system.Version=$VERSION" -o "$BIN/vamanager2-tray.exe" ./cmd/vamanager2-tray

for edition in cloud selfhosted; do
  st="$DIST/windows-$edition"
  rm -rf "$st"
  mkdir -p "$st"
  flags="-s -w -X $PKG/system.Version=$VERSION -X $PKG/config.Edition=$edition"
  [ "$edition" = cloud ] && flags="$flags -X $PKG/config.BackendURL=$CLOUD_BACKEND"
  build -ldflags="$flags" -o "$st/vamanager2-node.exe" .
  cp "$BIN/vamanager2-node-svc.exe" "$BIN/vamanager2-tray.exe" "$st/"
done
echo "Staged $DIST/windows-cloud and $DIST/windows-selfhosted"
