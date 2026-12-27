# VetoProtocol Sandbox

Secure, instant cloud sandboxes for AI agents, part of the VetoProtocol product family (same brand as [app.vetoprotocol.live](https://app.vetoprotocol.live)) and similar to [e2b.dev](https://e2b.dev). Agents start an isolated Linux sandbox through an API, run commands and Python code in it, read and write files, and open preview URLs for apps running inside it. Each sandbox is destroyed when it is killed or its timeout ends.

```python
from vetoprotocol_sandbox import Sandbox

with Sandbox.create("code-interpreter", timeout=300) as sbx:   # ready in ~50 ms
    sbx.files.write("data.csv", "x\n1\n2\n3\n")
    ex = sbx.run_code("import pandas as pd\ndf = pd.read_csv('data.csv')\nint(df.x.sum())")
    print(ex.text)                                   # 6
    print(sbx.commands.run("python3 --version").stdout)
    print(sbx.get_url(3000))                         # https://3000-<id>.<domain>
```

## Web app

sandboxd serves the web app at `https://<domain>/`, styled like the VetoProtocol dashboard (dark theme, Inter + JetBrains Mono, bundled locally):
- **Accounts:** sign up with email and password, or with **MetaMask** (Sign-In with Ethereum, the same flow and message format as the VetoProtocol dashboard). Sign-up is open. To make it invite-only, set `SANDBOXD_SIGNUP_CODE`; new accounts of either kind then need that code. Wallet-only accounts cannot be recovered, and the sign-in screen warns about this before the wallet connects.
- **Overview:** running sandboxes, usage for the last 30 days, and a quickstart.
- **Playground:** start a sandbox in the browser and use it through four tabs:
  - **Python:** live output, charts and tables.
  - **Terminal:** a full interactive terminal (xterm.js): `top`, `vim`, a Python REPL and Ctrl+C all work, and the shell keeps running if you leave the tab or reload.
  - **Files:** browse, edit and upload; the list updates live when files change.
  - **Preview:** run a web server (or any long command) in the background, follow its output, kill it, and open its public URL.
- **Sandboxes:** running sandboxes and history, with kill.
- **API keys:** create and revoke per-user keys for the SDK.
- **Docs:** an SDK cheat sheet.

Data lives in SQLite (`/var/lib/sandboxd/sandboxd.db`):
- **Secrets:** passwords are bcrypt hashes; session tokens and API keys are SHA-256 hashes.
- **Ownership:** each user sees only their own sandboxes. The admin key from `SANDBOXD_API_KEYS` sees all of them.

Browser security:
- **Cookie:** the session cookie is HttpOnly, host-only and SameSite=Lax, so preview subdomains never receive it.
- **CSRF:** state-changing cookie requests need an `X-Requested-With` header.
- **Untrusted output:** a strict CSP is in place, and sandbox output is rendered as text or inside script-less sandboxed iframes.

## How it works

```
SDK ──HTTPS──▶ Caddy (TLS) ──▶ sandboxd (control plane)
                                  │  API keys, limits, timeouts, preview routing
                                  ▼
                         runtime driver (sandboxrt)
                           ├─ gVisor       ← demo / any VPS, no KVM needed
                           └─ Firecracker  ← later, on servers with KVM
                                  ▼
                       sandbox ─ envd (agent inside: commands, files,
                                       Python kernel, port proxy)
```

| Component | Path | Role |
|---|---|---|
| sandboxd | `cmd/sandboxd`, `internal/api` | REST API, auth, sandbox lifecycle, proxy to envd, preview URLs `<port>-<id>.<domain>` |
| envd | `cmd/envd`, `internal/envd` | Agent inside each sandbox: `/process/run` (streamed), `/process/start` + `/process*` (background commands), `/pty*` (interactive terminals), `/files*` (including `/files/watch`, change events), `/code/run` (persistent Python kernel), `/port/{port}/…` |
| runtime layer | `internal/sandboxrt` | Interface between the two; `gvisor/` is the current driver |
| templates | `templates/<name>/Dockerfile` | Sandbox images (`base`, `code-interpreter`), built with `scripts/build-template.sh` |
| Python SDK | `sdk/python` | Standard library only |
| deployment | `deploy/` | `install.sh`, systemd unit, Caddyfile, `sandbox-net.sh` (isolated networking) |
| spike | `spike/` | Phase 0 research: Firecracker and gVisor measurements, `REPORT.md`, `GVISOR.md` |

**Security model (gVisor):**
- **Kernel isolation:** each sandbox runs on gVisor's user-space kernel.
- **Disk:** the root disk is a shared read-only template plus an in-memory overlay per sandbox.
- **Access:** envd is reachable only through a host-only Unix socket with a per-sandbox token, and clients only ever hold an API key.
- **Network:** with `SANDBOXD_NETWORK=isolated`, each sandbox gets its own network namespace with NAT to the internet. Sandboxes cannot reach the host, each other, private or metadata ranges, or SMTP.

## API

SDK endpoints need `X-API-Key: <key>`: a user's key from the web app, or the admin key. The web app uses the same endpoints with its login cookie.

| Method | Path | |
|---|---|---|
| POST | `/sandboxes` | `{"template","timeout"(s),"metadata","env_vars"}` → `201 {"sandbox_id",…}` |
| GET | `/sandboxes`, `/sandboxes/{id}` | list / get |
| DELETE | `/sandboxes/{id}` | kill |
| POST | `/sandboxes/{id}/timeout` | `{"timeout": seconds}` resets the remaining lifetime |
| GET | `/templates` | available templates |
| * | `/sandboxes/{id}/envd/...` | envd API (process, terminals, files, code) |
| any | `https://<port>-<id>.<domain>/…` | public preview URL for a port inside the sandbox |

## Development

Requirements: Linux, Go 1.24+, podman or docker, Python 3.9+. gVisor's `runsc` (see `spike/GVISOR.md`). No root needed.

```bash
make templates   # build var/templates/{base,code-interpreter}
make test        # Go unit tests + real gVisor integration test
make e2e         # local sandboxd + Python SDK end-to-end tests
```

## Vercel dashboard

Use the repository root as the Vercel **Root Directory** (leave the field empty) and select **Other** as the Framework Preset. Keep the build, install and output overrides off. The root `vercel.json` runs `node scripts/build-vercel.mjs`, which publishes the dashboard using Vercel's Build Output API. The `sdk/python` directory contains a client library.

Without a backend, the dashboard offers Overview and Docs with sign-in disabled. To enable sign-in and the playground, deploy `sandboxd` on Linux as described below, then check `/health` and `/api/config` on its HTTPS origin. Set **SANDBOX_API_URL** in the Vercel project to that origin, for example `https://sandbox.example.com`, and redeploy. Use only a server you trust to handle passwords, session cookies and API requests. Leave API keys out of the build.

Vercel forwards API requests to that server. The Linux host runs gVisor or Firecracker, stores SQLite data and serves wildcard preview URLs. For wallet sign-in, open the dashboard on the server's own domain so that the signed domain matches the browser.

## Deploying to a VPS (Hostinger or any Ubuntu 24.04 / Debian 12+ server)

1. **DNS:** point `sandbox.example.com` and `*.sandbox.example.com` at the server.
2. **Build and copy the release:**
   ```bash
   make dist
   scp dist/sandbox-platform-*.tar.gz root@server:
   ```
3. **On the server:**
   ```bash
   tar xzf sandbox-platform-*.tar.gz && cd sandbox-platform-*/
   sudo ./deploy/install.sh --domain sandbox.example.com
   grep SANDBOXD_API_KEYS /etc/sandboxd/sandboxd.env      # the API key
   ```
4. **From your machine:**
   ```bash
   pip install vetoprotocol-sandbox
   SANDBOX_API_URL=https://sandbox.example.com SANDBOX_API_KEY=<key> \
     python -m unittest discover -s sdk/python/tests -v
   ```

Settings live in `/etc/sandboxd/sandboxd.env`; every `sandboxd` flag has a `SANDBOXD_*` variable, for example `SANDBOXD_MAX_SANDBOXES`. Restart with `systemctl restart sandboxd`.

**Use a VPS dedicated to this platform**, not one shared with other production apps.

## Moving to Firecracker (servers with KVM)

The Firecracker runtime is built and tested (same SDK suite passes). On a server with `/dev/kvm`:

```bash
make build templates fc-images          # adds var/templates/<name>/rootfs.ext4
# install firecracker + a guest kernel (see spike/scripts/fetch.sh), then run sandboxd with:
SANDBOXD_RUNTIME=firecracker SANDBOXD_FIRECRACKER=/usr/local/bin/firecracker \
SANDBOXD_KERNEL=/usr/local/lib/sandboxd/vmlinux sandboxd ...
```

How it behaves:
- **Snapshots:** each template is booted once and snapshotted (~0.7 s). Snapshots rebuild automatically when the image changes.
- **Speed:** sandboxes restore in ~150 ms, each with a private disk copy (instant reflinks on XFS/btrfs).
- **Not yet built for Firecracker:** sandbox internet access (TAP + NAT), and choosing CPU/memory per sandbox (they are fixed per snapshot).

Data directories must be short (Unix socket paths are limited to 108 bytes); sandboxd checks this at startup.
