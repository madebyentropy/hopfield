#!/usr/bin/env bash
set -euo pipefail
[[ $EUID == 0 && $(hostname -s) == hub-tnl-ci ]] || exit 1
export DEBIAN_FRONTEND=noninteractive

# install OS fixtures once, rather than racing eight apt invocations per run.
apt-get update
apt-get install -y --no-install-recommends \
  build-essential ca-certificates curl git gnupg jq unzip zip xz-utils rsync \
  python3 python3-venv pkg-config libssl-dev libsqlite3-dev libffi-dev \
  zlib1g-dev libbz2-dev libreadline-dev liblzma-dev libncurses-dev \
  openssh-server postgresql-client bash-completion zsh fish \
  docker.io docker-compose-v2 docker-buildx qemu-user-static \
  iproute2 iptables netcat-openbsd dnsutils sudo
install -d -m 0755 /etc/apt/keyrings
curl --fail --location --retry 3 https://dl.google.com/linux/linux_signing_key.pub |
  gpg --dearmor --yes -o /etc/apt/keyrings/google-chrome.gpg
echo 'deb [arch=amd64 signed-by=/etc/apt/keyrings/google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main' \
  > /etc/apt/sources.list.d/google-chrome.list
apt-get update
apt-get install -y --no-install-recommends google-chrome-stable
systemctl enable --now docker
systemctl disable --now ssh.service ssh.socket || true
install -d -m 0755 /run/sshd
echo 'd /run/sshd 0755 root root -' > /etc/tmpfiles.d/tnl-ci-sshd.conf
echo 'net.ipv4.ip_unprivileged_port_start=53' > /etc/sysctl.d/90-tnl-ci.conf
sysctl -p /etc/sysctl.d/90-tnl-ci.conf

# separate homes avoid tool-install races, not a security boundary: jobs have sudo.
for slot in $(seq -w 1 8); do
  user="runner$slot"
  id "$user" >/dev/null 2>&1 || useradd --create-home --shell /bin/bash --groups docker "$user"
  printf '%s ALL=(ALL) NOPASSWD: ALL\n' "$user" > "/etc/sudoers.d/tnl-ci-$user"
  chmod 0440 "/etc/sudoers.d/tnl-ci-$user"
  install -d -o "$user" -g "$user" -m 0755 "/opt/actions-runner/$slot"
done
visudo --check
docker info >/dev/null
docker compose version
docker buildx version
google-chrome --version
touch /var/lib/tnl-ci-ready
