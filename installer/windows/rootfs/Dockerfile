# Root filesystem of the VAManager2 WSL distro (Ubuntu 24.04 + systemd + Docker Engine).
# The node binary is not baked in: the Windows service installs it from the install
# folder on every start (so upgrades replace it), and the relay agents are downloaded
# from their official releases at boot (their licenses do not allow bundling).
#
#   installer/windows/build-rootfs.sh     -> dist/vamanager2-rootfs.tar.gz
FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus ca-certificates curl gnupg iproute2 iptables kmod less \
 && install -m 0755 -d /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
 && chmod a+r /etc/apt/keyrings/docker.asc \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
      > /etc/apt/sources.list.d/docker.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends docker-ce docker-ce-cli containerd.io \
 && apt-get clean && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*

COPY wsl.conf /etc/wsl.conf
COPY vamanager2-fetch-agents.service /etc/systemd/system/vamanager2-fetch-agents.service
COPY fetch-agents.sh /usr/local/bin/vamanager2-fetch-agents
COPY vamanager2-node.service /etc/systemd/system/vamanager2-node.service

RUN chmod 0755 /usr/local/bin/vamanager2-fetch-agents \
 && install -d -m 0700 /etc/vamanager2 \
 && install -d /usr/local/lib/vamanager2/bin /var/lib/vamanager2 /var/log/vamanager2 \
 && systemctl enable docker.service containerd.service vamanager2-fetch-agents.service \
 && systemctl mask systemd-networkd-wait-online.service systemd-resolved.service \
      getty@tty1.service console-getty.service \
 && echo vamanager2 > /etc/hostname
