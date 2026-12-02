#!/usr/bin/env bash
set -euo pipefail
[[ $EUID == 0 && $(hostname -s) == hub ]] || exit 1
guest=/usr/local/libexec/tnl-ci/guest-exec
"$guest" /usr/bin/test -f /var/lib/tnl-ci-ready
"$guest" /usr/bin/docker info >/dev/null
"$guest" /usr/bin/docker compose version
"$guest" /usr/bin/google-chrome --version
"$guest" /usr/bin/curl --fail --silent --show-error --max-time 15 https://github.com/robots.txt >/dev/null
systemctl is-enabled tnl-ci-firewall.service tnl-ci-vm.service
systemctl is-active tnl-ci-firewall.service
nft list table bridge tnl_ci >/dev/null

blocked_packets() {
  nft --json list table inet tnl_ci |
    jq '[.nftables[].rule? | select(.chain == "before_nat" or .chain == "host_input") |
         .expr[]? | .counter.packets? // empty] | add // 0'
}
# a failed connection alone proves nothing; require the host's drop counter too.
for destination in \
  10.231.0.1:22 192.168.86.86:2283 192.168.86.1:80 \
  100.109.141.76:22 100.100.100.100:53 172.17.0.1:2375 169.254.169.254:80; do
  before=$(blocked_packets)
  "$guest" /bin/bash -c \
    "if /usr/bin/nc -z -w 2 '${destination%:*}' '${destination##*:}'; then exit 1; fi"
  after=$(blocked_packets)
  ((after > before)) || { echo "no host firewall drop observed for $destination" >&2; exit 1; }
done

# send a valid IPv6 frame directly: an absent IPv6 route must not count as proof.
blocked_ipv6() {
  nft --json list table bridge tnl_ci |
    jq '[.nftables[].rule? | select(any(.expr[]?; .match.right? == "ip6")) |
         .expr[]?.counter.packets? // empty] | add // 0'
}
before=$(blocked_ipv6)
mac=$(cat /sys/class/net/virbr-tnl-ci/address)
"$guest" /usr/bin/python3 -c '
import ipaddress
import socket
import struct
import sys
header = struct.pack("!IHBB16s16s", 6 << 28, 0, 59, 64,
                     ipaddress.IPv6Address("fe80::2").packed,
                     ipaddress.IPv6Address("fe80::1").packed)
frame = bytes.fromhex(sys.argv[1].replace(":", "") + "525400746e6c86dd") + header
with socket.socket(socket.AF_PACKET, socket.SOCK_RAW) as connection:
    connection.bind(("enp1s0", 0))
    connection.send(frame)
' "$mac"
after=$(blocked_ipv6)
((after > before)) || { echo 'no host IPv6 drop observed' >&2; exit 1; }
if virsh -c qemu:///system dumpxml hub-tnl-ci | grep -q '<filesystem'; then
  echo 'unexpected shared host filesystem' >&2
  exit 1
fi
printf '%s\n' 'host/private IPv4 and raw IPv6 blocked from guest root; public HTTPS and Docker work.'
printf '%s\n' 'Repeat after a planned guest/host reboot, then qualify a concurrent setup-PR run before merging.'
