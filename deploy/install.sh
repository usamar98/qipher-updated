#!/usr/bin/env bash
# Install VetoProtocol Sandbox on a fresh Ubuntu 24.04 / Debian 12+ VPS.
# Run as root from the unpacked release (made with `make dist`):
#
#   sudo ./deploy/install.sh --domain sandbox.example.com
#
# Before running, point DNS at this server:
#   A  sandbox.example.com    -> <server IP>
#   A  *.sandbox.example.com  -> <server IP>   (preview URLs)
#
# Safe to re-run: binaries, templates and services are updated in place and
# an existing /etc/sandboxd/sandboxd.env (with the API key) is kept.
set -euo pipefail
cd "$(dirname "$0")/.."

GVISOR_RELEASE="${GVISOR_RELEASE:-20261019}"
DOMAIN=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --domain) DOMAIN="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

die() { echo "install: $*" >&2; exit 1; }
step() { echo; echo "==> $*"; }

[[ $EUID -eq 0 ]] || die "run as root"
[[ -n "$DOMAIN" ]] || die "--domain is required"
[[ -x bin/sandboxd && -x bin/envd ]] || die "bin/sandboxd and bin/envd not found; run from the unpacked release"

step "Installing packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -y -q podman caddy iptables iproute2 curl ca-certificates bzip2

step "Installing gVisor release $GVISOR_RELEASE"
arch="$(uname -m)"
url="https://storage.googleapis.com/gvisor/releases/release/$GVISOR_RELEASE/$arch"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "$url/gvisor.tar.bz2" -o "$tmp/gvisor.tar.bz2"
curl -fsSL "$url/gvisor.tar.bz2.sha512" -o "$tmp/gvisor.tar.bz2.sha512"
(cd "$tmp" && sha512sum -c gvisor.tar.bz2.sha512)
mkdir -p "$tmp/pkg" && tar -xjf "$tmp/gvisor.tar.bz2" -C "$tmp/pkg"
rm -rf /usr/local/lib/gvisor && mv "$tmp/pkg" /usr/local/lib/gvisor
ln -sf /usr/local/lib/gvisor/runsc /usr/local/bin/runsc
runsc --version | head -1

step "Installing sandboxd and envd"
systemctl stop sandboxd 2>/dev/null || true
install -D -m 0755 bin/sandboxd /usr/local/bin/sandboxd
install -D -m 0755 bin/envd /usr/local/lib/sandboxd/envd
install -D -m 0755 deploy/sandbox-net.sh /usr/local/lib/sandboxd/sandbox-net

step "Building sandbox templates (takes a few minutes the first time)"
mkdir -p /var/lib/sandboxd/templates
for dir in templates/*/; do
  TEMPLATES_DIR=/var/lib/sandboxd/templates scripts/build-template.sh "$(basename "$dir")"
done

step "Writing configuration"
mkdir -p /etc/sandboxd
if [[ ! -f /etc/sandboxd/sandboxd.env ]]; then
  key="sk_$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  (umask 077 && cat >/etc/sandboxd/sandboxd.env <<EOF
SANDBOXD_API_KEYS=$key
SANDBOXD_DOMAIN=$DOMAIN
SANDBOXD_NETWORK=isolated
SANDBOXD_MAX_SANDBOXES=2
SANDBOXD_DEFAULT_TEMPLATE=code-interpreter
SANDBOXD_DEFAULT_TIMEOUT=5m
SANDBOXD_MAX_TIMEOUT=1h
SANDBOXD_VCPUS=1
SANDBOXD_MEMORY_MIB=1024
EOF
  )
  echo "created /etc/sandboxd/sandboxd.env with a new API key"
else
  sed -i "s/^SANDBOXD_DOMAIN=.*/SANDBOXD_DOMAIN=$DOMAIN/" /etc/sandboxd/sandboxd.env
  echo "kept existing /etc/sandboxd/sandboxd.env"
fi

step "Starting sandboxd"
install -m 0644 deploy/sandboxd.service /etc/systemd/system/sandboxd.service
systemctl daemon-reload
systemctl enable --now sandboxd
for _ in $(seq 30); do
  curl -fs http://127.0.0.1:8080/health >/dev/null && break
  sleep 1
done
curl -fs http://127.0.0.1:8080/health || die "sandboxd did not start; see: journalctl -u sandboxd"
echo

step "Configuring Caddy (HTTPS)"
if [[ -f /etc/caddy/Caddyfile ]] && ! cmp -s deploy/Caddyfile /etc/caddy/Caddyfile; then
  cp /etc/caddy/Caddyfile "/etc/caddy/Caddyfile.bak.$(date +%s)"
fi
install -m 0644 deploy/Caddyfile /etc/caddy/Caddyfile
systemctl enable caddy >/dev/null
systemctl restart caddy

if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
  step "Opening ports 80 and 443 in ufw"
  ufw allow 80/tcp
  ufw allow 443/tcp
fi

cat <<EOF

Done.

  Web app:      https://$DOMAIN   (open sign-up; to require an invite code,
                add SANDBOXD_SIGNUP_CODE=<code> to /etc/sandboxd/sandboxd.env and restart)
  Preview URLs: https://<port>-<sandbox-id>.$DOMAIN
  Admin key:    grep SANDBOXD_API_KEYS /etc/sandboxd/sandboxd.env   (sees all sandboxes)
  Logs:         journalctl -u sandboxd -f

Quick check:
  curl https://$DOMAIN/health
EOF
