# Phase 0 spike: Firecracker snapshot restore

Proves the core claim of the proposal: a sandbox can be started from a snapshot and run a command in well under a second.

```bash
make spike          # fetch Firecracker + kernel, build rootfs, cold-boot + snapshot, benchmark restores
.build/fcctl run -- 'python3 -c "print(1+1)"'   # restore a sandbox and run one command
```

Requirements: Linux with read/write access to `/dev/kvm`, Go 1.24+, rootless podman, and e2fsprogs 1.47.1+ (`mkfs.ext4 -d` must accept a tarball). No root needed.

## What it does

| Piece | Path | Role |
|---|---|---|
| `envd` | `cmd/envd` | Agent that runs as PID 1 in the VM and executes commands received over vsock |
| `fcctl` | `cmd/fcctl` | Drives the Firecracker API: `boot` (cold boot + snapshot), `bench`, `run` |
| rootfs | `rootfs/Dockerfile` | `python:3.12-slim` + envd → podman export → ext4 |
| protocol | `internal/agentproto` | One JSON object per line: `{"cmd":...}` → `{"stdout","stderr","exit_code"}` |

## Results: 2026-10-28, dev workstation

16 cores, 15 GB RAM. Firecracker v1.10.1, guest kernel 6.1.102, VMs with 2 vCPU and 512 MiB.

| Measurement | Result |
|---|---|
| Cold boot to agent ready | 60.8 ms |
| Full snapshot create (512 MiB) | 963 ms |
| Restore: process spawn (p50) | 4.3 ms |
| Restore: snapshot load (p50) | 5.3 ms |
| **Restore + first command result, p50 / p95 (30 runs)** | **25.5 ms / 32.0 ms** |
| Restore + `python3` computation | 142 ms |

**M1 exit criterion** (restore plus command under 500 ms): **PASS** by a wide margin. (A later re-run measured p50 19–20 ms.)

### Parallel restores (`fcctl conc -n N`)

All sandboxes keep running until the whole batch is up.

| Parallel sandboxes | Success | Wall time | p50 | p95 | Host RAM per idle sandbox |
|---|---|---|---|---|---|
| 10 | 10/10 | 110 ms | 52 ms | 110 ms | 7.7 MiB |
| 50 | 50/50 | 263 ms | 215 ms | 254 ms | 8.3 MiB |
| 100 | 100/100 | 374 ms | 301 ms | 362 ms | 7.1 MiB |

- **Under 500 ms even at 100 at once.** With 100 sandboxes starting together, p95 stays under 500 ms. Latency rises with burst size because this host has 16 cores and each burst spawns 100 Firecracker processes. Warm pools (Phase 2) take process spawn off the critical path.
- **Low idle memory.** Each idle sandbox adds only about 7–8 MiB of host RAM. The 512 MiB snapshot memory is mapped copy-on-write and shared through the page cache, so a sandbox only costs what it writes. Real workloads will use more, so size density from workload tests, not from this number.
- **No leaked VMs.** If `fcctl` dies, its Firecracker processes die with it (`Pdeathsig`).

## Caveats: what this does not prove yet
- **Hardware:** these numbers come from a dev workstation, not the client's target hardware. Re-run `make spike` there.
- **Warm cache:** the memory file was in the host page cache. A cold-disk restore will be slower; the fix is userfaultfd lazy loading or a local snapshot cache (Phase 2).
- **Simplified VM setup:**
  - No networking: the VM uses vsock only, because TAP devices need root.
  - Read-only root disk instead of copy-on-write overlays.
  - No jailer or cgroups yet.
- **envd is minimal:** no streaming output, filesystem API, PTY, auth, or zombie reaping (Phase 1).

## Phase 0 status: COMPLETE (verdict GO, see [REPORT.md](REPORT.md))
- [x] Concurrent restore test (10 / 50 / 100 in parallel) and idle memory per VM
- [x] Density under a real workload: ~80–95 MiB per active Python sandbox (`fcctl conc -cmd ...`)
- [x] TAP networking, rootless, one user + network namespace per sandbox (`make net`)
- [x] Cost model (REPORT.md; placeholder server price until hosting is confirmed)
- [x] Go/no-go report (REPORT.md)
- Moved later: re-run on the client's machine (at deployment), jailer (needs root, Phase 2), internet egress (Phase 2)
