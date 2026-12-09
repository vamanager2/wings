#!/bin/sh
# Boots the WSL rootfs under systemd in a privileged container and runs the Windows
# service's in-distro steps against it (winnode.TestRootfsIntegration). Needs Docker.
#
#   installer/windows/test-rootfs.sh [dist dir with vamanager2-rootfs.tar.gz and release assets]
set -eu
cd "$(dirname "$0")/../.."
DIST="${1:-dist}"
NAME=vam2-rootfs-boot
LINUX="$(mktemp -d)"
trap 'docker rm -f "$NAME" > /dev/null 2>&1 || true; rm -rf "$LINUX"' EXIT

cp "$DIST/vamanager2-node-selfhosted-linux-amd64" "$LINUX/vamanager2-node"
cp "$DIST/vamanager2-fetch-agents.sh" "$DIST/vamanager2-node.service" "$LINUX/"
chmod 755 "$LINUX"/*
docker import "$DIST/vamanager2-rootfs.tar.gz" vam2-rootfs-test:latest > /dev/null
docker rm -f "$NAME" > /dev/null 2>&1 || true
docker run -d --name "$NAME" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  --tmpfs /run --tmpfs /run/lock --tmpfs /var/lib/docker --tmpfs /var/lib/containerd -v "$LINUX:/mnt/c/vam:ro" vam2-rootfs-test:latest /sbin/init > /dev/null
VAM2_ROOTFS_CONTAINER="$NAME" go test -count=1 -v -run TestRootfsIntegration ./winnode
