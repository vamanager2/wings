#!/bin/sh
# Builds the Linux release assets the node installers download:
#
#   dist/vamanager2-node-{cloud,selfhosted}-linux-{amd64,arm64}
#   dist/vamanager2-fetch-agents.sh  dist/vamanager2-node.service  dist/SHA256SUMS
#
#   installer/build-release.sh VERSION [CLOUD_BACKEND]
set -eu
VERSION="${1:?usage: build-release.sh VERSION [CLOUD_BACKEND]}"
VERSION="${VERSION#v}"
CLOUD_BACKEND="${2:-${CLOUD_BACKEND:-https://manager.shiftytech.dev}}"
cd "$(dirname "$0")/.."

PKG=github.com/pterodactyl/wings
DIST="${DIST:-dist}"
mkdir -p "$DIST"

for edition in cloud selfhosted; do
  flags="-s -w -X $PKG/system.Version=$VERSION -X $PKG/config.Edition=$edition"
  [ "$edition" = cloud ] && flags="$flags -X $PKG/config.BackendURL=$CLOUD_BACKEND"
  for arch in amd64 arm64; do
    out="$DIST/vamanager2-node-$edition-linux-$arch"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="$flags" -o "$out" .
    chmod 755 "$out"
  done
done

install -m 0755 installer/linux/fetch-agents.sh "$DIST/vamanager2-fetch-agents.sh"
install -m 0644 installer/linux/vamanager2-node.service "$DIST/vamanager2-node.service"

(cd "$DIST" && rm -f SHA256SUMS && sha256sum -- * > SHA256SUMS.tmp && mv SHA256SUMS.tmp SHA256SUMS)
echo "Built $VERSION into $DIST/"
