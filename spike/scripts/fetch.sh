#!/usr/bin/env bash
# Download the Firecracker binary and a guest kernel from Firecracker's
# official release and CI artifact buckets into .build/bin.
set -euo pipefail

FC_VERSION="${FC_VERSION:-v1.10.1}"
CI_VERSION="${FC_VERSION%.*}" # v1.10.1 -> v1.10
ARCH="$(uname -m)"
BIN_DIR="${BIN_DIR:-.build/bin}"

mkdir -p "$BIN_DIR"

if [[ ! -x "$BIN_DIR/firecracker" ]]; then
  echo "fetch: firecracker $FC_VERSION"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  curl -fsSL "https://github.com/firecracker-microvm/firecracker/releases/download/${FC_VERSION}/firecracker-${FC_VERSION}-${ARCH}.tgz" \
    | tar -xz -C "$tmp"
  install -m 0755 "$tmp/release-${FC_VERSION}-${ARCH}/firecracker-${FC_VERSION}-${ARCH}" "$BIN_DIR/firecracker"
fi

if [[ ! -f "$BIN_DIR/vmlinux" ]]; then
  # Path-style URL: the bucket name has dots, which breaks virtual-host TLS.
  key="$(curl -fsSL "https://s3.amazonaws.com/spec.ccfc.min/?prefix=firecracker-ci/${CI_VERSION}/${ARCH}/vmlinux-6.1&list-type=2" \
    | grep -oP "(?<=<Key>)firecracker-ci/${CI_VERSION}/${ARCH}/vmlinux-6\.1\.[0-9]+(?=</Key>)" \
    | sort -V | tail -1)"
  if [[ -z "$key" ]]; then
    echo "fetch: no guest kernel found for ${CI_VERSION}/${ARCH}" >&2
    exit 1
  fi
  echo "fetch: kernel $key"
  curl -fsSL "https://s3.amazonaws.com/spec.ccfc.min/${key}" -o "$BIN_DIR/vmlinux"
fi

"$BIN_DIR/firecracker" --version | head -1
