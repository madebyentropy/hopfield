#!/usr/bin/env bash
set -euo pipefail
umask 077

# run on hub, as root. no existing disks, networks, or domains are replaced.
[[ $EUID == 0 && $(uname -m) == x86_64 && -c /dev/kvm ]] || {
  echo 'requires root on an x86_64 Linux host with /dev/kvm' >&2
  exit 1
}
[[ $# == 1 && $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
  echo 'usage: sudo bash provision.sh HOME_PUBLIC_IPV4' >&2
  exit 1
}
IFS=. read -r -a octets <<< "$1"
for octet in "${octets[@]}"; do
  ((10#$octet <= 255)) || exit 1
done
[[ $(hostname -s) == hub ]] || { echo 'this setup is specific to hub' >&2; exit 1; }
mountpoint -q /mnt/nvme || { echo '/mnt/nvme must already be mounted' >&2; exit 1; }
[[ ! -e /mnt/nvme/tnl-ci && ! -e /etc/tnl-ci ]] || {
  echo 'CI setup already exists; inspect it instead of overwriting it' >&2
  exit 1
}
available=$(df -B1 --output=avail /mnt/nvme | tail -1)
((available > 250 * 1024 * 1024 * 1024)) || {
  echo 'requires 250 GiB free on /mnt/nvme' >&2
  exit 1
}
source_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
uplink=$(ip -4 route show default | awk 'NR == 1 {print $5}')
[[ $uplink =~ ^[a-zA-Z0-9_-]+$ ]] || { echo 'cannot identify uplink' >&2; exit 1; }

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends \
  qemu-kvm qemu-utils libvirt-daemon-system libvirt-clients virtinst \
  cloud-image-utils nftables jq curl ca-certificates
virsh -c qemu:///system list --all --name | grep -Fxq hub-tnl-ci && exit 1
virsh -c qemu:///system net-list --all --name | grep -Fxq tnl-ci && exit 1
ip link show virbr-tnl-ci >/dev/null 2>&1 && exit 1
ip -4 route show | grep -q '10\.231\.0\.' && {
  echo '10.231.0.0/30 overlaps an existing route' >&2
  exit 1
}

install -d -m 0755 /etc/tnl-ci /usr/local/libexec/tnl-ci
install -m 0755 "$source_dir/guest-exec.sh" /usr/local/libexec/tnl-ci/guest-exec
# retain the original rules for review/recovery; never use a global flush.
nft list ruleset > /etc/tnl-ci/host-rules-before.nft
sed -e "s/@WAN_IPV4@/$1/g" -e "s/@UPLINK@/$uplink/g" \
  "$source_dir/firewall.nft" > /etc/tnl-ci/firewall.nft
nft --check --file /etc/tnl-ci/firewall.nft
cat > /etc/systemd/system/tnl-ci-firewall.service <<'UNIT'
[Unit]
Description=Block CI access to the host and private networks
Before=tnl-ci-vm.service libvirt-guests.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft --file /etc/tnl-ci/firewall.nft
ExecReload=/usr/sbin/nft --file /etc/tnl-ci/firewall.nft
# stopping this service deliberately leaves the blocking rules in place.

[Install]
WantedBy=multi-user.target
UNIT
install -d -m 0755 /etc/systemd/system/libvirt-guests.service.d
cat > /etc/systemd/system/libvirt-guests.service.d/tnl-ci.conf <<'UNIT'
[Unit]
Requires=tnl-ci-firewall.service
After=tnl-ci-firewall.service
UNIT
systemctl daemon-reload
systemctl enable --now tnl-ci-firewall.service

# a static guest address avoids exposing host DHCP or DNS services.
cat > /etc/tnl-ci/network.xml <<XML
<network>
  <name>tnl-ci</name>
  <forward mode='nat' dev='$uplink'/>
  <bridge name='virbr-tnl-ci' stp='off' delay='0'/>
  <dns enable='no'/>
  <ip address='10.231.0.1' netmask='255.255.255.252'/>
</network>
XML
virsh -c qemu:///system net-define /etc/tnl-ci/network.xml
virsh -c qemu:///system net-autostart tnl-ci
virsh -c qemu:///system net-start tnl-ci

install -d -o libvirt-qemu -g kvm -m 0750 /mnt/nvme/tnl-ci
cd /mnt/nvme/tnl-ci
image=noble-server-cloudimg-amd64.img
base=https://cloud-images.ubuntu.com/noble/current
curl --fail --location --retry 3 "$base/SHA256SUMS" -o SHA256SUMS
curl --fail --location --retry 3 "$base/$image" -o "$image"
grep -E "^[0-9a-f]{64} [ *]$image$" SHA256SUMS | sha256sum --check -
qemu-img convert -f qcow2 -O qcow2 "$image" ci.qcow2
qemu-img resize ci.qcow2 200G
cat > meta-data <<'META'
instance-id: hub-tnl-ci-1
local-hostname: hub-tnl-ci
META
cat > network-config <<'NET'
version: 2
ethernets:
  ci:
    match:
      macaddress: "52:54:00:74:6e:6c"
    set-name: enp1s0
    addresses: [10.231.0.2/30]
    routes:
      - to: default
        via: 10.231.0.1
    nameservers:
      addresses: [1.1.1.1, 9.9.9.9]
    dhcp4: false
    dhcp6: false
    accept-ra: false
NET
cat > user-data <<'CLOUD'
#cloud-config
users: []
disable_root: true
ssh_pwauth: false
package_update: true
packages: [qemu-guest-agent]
swap:
  filename: /swapfile
  size: 4294967296
  maxsize: 4294967296
write_files:
CLOUD
for script in guest-setup.sh register.sh; do
  {
    printf '  - path: /root/tnl-ci/%s\n    permissions: "0700"\n    encoding: b64\n    content: ' "$script"
    base64 -w0 "$source_dir/$script"
    printf '\n'
  } >> user-data
done
cat >> user-data <<'CLOUD'
runcmd:
  - [systemctl, start, qemu-guest-agent]
  - [bash, /root/tnl-ci/guest-setup.sh]
CLOUD
cloud-localds --network-config=network-config seed.iso user-data meta-data
chown libvirt-qemu:kvm ci.qcow2 seed.iso
chmod 0600 ci.qcow2 seed.iso

virt-install --connect qemu:///system --name hub-tnl-ci \
  --memory 20480 --vcpus 14 --cpu host-passthrough,vmx=off \
  --cputune shares=512 --blkiotune weight=200 \
  --import --os-variant ubuntu24.04 --graphics none \
  --console pty,target_type=serial \
  --channel unix,target_type=virtio,name=org.qemu.guest_agent.0 \
  --network network=tnl-ci,model=virtio,mac=52:54:00:74:6e:6c,target=tnlici0 \
  --disk path=/mnt/nvme/tnl-ci/ci.qcow2,format=qcow2,bus=virtio \
  --disk path=/mnt/nvme/tnl-ci/seed.iso,device=cdrom,readonly=on \
  --print-xml > /etc/tnl-ci/domain.xml
virsh -c qemu:///system define /etc/tnl-ci/domain.xml

# do not use domain autostart: the firewall must load before the VM starts.
cat > /etc/systemd/system/tnl-ci-vm.service <<'UNIT'
[Unit]
Description=Persistent tnl CI virtual machine
Requires=tnl-ci-firewall.service
After=tnl-ci-firewall.service network-online.target
Wants=network-online.target
RequiresMountsFor=/mnt/nvme/tnl-ci

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStartPre=/usr/sbin/nft --file /etc/tnl-ci/firewall.nft
ExecStart=/usr/bin/virsh -c qemu:///system start hub-tnl-ci
ExecStop=/usr/bin/virsh -c qemu:///system shutdown hub-tnl-ci

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now tnl-ci-vm.service
printf '%s\n' 'VM started. Wait for cloud-init, then verify isolation before registering runners.'
