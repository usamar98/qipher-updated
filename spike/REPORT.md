# Phase 0 Report: Technical Spike (Go / No-Go)

**Project:** AI Code Sandbox Platform · **Milestone:** M1 · **Date:** 2026-10-28
**Environment:** development workstation, 16 cores, 15 GB RAM · Firecracker v1.10.1 · guest Linux 6.1

## Verdict: GO

The core technical risk named in the proposal, starting a sandbox in well under a second, is retired. Firecracker microVMs restored from a snapshot start and answer their first command in **~20 ms**, which is **25× faster than the 500 ms acceptance target**. They keep working under parallel load and with per-sandbox networking.

## Results against the M1 acceptance criteria

| Criterion (from the proposal) | Target | Measured | Status |
|---|---|---|---|
| Sandbox restored from snapshot | < 500 ms | **p50 20 ms, p95 32 ms** | ✅ Pass |
| Command executed inside it from the host | works | works (shell and Python 3.12) | ✅ Pass |

## Additional findings

| Test | Result |
|---|---|
| Cold boot without a snapshot, to agent ready | 47–108 ms |
| 100 sandboxes started at the same moment | 100/100 ok; p50 301 ms, p95 362 ms |
| Host RAM per idle sandbox | ~7 MB (snapshot memory is shared copy-on-write) |
| Host RAM per active sandbox (Python job, ~80 MB of data) | ~80–95 MB |
| 30 sandboxes each running a CPU/memory job in parallel | 30/30 ok |
| Per-sandbox private network (own namespace + TAP device) | ✅ Guest reached the host over HTTP; a snapshot from one network restored correctly in fresh ones |
| Crash safety | No VMs leak if the controller dies |
| Docker image → sandbox image | ✅ Built from a standard `python:3.12-slim` Dockerfile, with no root access needed |

## Cost model

Server count is driven by how many sandboxes fit on one server. That is the lower of the **memory limit** and the **CPU limit**:

- **Sandboxes per server** = min(usable RAM ÷ RAM per sandbox, CPU threads ÷ average vCPU per sandbox)
- **Cost per sandbox-hour** = server cost per month ÷ (730 h × sandboxes per server × average utilization)

The worked example below uses **assumptions to replace with real quotes**:
- **Server:** 16-core / 32-thread, 128 GB RAM bare metal at **$200/month** (placeholder price).
- **Headroom:** 15% of RAM reserved for the host.
- **Utilization:** 60% of capacity used on average.

| Workload profile | RAM per sandbox | Avg vCPU per sandbox | Sandboxes / server | Cost per sandbox-hour |
|---|---|---|---|---|
| Light (code interpreter, small scripts) | 100 MB *(measured ~90 MB)* | 0.10 *(assumed)* | ~320 (CPU-bound) | ~$0.0014 |
| Typical (agent installing packages, running tests) | 300 MB *(assumed)* | 0.25 *(assumed)* | ~128 (CPU-bound) | ~$0.0036 |
| Heavy (builds, data processing) | 1 GB *(assumed)* | 1.0 *(assumed)* | ~32 (CPU-bound) | ~$0.014 |

**How to read this:** at these assumptions, infrastructure cost per sandbox-hour is a fraction of a cent to about 1.5 cents. That leaves room for healthy margins at typical market prices for this category. Once the client confirms the hosting provider, the model will be re-run with real server prices and measured workload profiles.

## What Phase 0 did not cover (moved to later phases)

| Item | Why it isn't done yet | Where it goes |
|---|---|---|
| Re-run on the client's servers | By agreement, development happens on our machine and deployment to the client's machine at the end | Deployment / Phase 8 |
| Jailer (chroot + privilege drop) | Needs root on the host | Phase 2, on the target machine |
| Internet access from sandboxes | Only host ↔ sandbox networking was tested | Phase 2 (NAT / egress rules) |
| Restores from cold disk | Snapshots were in the host's memory cache | Phase 2 (lazy memory loading, local snapshot cache) |
| Writable disks per sandbox | The spike used a shared read-only disk | Phase 2 (copy-on-write overlays) |
| Full in-sandbox API | The spike agent only runs commands | Phase 1 |

## Option A vs Option B

The proposal said this choice would be made with evidence from the spike. What the spike shows:

- **Option A (full custom build) is technically viable.** The hardest part, fast and safe start-up, worked with a small amount of code and standard components. Performance is not a reason to avoid building in-house.
- **Option B (accelerated build on open-source infrastructure) is still faster to market.** The remaining work is breadth rather than research: the orchestrator, proxy, template builder, SDKs and dashboard. Option B shortcuts much of that.

**Recommendation:** with the performance risk gone, the decision comes down to business priorities. Choose **Option A** if owning the platform as core IP matters most. Choose **Option B** if time to market matters most.

## Next steps
1. The client chooses Option A or B.
2. The client confirms the hosting provider, so the cost model can use real prices.
3. Start Phase 1: the full in-sandbox agent (files, streaming output, terminal, auth).

## Reproducing these results
```bash
cd spike
make spike                                  # build, cold boot + snapshot, 20 sequential restores
.build/fcctl conc -n 100                    # 100 parallel restores
make net                                    # per-sandbox networking test (no root needed)
```
