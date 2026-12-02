#!/usr/bin/env bash
set -euo pipefail
[[ ${1:-} == --tnl-test-tier=integration ]] || {
  echo 'requires --tnl-test-tier=integration in an isolated disposable container' >&2
  exit 1
}
shellcheck provision.sh guest-exec.sh guest-setup.sh register.sh verify.sh test-firewall.sh
trap 'kill "${server:-}" "${public_server:-}" 2>/dev/null || true; ip netns del guest; ip netns del public' EXIT
ip link set lo up
ip netns add guest
ip netns add public
ip link add virbr-tnl-ci type bridge
# a larger fixture subnet gives the spoofed source a valid return path.
ip address add 10.231.0.1/29 dev virbr-tnl-ci
ip link set virbr-tnl-ci up
ip link add tnlici0 type veth peer name eth0 netns guest
ip link set tnlici0 master virbr-tnl-ci
ip link set tnlici0 up
ip -n guest link set lo up
ip -n guest link set eth0 address 52:54:00:74:6e:6c
ip -n guest address add 10.231.0.2/29 dev eth0
ip -n guest link set eth0 up
ip -n guest route add default via 10.231.0.1
ip link add wan0 type veth peer name eth0 netns public
ip address add 11.0.0.1/24 dev wan0
ip link set wan0 up
ip -n public link set lo up
ip -n public address add 11.0.0.2/24 dev eth0
ip -n public address add 11.0.0.3/24 dev eth0
ip -n public link set eth0 up
ip -n public route add 10.231.0.0/29 via 11.0.0.1
[[ $(cat /proc/sys/net/ipv4/ip_forward) == 1 ]] || exit 1
for address in 192.168.86.86 100.109.141.76 172.17.0.1 169.254.169.254; do
  ip address add "$address/32" dev lo
done
sed -e 's/@WAN_IPV4@/11.0.0.3/g' -e 's/@UPLINK@/wan0/g' firewall.nft > /tmp/firewall.nft
python3 -m http.server 8080 --bind 0.0.0.0 >/dev/null 2>&1 &
server=$!
ip netns exec public python3 -m http.server 8080 --bind 0.0.0.0 >/dev/null 2>&1 &
public_server=$!
deadline=$((SECONDS + 10))
until nc -z -w 1 10.231.0.1 8080 && nc -z -w 1 11.0.0.2 8080; do
  ((SECONDS < deadline)) || { echo 'fixture listeners did not start' >&2; exit 1; }
done
for address in 10.231.0.1 192.168.86.86 100.109.141.76 172.17.0.1 169.254.169.254 11.0.0.2 11.0.0.3; do
  ip netns exec guest nc -z -w 1 "$address" 8080
done

nft --check --file /tmp/firewall.nft
nft --file /tmp/firewall.nft
# loading twice exercises atomic replacement without touching unrelated tables.
nft add table inet unrelated
nft --file /tmp/firewall.nft
nft list table inet unrelated >/dev/null

count_packets() {
  nft --json list table "$1" tnl_ci |
    jq '[.nftables[].rule?.expr[]?.counter.packets? // empty] | add // 0'
}
assert_blocked() {
  local family=$1 before after
  shift
  before=$(count_packets "$family")
  if ip netns exec guest "$@"; then
    echo "unexpected guest access: $*" >&2
    nft list ruleset >&2
    ip -n guest address show >&2
    exit 1
  fi
  after=$(count_packets "$family")
  ((after > before)) || { echo "no firewall drop observed: $*" >&2; exit 1; }
}
for address in 10.231.0.1 192.168.86.86 100.109.141.76 172.17.0.1 169.254.169.254 11.0.0.3; do
  assert_blocked inet nc -z -w 1 "$address" 8080
done
ip netns exec guest nc -z -w 1 11.0.0.2 8080

# a guest root process cannot bypass source restrictions or use another NIC.
ip -n guest address add 10.231.0.3/29 dev eth0
assert_blocked bridge nc -s 10.231.0.3 -z -w 1 11.0.0.2 8080
ip -n guest link set eth0 address 52:54:00:00:00:01
assert_blocked bridge nc -z -w 1 11.0.0.2 8080
ip -n guest link set eth0 address 52:54:00:74:6e:6c

# test IPv6 against a known reachable listener, not merely an absent guest route.
ip -6 address add fd00:231::1/64 dev virbr-tnl-ci nodad
ip -n guest -6 address add fd00:231::2/64 dev eth0 nodad
nft delete table bridge tnl_ci
nft delete table inet tnl_ci
ip netns exec guest ping -6 -c 1 -W 1 fd00:231::1 >/dev/null
nft --file /tmp/firewall.nft
assert_blocked bridge ping -6 -c 1 -W 1 fd00:231::1
nft --json list table bridge tnl_ci |
  jq --exit-status '[.nftables[].rule? | select(any(.expr[]?; .match.right? == "ip6")) |
                    .expr[]?.counter.packets? // empty] | add > 0' >/dev/null
printf '%s\n' 'firewall passed: private/host/WAN blocking, public egress, source spoofing, IPv6, reload isolation'
