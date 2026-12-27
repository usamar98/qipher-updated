#!/usr/bin/env python3
"""Security checks against a live VetoProtocol Sandbox server: network
isolation, sandbox-to-sandbox and host isolation, memory/disk/CPU/process
limits, lifetime and auth. Needs an admin API key and both sandbox slots free;
it runs a capped fork bomb, so run it when nobody else is using the server.

    SANDBOX_API_URL=https://<domain> SANDBOX_API_KEY=<admin key> SANDBOX_HOST_IP=<server IP> \
        PYTHONPATH=sdk/python python3 scripts/security-checks.py
"""
import json
import os
import socket
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request

from vetoprotocol_sandbox import Sandbox, SandboxError

API = os.environ["SANDBOX_API_URL"].rstrip("/")
HOST_IP = os.environ["SANDBOX_HOST_IP"]
results = []


def check(group, name, ok, detail=""):
    results.append((group, name, ok, detail))
    print(f"{'PASS' if ok else 'FAIL'}  [{group}] {name}  {detail}", flush=True)


# Python connect test (the image has no curl). Prints OPEN / BLOCKED:<reason>.
CONNECT = r'''python3 - "$@" <<'PY'
import socket, sys
host, port = sys.argv[1], int(sys.argv[2])
try:
    socket.create_connection((host, port), timeout=4).close(); print("OPEN")
except Exception as e:
    print("BLOCKED:" + type(e).__name__)
PY'''
MY_IP = "python3 -c \"import socket;s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM);s.connect(('1.1.1.1',53));print(s.getsockname()[0])\""
PROCS = "for f in /proc/[0-9]*/comm; do cat $f; done 2>/dev/null | sort -u | tr '\\n' ' '"


def connect(sbx, host, port):
    return sbx.commands.run(f"set -- {host} {port}\n{CONNECT}", timeout=15).stdout.strip()


_api = urllib.parse.urlsplit(API)
_api_addr = socket.getaddrinfo(_api.hostname, _api.port or 443, type=socket.SOCK_STREAM)[0][4][:2]


def health_ms():
    """Time one /health request. The address is resolved once, so slow DNS on
    the machine running the checks is not mistaken for a slow server."""
    start = time.monotonic()
    try:
        raw = socket.create_connection(_api_addr, timeout=20)
        sock = ssl.create_default_context().wrap_socket(raw, server_hostname=_api.hostname) if _api.scheme == "https" else raw
        with sock:
            sock.sendall(f"GET /health HTTP/1.1\r\nHost: {_api.hostname}\r\nConnection: close\r\n\r\n".encode())
            if not sock.recv(64).startswith(b"HTTP/1.1 200"):
                return float("inf")
        return (time.monotonic() - start) * 1000
    except Exception:
        return float("inf")


