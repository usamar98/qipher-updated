#!/usr/bin/env bash
# Build a sandbox template from templates/<name>/Dockerfile into
# $TEMPLATES_DIR/<name>/rootfs (default var/templates). Uses podman when
# available, else docker. The new rootfs replaces the old one atomically, so
# running sandboxes keep their files.
#
#   scripts/build-template.sh code-interpreter
set -euo pipefail
cd "$(dirname "$0")/.."

name="${1:?usage: build-template.sh <template-name>}"
src="templates/$name"
out="${TEMPLATES_DIR:-var/templates}/$name"
[[ -f "$src/Dockerfile" ]] || { echo "no such template: $src/Dockerfile" >&2; exit 1; }

engine="$(command -v podman || command -v docker || true)"
[[ -n "$engine" ]] || { echo "need podman or docker" >&2; exit 1; }

image="sandbox-template-$name"
echo "build-template: building $image with $(basename "$engine")"
"$engine" build -q -t "$image" "$src" >/dev/null

mkdir -p "$out"
staging="$(mktemp -d "$out/.rootfs-XXXXXX")"
trap 'rm -rf "$staging"' EXIT
cid="$("$engine" create "$image")"
# Device nodes cannot be created without root; the runtime mounts /dev anyway.
"$engine" export "$cid" | tar -x -C "$staging" --exclude='dev/*' $( [[ $EUID -ne 0 ]] && echo --no-same-owner )
"$engine" rm "$cid" >/dev/null

if [[ -d "$out/rootfs" ]]; then
  mv "$out/rootfs" "$out/.rootfs-old"
fi
mv "$staging" "$out/rootfs"
rm -rf "$out/.rootfs-old"
trap - EXIT
echo "build-template: $out/rootfs ($(du -sh "$out/rootfs" | cut -f1))"
