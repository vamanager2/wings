#!/bin/sh
# Builds the VAManager2 WSL distro rootfs: dist/vamanager2-rootfs.tar.gz (needs Docker).
set -eu
cd "$(dirname "$0")/../.."
DIST="${DIST:-dist}"
mkdir -p "$DIST"
CTX="$(mktemp -d)"
trap 'rm -rf "$CTX"; [ -n "${CID:-}" ] && docker rm -f "$CID" > /dev/null 2>&1 || true' EXIT

cp installer/windows/rootfs/Dockerfile installer/windows/rootfs/wsl.conf \
  installer/windows/rootfs/vamanager2-fetch-agents.service "$CTX/"
cp installer/linux/fetch-agents.sh installer/linux/vamanager2-node.service "$CTX/"

docker build --pull -t vamanager2-rootfs:build "$CTX"
CID="$(docker create vamanager2-rootfs:build)"
# Docker's marker file would make systemd think it runs in a container.
docker export "$CID" | tar --delete -f - .dockerenv | gzip -9 > "$DIST/vamanager2-rootfs.tar.gz"
ls -l "$DIST/vamanager2-rootfs.tar.gz"