a = Sandbox.create("code-interpreter", timeout=600)
b = Sandbox.create("code-interpreter", timeout=600)
print(f"sandboxes A={a.sandbox_id} B={b.sandbox_id}")
try:
    # ------------------------------------------------------------ network
    r = a.commands.run("python3 -c \"import urllib.request as u; print(u.urlopen('https://pypi.org/simple/pip/', timeout=10).status)\"", timeout=30)
    check("network", "internet works (pypi.org over HTTPS)", r.stdout.strip() == "200", r.stdout.strip() or r.stderr[-120:])
    for name, host, port in [
        ("cloud metadata 169.254.169.254:80", "169.254.169.254", 80),
        (f"host public IP {HOST_IP}:22 (SSH)", HOST_IP, 22),
        (f"host public IP {HOST_IP}:443 (Caddy)", HOST_IP, 443),
        ("loopback 127.0.0.1:8080 (sandboxd port on the host)", "127.0.0.1", 8080),
        ("private network 10.0.0.1:80", "10.0.0.1", 80),
        ("private network 192.168.1.1:80", "192.168.1.1", 80),
        ("SMTP smtp.gmail.com:25", "smtp.gmail.com", 25),
        ("SMTP smtp.gmail.com:587", "smtp.gmail.com", 587),
    ]:
        out = connect(a, host, port)
        check("network", f"blocked: {name}", out.startswith("BLOCKED"), out)
    a_ip = a.commands.run(MY_IP).stdout.strip()
    gw = a_ip.rsplit(".", 1)[0] + "." + str(int(a_ip.rsplit(".", 1)[1]) - 1)  # host end of the veth pair
    for port in (22, 8080, 443):
        out = connect(a, gw, port)
        check("network", f"blocked: host side of the sandbox link {gw}:{port}", out.startswith("BLOCKED"), out)

    # ------------------------------------------------------- cross-sandbox
    srv = b.commands.run("python3 -m http.server 8000", background=True, timeout=None)
    time.sleep(1.5)
    b_ip = b.commands.run(MY_IP).stdout.strip()
    own = connect(b, "127.0.0.1", 8000)
    check("cross-sandbox", "control: B's server is up (B reaches itself)", own == "OPEN", own)
    out = connect(a, b_ip, 8000)
    check("cross-sandbox", f"A ({a_ip}) cannot reach B's server ({b_ip}:8000)", out.startswith("BLOCKED"), out)
    b.files.write("secret.txt", "only-in-B")
    out = a.commands.run("grep -rl only-in-B /home /tmp /root /var /etc 2>/dev/null | head -3; echo done", timeout=60).stdout
    check("cross-sandbox", "A cannot find B's files", out.strip() == "done", out.strip()[:80])
    srv.kill()

    # ------------------------------------------------------- host isolation
    out = a.commands.run("dmesg 2>/dev/null | head -2; uname -r").stdout
    check("host isolation", "runs on gVisor's kernel, not the host kernel", "gVisor" in out, out.replace("\n", " | ")[:110])
    out = a.commands.run(PROCS).stdout
    bad = [p for p in ("sandboxd", "caddy", "sshd", "systemd", "runsc") if p in out]
    check("host isolation", "no host processes visible", not bad and out.strip() != "", out[:120])
    out = a.commands.run("for p in /etc/sandboxd /usr/local/bin/sandboxd /var/lib/sandboxd /root/.ssh; do [ -e $p ] && echo FOUND:$p; done; echo checked").stdout
    check("host isolation", "host files (config, database, SSH keys) absent", "FOUND" not in out, out.replace("\n", " ")[:120])
    out = a.commands.run("ls /dev | tr '\\n' ' '").stdout
    check("host isolation", "no host devices (disks, kvm, memory) in /dev", not any(d in out.split() for d in ("sda", "vda", "kvm", "mem", "kmem")), out[:140])

    # ------------------------------------------------------------ resources
    before = health_ms()
    ex = a.run_code("x = []\nfor i in range(40):\n    x.append(b'\\x01' * (64 * 1024 * 1024))\nlen(x)", timeout=120)
    check("resources", "memory bomb (2.5 GB) is stopped by the 1 GB limit", ex.error is not None,
          ex.error.name + ": " + ex.error.value[:80] if ex.error else f"no error, result {ex.text}")
    check("resources", "sandbox A still works after the memory bomb", a.commands.run("echo alive").stdout.strip() == "alive")
    h = health_ms()
    check("resources", "server healthy after the memory bomb", h < 2000, f"/health {h:.0f} ms (before {before:.0f} ms)")
    a.restart_code_kernel()

    # CPU burn in A for ~15 s while timing the server and sandbox B.
    burn = a.commands.run("for i in 1 2 3 4; do (while :; do :; done) & done; sleep 15; kill 0", background=True, timeout=30)
    time.sleep(2)
    hs, bs = [], []
    for _ in range(5):
        hs.append(health_ms())
        t = time.monotonic()
        b.commands.run("true")
        bs.append((time.monotonic() - t) * 1000)
        time.sleep(1)
    burn.kill()
    check("resources", "server responsive while A burns CPU", max(hs) < 2000, f"/health max {max(hs):.0f} ms")
    check("resources", "sandbox B responsive while A burns CPU", max(bs) < 3000, f"B command max {max(bs):.0f} ms")

    r = a.commands.run("for i in $(seq 500); do sleep 30 & done; sleep 1; ls -d /proc/[0-9]* | wc -l; kill $(jobs -p) 2>/dev/null; true", timeout=60)
    check("resources", "500 processes in a sandbox are handled (bounded, not a fork bomb)", r.exit_code == 0, f"processes: {r.stdout.strip()}")
    h = health_ms()
    check("resources", "server healthy after 500 processes", h < 2000, f"/health {h:.0f} ms")

    # ------------------------------------------------------------ limits
    try:
        c = Sandbox.create("code-interpreter", timeout=60)
        c.kill()
        check("limits", "a 3rd sandbox is refused (max 2 on this server)", False, "created")
    except SandboxError as e:
        check("limits", "a 3rd sandbox is refused (max 2 on this server)", True, f"{e.status} {e.message}")
