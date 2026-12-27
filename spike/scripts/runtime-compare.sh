#!/usr/bin/env bash
# Compare gVisor (systrap platform, the no-KVM mode a Hostinger VPS needs)
# against Firecracker snapshot restore. Both use the same python:3.12-slim
# rootfs; every run starts a fresh sandbox, runs one command, and tears it down.
#
#   scripts/runtime-compare.sh [runs-per-workload]
set -euo pipefail
cd "$(dirname "$0")/.."
runs="${1:-10}"
runsc="$PWD/.build/gvisor/pkg/runsc"
bundle="$PWD/.build/gvisor/bundle"

if [[ ! -d "$bundle/rootfs/usr" ]]; then
  mkdir -p "$bundle/rootfs"
  tar -xf .build/rootfs.tar -C "$bundle/rootfs" 2>/dev/null || true
fi
if [[ ! -f "$bundle/spec.json" ]]; then
  (cd "$bundle" && "$runsc" spec && mv config.json spec.json)
fi

declare -A workloads=(
  [1-start-echo]='echo ok'
  [2-python-start]='python3 -c "print(1)"'
  [3-file-io-2000-files]='python3 -c "import os; [open(f\"/tmp/f{i}\",\"w\").write(\"x\"*512) for i in range(2000)]; print(sum(len(open(f\"/tmp/f{i}\").read()) for i in range(2000)))"'
  [4-cpu-10M-loop]='python3 -c "print(sum(range(10**7)))"'
)

# median of newline-separated millisecond values on stdin
median() { sort -n | awk '{a[NR]=$1} END {print a[int((NR+1)/2)]}'; }
now_ms() { date +%s%3N; }

gvisor_once() {
  local id="cmp-$$-$RANDOM"
  jq --arg c "$1" '.process.terminal = false
    | .process.args = ["/bin/sh", "-c", $c]
    | .process.env = ["PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/root"]
    | .root.readonly = false' "$bundle/spec.json" >"$bundle/config.json"
  local t0; t0=$(now_ms)
  (cd "$bundle" && "$runsc" --rootless --network=none --platform=systrap --ignore-cgroups run "$id" >/dev/null)
  echo $(( $(now_ms) - t0 ))
}

firecracker_once() {
  local t0; t0=$(now_ms)
  .build/fcctl run -- "$1" >/dev/null 2>&1
  echo $(( $(now_ms) - t0 ))
}

printf "%-24s %14s %14s %8s\n" "workload (median of $runs)" "firecracker" "gvisor-systrap" "ratio"
for name in $(printf '%s\n' "${!workloads[@]}" | sort); do
  cmd="${workloads[$name]}"
  fc=$(for _ in $(seq "$runs"); do firecracker_once "$cmd"; done | median)
  gv=$(for _ in $(seq "$runs"); do gvisor_once "$cmd"; done | median)
  printf "%-24s %12sms %12sms %7sx\n" "$name" "$fc" "$gv" "$(awk "BEGIN{printf \"%.1f\", $gv/$fc}")"
done
