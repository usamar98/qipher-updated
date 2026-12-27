#!/usr/bin/env bash
# Start a throwaway local sandboxd (gVisor, rootless, no network) and run the
# Python SDK end-to-end tests against it. sandboxd is always stopped after.
#
# Needs: .build/{sandboxd,envd} (make build), built templates (make templates)
# and runsc at $RUNSC (default: spike/.build/gvisor/pkg/runsc).
set -euo pipefail
cd "$(dirname "$0")/.."

runsc="${RUNSC:-$PWD/spike/.build/gvisor/pkg/runsc}"
data="${XDG_RUNTIME_DIR:-/tmp}/sandboxd-dev" # short path: Unix sockets max 108 bytes
port="${PORT:-18080}"
key="dev-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
mkdir -p "$data"

SANDBOXD_API_KEYS="$key" .build/sandboxd \
  -listen "127.0.0.1:$port" -domain 127.0.0.1 \
  -data-dir "$data" -templates-dir "$PWD/var/templates" \
  -envd "$PWD/.build/envd" -runsc "$runsc" >"$data/sandboxd.log" 2>&1 &
pid=$!
trap 'kill -TERM $pid 2>/dev/null; wait $pid 2>/dev/null || true' EXIT

for _ in $(seq 50); do
  curl -fs "http://127.0.0.1:$port/health" >/dev/null && break
  sleep 0.1
done

SANDBOX_API_URL="http://127.0.0.1:$port" SANDBOX_API_KEY="$key" PYTHONPATH=sdk/python \
  python3 -m unittest discover -s sdk/python/tests -v