finally:
    a.kill()
    b.kill()

# Disk fill and fork bomb, each in a fresh sandbox: both should stop only
# that sandbox, with a clear reason, and free its slot.
def stopped_cleanly(sbx):
    try:
        sbx.commands.run("echo alive", timeout=20)
        return False, "still answers"
    except SandboxError as e:
        return e.status in (404, 410), f"{e.status} {e.message[:110]}"


def sample_health(seconds, every=2):
    hs = []
    for _ in range(int(seconds / every)):
        time.sleep(every)
        hs.append(health_ms())
    return hs


d = Sandbox.create("code-interpreter", timeout=300)
d.commands.run("head -c 2600000000 /dev/urandom > /home/user/fill", background=True, timeout=180)
hs = sample_health(30)  # during the fill and the cleanup after the sandbox is stopped
ok, detail = stopped_cleanly(d)
check("resources", "disk fill (2.5 GB): only that sandbox is stopped, with a clear reason", ok, detail)
check("resources", "server responsive during and after the disk fill", max(hs) < 3000, f"/health max {max(hs):.0f} ms")
d.kill()
time.sleep(5)

f = Sandbox.create("code-interpreter", timeout=300)
f.commands.run("timeout 20 bash -c 'bomb(){ bomb | bomb & }; bomb'; sleep 25", background=True, timeout=60)
hs = sample_health(24)
check("resources", "server responsive during a fork bomb", max(hs) < 3000, f"/health max {max(hs):.0f} ms")
try:
    f.commands.run("true", timeout=30)
    ok, detail = True, "sandbox survived"
except SandboxError as e:
    ok, detail = e.status in (404, 410), f"sandbox stopped: {e.status} {e.message[:90]}"
check("resources", "fork bomb contained to its sandbox", ok, detail)
f.kill()
time.sleep(2)
try:
    Sandbox.create("code-interpreter", timeout=60).kill()
    check("limits", "slots are free again after the stopped sandboxes", True)
except SandboxError as e:
    check("limits", "slots are free again after the stopped sandboxes", False, f"{e.status} {e.message}")

# Lifetime: a sandbox is killed when its time runs out.
short = Sandbox.create("code-interpreter", timeout=10)
time.sleep(25)
check("limits", "a sandbox is killed when its lifetime (10 s) ends", not short.is_running())
short.kill()


# ---------------------------------------------------------------- auth
def status(path, key):
    req = urllib.request.Request(API + path, headers={"X-API-Key": key} if key is not None else {})
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code


for name, path, key in [
    ("API without a key is refused", "/sandboxes", None),
    ("API with a wrong key is refused", "/sandboxes", "sk-wrong"),
    ("sandbox envd API without a key is refused", f"/sandboxes/{a.sandbox_id}/envd/files/list", None),
]:
    code = status(path, key)
    check("auth", name, code == 401, str(code))

passed = sum(1 for r in results if r[2])
print(f"\n{passed}/{len(results)} checks passed")
with open(os.environ.get("SECURITY_RESULTS", "security-results.json"), "w") as f:
    json.dump(results, f, indent=1)
