#!/usr/bin/env bash
# Runs inside a fresh user + network namespace (see net-test.sh). Creates tap0,
# serves HTTP on the host side of it, then boots or restores a networked
# sandbox and has the guest fetch from the host over eth0.
#
#   net-ns.sh boot|restore SNAPSHOT_DIR
set -euo pipefail
mode="$1" snap="$2"

ip link set lo up
ip tuntap add tap0 mode tap
ip addr add 172.16.0.1/30 dev tap0
ip link set tap0 up

python3 -m http.server --bind 172.16.0.1 8000 >/dev/null 2>&1 &
trap 'kill $!' EXIT
sleep 0.3

if [[ "$mode" == boot ]]; then
  .build/fcctl boot -net -out "$snap"
fi
.build/fcctl run -snapshot "$snap" -- python3 -c \
  '"import urllib.request as u; print(\"guest -> host HTTP status:\", u.urlopen(\"http://172.16.0.1:8000/\", timeout=2).status)"'
