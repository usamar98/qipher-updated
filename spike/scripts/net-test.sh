#!/usr/bin/env bash
# Rootless networking check. Every sandbox gets its own user + network
# namespace with an identical tap0, which is the production layout (minus the
# jailer, which needs real root). A snapshot taken in one namespace must
# restore with working networking in a brand-new one.
set -euo pipefail
cd "$(dirname "$0")/.."
snap=.build/snapshot-net

echo "== namespace A: boot with eth0, snapshot, restore"
unshare --user --map-root-user --net scripts/net-ns.sh boot "$snap"

for ns in B C; do
  echo "== namespace $ns: restore the same snapshot in a fresh namespace"
  unshare --user --map-root-user --net scripts/net-ns.sh restore "$snap"
done
