#!/usr/bin/env bash
# Turn a built template ($TEMPLATES_DIR/<name>/rootfs) into a Firecracker root
# disk ($TEMPLATES_DIR/<name>/rootfs.ext4) with envd installed as init.
# Runs without root: files are re-owned to root inside the tarball and
# mke2fs (>= 1.47.1) builds the filesystem straight from it.
#
#   scripts/build-fc-image.sh code-interpreter [path/to/envd]
set -euo pipefail
cd "$(dirname "$0")/.."

name="${1:?usage: build-fc-image.sh <template> [envd]}"
envd="${2:-.build/envd}"
dir="${TEMPLATES_DIR:-var/templates}/$name"
[[ -d "$dir/rootfs" ]] || { echo "template not built: $dir/rootfs (run scripts/build-template.sh $name)" >&2; exit 1; }
[[ -x "$envd" ]] || { echo "envd not found at $envd (run make build)" >&2; exit 1; }

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/extra/usr/local/bin" "$tmp/extra/home/user"
cp "$envd" "$tmp/extra/usr/local/bin/envd"

tar -C "$dir/rootfs" --owner=0 --group=0 -cf "$tmp/rootfs.tar" .
tar -C "$tmp/extra" --owner=0 --group=0 -rf "$tmp/rootfs.tar" .

# Image size: content plus 50% and 512 MiB of free space for the sandbox.
used_mib=$(( $(du -sm "$dir/rootfs" | cut -f1) ))
size_mib=$(( used_mib * 3 / 2 + 512 ))
mkfs.ext4 -F -q -L rootfs -d "$tmp/rootfs.tar" "$tmp/rootfs.ext4" "${size_mib}M"
mv "$tmp/rootfs.ext4" "$dir/rootfs.ext4"
echo "build-fc-image: $dir/rootfs.ext4 (${size_mib} MiB)"
