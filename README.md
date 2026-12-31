# Qipher

Qipher gives each AI agent an isolated Linux Lab. Open the Workspace or use the API to run commands and Python code, manage files and preview web apps. Qipher deletes each Lab when you stop it or its time runs out.

Install the [Qipher Lab SDK](sdk/python/README.md) and set the Lab server URL and your API key from the dashboard.

```bash
pip install https://app.qipher.xyz/qipher-lab.tar.gz
export LAB_API_URL=https://srv2315679.hstgr.cloud
export LAB_API_KEY=sk_...
```

```python
from qipher_lab import Lab

with Lab.create("code-interpreter", timeout=300) as lab:
    lab.files.write("data.csv", "x\n1\n2\n3\n")
    ex = lab.run_code("import pandas as pd\ndf = pd.read_csv('data.csv')\nint(df.x.sum())")
    print(ex.text)                                   # 6
    print(lab.commands.run("python3 --version").stdout)
    print(lab.get_url(3000))                         # https://3000-<id>.<domain>
```

## Web app

`sandboxd` serves the Qipher dashboard at `https://<domain>/`. The logo and fonts are bundled locally.

- **Accounts** use MetaMask (Sign-In with Ethereum) in the dashboard. Email and password forms are temporarily hidden. The existing credential endpoints and sessions remain available. Set `SANDBOXD_SIGNUP_CODE` to require an invitation for new accounts. Qipher warns about account recovery before connecting a wallet.
- **Overview** shows active Labs, usage for the last 30 days and a Python quickstart.
- **Workspace** lets you start a Lab in the browser and work across four tabs.
  - **Python** shows live output, charts and tables.
  - **Terminal** runs an interactive shell that stays open when you switch tabs or reload.
  - **Files** lets you browse, edit and upload files. The list updates as files change.
  - **Preview** runs background commands and shows their output and public URLs.
