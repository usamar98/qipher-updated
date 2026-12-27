# gVisor evaluation for the Hostinger demo

**Decision (2026-10-28):** the demo/MVP runs **gVisor** on a **separate Hostinger VPS**, because Hostinger has no nested virtualization, so Firecracker can't run there. The move to Firecracker on a real server comes later, through a swappable runtime layer.

**Setup:** gVisor `release-20261019.0`, platform **systrap** (the no-KVM mode a VPS uses), **rootless** on the dev workstation, with the same `python:3.12-slim` rootfs as the Firecracker spike. Reproduce with `scripts/runtime-compare.sh` (download steps below).

## Fresh sandbox per command (median of 10)

| Workload | Firecracker (snapshot restore) | gVisor (systrap) |
|---|---|---|
| Start sandbox + `echo` | 88 ms | **57 ms** |
| Start + launch Python | 115 ms | 487 ms |
| Start + Python writing/reading 2,000 files | 149 ms | 589 ms |
| Start + Python CPU loop (10M) | 221 ms | 547 ms |

*Firecracker timings here include `fcctl` process start-up, which is why they're higher than the 20 ms measured in-process.*

## Long-lived sandbox: how the platform will actually use it

| Inside one running gVisor sandbox | Time |
|---|---|
| 1st Python launch | 285 ms |
| 2nd–5th Python launch | **21–41 ms** |
| Python + first-time stdlib imports | 326 ms |

## Findings
1. **The sandbox starts fast:** about 57 ms, which is faster than restoring a Firecracker snapshot.
2. **The cost is a one-time file warm-up per sandbox.** The first time a program loads its files (Python, imports) it costs about 250–450 ms. After that it's close to native.
3. **CPU-bound work runs at near-native speed** once the process is running.
4. **What this means for the demo:**
   - The code-interpreter kernel stays alive, so imports are paid once per sandbox.
   - We can **pre-warm** at creation, by starting the kernel and importing common libraries before handing the sandbox to the user.
5. **These numbers are pessimistic.** Rootless mode can't use gVisor's faster direct file access (directfs). On the Hostinger VPS, running as root, file-heavy work should be faster. **Re-measure on the VPS before the demo.**

## Hostinger VPS requirements for the demo
- **A separate VPS**, not shared with the client's other apps. If a sandbox escapes or hogs resources, nothing else is affected.
- **Root access** (standard on Hostinger VPS), so we can use directfs, cgroups and per-sandbox networking.
- **Size:** at least 2 vCPU / 8 GB RAM for the platform services plus 2 sandboxes. 4 vCPU / 16 GB is more comfortable.
- **OS:** Ubuntu 24.04 or Debian 12/13.

## Getting gVisor
The old `releases/release/latest/<arch>/runsc` URL now returns 404. Releases ship as a tarball:
```bash
U=https://storage.googleapis.com/gvisor/releases/release/20261019/x86_64
curl -fsSLO $U/gvisor.tar.bz2 -O $U/gvisor.tar.bz2.sha512
sha512sum -c gvisor.tar.bz2.sha512 && mkdir -p pkg && tar -xjf gvisor.tar.bz2 -C pkg   # pkg/runsc
```
