#!/usr/bin/env bash
# Isolated networking for one gVisor sandbox (runs as root, called by sandboxd).
#
#   sandbox-net up   <sandbox-id> <slot>
#   sandbox-net down <sandbox-id> <slot>
#
# Each sandbox gets a network namespace sbx-<id> joined to the host by a veth
# pair on its own /30 inside 10.200.0.0/16 (slot N -> 10.200.0.0 + 4N). gVisor
# takes over the inside interface with its own network stack. Traffic is
# NATed to the internet, but sandboxes cannot reach the host, each other,
# private/link-local ranges (incl. cloud metadata), or SMTP.
set -euo pipefail

action="${1:?usage: sandbox-net up|down <id> <slot>}"
id="${2:?missing sandbox id}"
slot="${3:?missing slot}"
[[ "$id" =~ ^[a-z0-9]+$ ]] || { echo "bad sandbox id" >&2; exit 2; }
[[ "$slot" =~ ^[0-9]+$ && "$slot" -lt 16384 ]] || { echo "bad slot" >&2; exit 2; }

POOL=10.200.0.0/16
ns="sbx-$id"
host_if="sbx${slot}h"
guest_if="sbx${slot}g"
base=$(( slot * 4 ))
host_ip="10.200.$(( base / 256 )).$(( base % 256 + 1 ))"
guest_ip="10.200.$(( base / 256 )).$(( base % 256 + 2 ))"

# ensure_rules installs the shared firewall rules once (idempotent).
ensure_rules() {
  sysctl -qw net.ipv4.ip_forward=1
  iptables -t nat -C POSTROUTING -s "$POOL" ! -d "$POOL" -j MASQUERADE 2>/dev/null \
    || iptables -t nat -A POSTROUTING -s "$POOL" ! -d "$POOL" -j MASQUERADE

  if ! iptables -nL SBX-EGRESS >/dev/null 2>&1; then
    iptables -N SBX-EGRESS
    iptables -A SBX-EGRESS -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
    for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 169.254.0.0/16 100.64.0.0/10 127.0.0.0/8 224.0.0.0/4; do
      iptables -A SBX-EGRESS -d "$net" -j REJECT
    done
    iptables -A SBX-EGRESS -p tcp -m multiport --dports 25,465,587 -j REJECT
    iptables -A SBX-EGRESS -j ACCEPT
  fi
  iptables -C FORWARD -s "$POOL" -j SBX-EGRESS 2>/dev/null || iptables -I FORWARD -s "$POOL" -j SBX-EGRESS
  iptables -C FORWARD -d "$POOL" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT 2>/dev/null \
    || iptables -I FORWARD -d "$POOL" -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
  # Sandboxes may not open connections to the host itself (sandboxd, SSH, ...).
  iptables -C INPUT -s "$POOL" -m conntrack --ctstate NEW -j DROP 2>/dev/null \
    || iptables -I INPUT -s "$POOL" -m conntrack --ctstate NEW -j DROP
}

case "$action" in
  up)
    ensure_rules
    ip netns add "$ns"
    ip link add "$host_if" type veth peer name "$guest_if"
    ip link set "$guest_if" netns "$ns"
    ip addr add "$host_ip/30" dev "$host_if"
    ip link set "$host_if" up
    ip -n "$ns" addr add "$guest_ip/30" dev "$guest_if"
    ip -n "$ns" link set "$guest_if" up
    ip -n "$ns" link set lo up
    ip -n "$ns" route add default via "$host_ip"
    ;;
  down)
    ip netns del "$ns" 2>/dev/null || true   # also removes the guest end
    ip link del "$host_if" 2>/dev/null || true
    ;;
  *)
    echo "unknown action $action" >&2
    exit 2
    ;;
esac