- **API keys** lets you create and revoke keys for the SDK.
- **Platform** groups Qipher's five products.
  - **Lab** lists active Labs and history. You can reopen or stop a running Lab here.
  - **Twin**, **Agent**, **Quantum** and **Confidential** open their product descriptions on [Qipher](https://qipher.xyz/#workspace) in a new tab.
- **Docs** contains the Python SDK reference. You can also open it before signing in.

Data lives in SQLite (`/var/lib/sandboxd/sandboxd.db`):
- **Secrets:** passwords are bcrypt hashes; session tokens and API keys are SHA-256 hashes.
- **Ownership:** each user sees only their own Labs. The admin key from `SANDBOXD_API_KEYS` sees all of them.

Browser security:
- **Cookie:** the session cookie is HttpOnly, host-only and SameSite=Lax, so preview subdomains never receive it.
- **CSRF:** state-changing cookie requests need an `X-Requested-With` header.
- **Untrusted output:** a strict CSP is in place, and Lab output is rendered as text or inside script-less sandboxed iframes.

## How it works

```
SDK ──HTTPS──▶ Caddy (TLS) ──▶ sandboxd (control plane)
                                  │  API keys, limits, timeouts, preview routing
                                  ▼
                         runtime driver (sandboxrt)
                           ├─ gVisor       ← demo / any VPS, no KVM needed
                           └─ Firecracker  ← later, on servers with KVM
                                  ▼
                        Lab ─ envd (commands, files, Python kernel,
                                    port proxy)
```

| Component | Path | Role |
|---|---|---|
| sandboxd | `cmd/sandboxd`, `internal/api` | REST API, auth, Lab lifecycle, proxy to envd, preview URLs `<port>-<id>.<domain>` |
| envd | `cmd/envd`, `internal/envd` | Agent inside each Lab for `/process/run` (streamed), `/process/start` + `/process*` (background commands), `/pty*` (interactive terminals), `/files*` (including `/files/watch`, change events), `/code/run` (persistent Python kernel), `/port/{port}/…` |
| runtime layer | `internal/sandboxrt` | Interface between the two; `gvisor/` is the current driver |
| templates | `templates/<name>/Dockerfile` | Lab images (`base`, `code-interpreter`), built with `scripts/build-template.sh` |
| Python SDK | `sdk/python` | Standard library only |
| deployment | `deploy/` | `install.sh`, systemd unit, Caddyfile, `sandbox-net.sh` (isolated networking) |
| spike | `spike/` | Phase 0 research: Firecracker and gVisor measurements, `REPORT.md`, `GVISOR.md` |

**Security model (gVisor):**
- **Kernel isolation:** each Lab runs on gVisor's user-space kernel.
- **Disk:** the root disk is a shared read-only template plus an in-memory overlay per Lab.
- **Access:** envd is reachable only through a host-only Unix socket with a separate token for each Lab, and clients only ever hold an API key.
- **Network:** with `SANDBOXD_NETWORK=isolated`, each Lab gets its own network namespace with NAT to the internet. Labs cannot reach the host, each other, private or metadata ranges, or SMTP.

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
| any | `https://<port>-<id>.<domain>/…` | public preview URL for a port inside the Lab |

## Development

Requirements: Linux, Go 1.24+, podman or docker, Python 3.9+. gVisor's `runsc` (see `spike/GVISOR.md`). No root needed.

```bash
make templates   # build var/templates/{base,code-interpreter}
make test        # Go unit tests + real gVisor integration test
make e2e         # local sandboxd + Python SDK end-to-end tests
```

## Vercel dashboard

Use the repository root as the Vercel **Root Directory** (leave the field empty) and select **Other** as the Framework Preset. Keep the build, install and output overrides off. The root `vercel.json` runs `node scripts/build-vercel.mjs`, which publishes the dashboard using Vercel's Build Output API. The `sdk/python` directory contains a client library.

The build also packages the SDK source as `/qipher-lab.tar.gz` so the Quickstart command installs the version shipped with the dashboard. To install from a local checkout, run `pip install ./sdk/python` from the project root.

Qipher's [production dashboard](https://app.qipher.xyz/) and [Vercel alias](https://python-two-xi.vercel.app/) use the [Hostinger API and dashboard](https://srv2315679.hstgr.cloud/). Use the Hostinger URL for the Python SDK so that preview URLs resolve. The default connection only applies to production builds with one of these two dashboard domains. An explicit **LAB_API_URL** overrides the default. Set it to an empty string and redeploy to disconnect the dashboard before retiring the VPS.

Previews and other projects default to Overview and Docs with sign-in disabled. To connect a different backend, deploy `sandboxd` on Linux as described below, then check `/health` and `/api/config` on its HTTPS origin. Set **LAB_API_URL** in Vercel to that origin and redeploy. Use only a server you trust to handle session cookies and API requests. Leave API keys out of the build.

Vercel forwards API requests to the Linux host, which runs the Labs, stores SQLite data and serves wildcard previews. Qipher's VPS imports [the production Caddy rules](deploy/qipher-hostinger.caddy) from `/etc/caddy/sandboxd-qipher.caddy`. For both wallet endpoints, these rules map each approved HTTPS origin to its exact dashboard host. Each challenge can be verified only on the host that issued it. The browser checks the domain, URI and account before requesting a signature.

When adding a dashboard domain, update the production hosts in `scripts/build-vercel.mjs` and the matching Caddy rules for both `/auth/wallet/nonce` and `/auth/wallet/verify`. Install the rules on the VPS, validate the Caddy configuration and reload it before deploying the frontend. Check that the sign-in message names the domain open in the browser.

Deploying to Vercel updates the frontend. For changes to the Go service or its embedded dashboard, roll out a new Linux release to the VPS separately.

## Deploying to a VPS (Hostinger or any Ubuntu 24.04 / Debian 12+ server)

1. **DNS:** point `lab.example.com` and `*.lab.example.com` at the server.
2. **Build and copy the release:**
   ```bash
   make dist
   scp dist/sandbox-platform-*.tar.gz root@server:
   ```
3. **On the server:**
   ```bash
   tar xzf sandbox-platform-*.tar.gz && cd sandbox-platform-*/
   sudo ./deploy/install.sh --domain lab.example.com
   grep SANDBOXD_API_KEYS /etc/sandboxd/sandboxd.env      # the API key
   ```
4. **From your machine:**
   ```bash
   pip install ./sdk/python
   LAB_API_URL=https://lab.example.com LAB_API_KEY=sk_... \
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
- **Speed:** Labs restore in ~150 ms, each with a private disk copy (instant reflinks on XFS/btrfs).
- **Not yet built for Firecracker:** Lab internet access (TAP + NAT), and choosing CPU/memory per Lab (they are fixed per snapshot).

Data directories must be short (Unix socket paths are limited to 108 bytes); sandboxd checks this at startup.
