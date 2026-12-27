// Command fcctl drives Firecracker for the Phase 0 spike.
//
//	fcctl boot  -kernel K -rootfs R -out DIR   cold-boot a VM, then snapshot it into DIR
//	fcctl bench -snapshot DIR -n 20            restore DIR repeatedly and report latency
//	fcctl run   -snapshot DIR -- <command>     restore DIR and run one command
//	fcctl conc  -snapshot DIR -n 50            restore n sandboxes in parallel, keep them running
package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sandbox/spike/internal/agentproto"
)

const (
	vmStateFile = "vmstate"
	memFile     = "mem"
	vsockFile   = "vsock.sock"
	guestCID    = 3
	agentWait   = 10 * time.Second
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "boot":
		err = cmdBoot(os.Args[2:])
	case "bench":
		err = cmdBench(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "conc":
		err = cmdConc(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fcctl:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: fcctl boot|bench|run [flags]")
	os.Exit(2)
}

// apiStep is one Firecracker API call in the boot sequence.
type apiStep struct {
	method, path string
	body         any
}

func cmdBoot(args []string) error {
	fs := flag.NewFlagSet("boot", flag.ExitOnError)
	fcBin := fs.String("fc", ".build/bin/firecracker", "firecracker binary")
	kernel := fs.String("kernel", ".build/bin/vmlinux", "guest kernel")
	rootfs := fs.String("rootfs", ".build/rootfs.ext4", "root filesystem image")
	out := fs.String("out", ".build/snapshot", "snapshot output directory")
	vcpus := fs.Int("vcpus", 2, "vCPU count")
	memMiB := fs.Int("mem", 512, "memory in MiB")
	withNet := fs.Bool("net", false, "attach eth0 to host TAP device tap0 (guest 172.16.0.2, host 172.16.0.1)")
	fs.Parse(args)

	dir, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	kernelPath, _ := filepath.Abs(*kernel)
	rootfsPath, _ := filepath.Abs(*rootfs)
	vsockPath := filepath.Join(dir, vsockFile)
	_ = os.Remove(vsockPath)

	start := time.Now()
	vm, err := startFirecracker(*fcBin, dir, filepath.Join(dir, "boot.log"))
	if err != nil {
		return err
	}
	defer vm.Kill()

	bootArgs := "console=ttyS0 reboot=k panic=1 pci=off quiet loglevel=1 ro init=/usr/local/bin/envd"
	if *withNet {
		// Kernel IP autoconfig; every sandbox lives in its own network
		// namespace, so all of them can reuse the same tap0 and addresses.
		bootArgs += " ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off"
	}

	// The root disk is read-only so every restore sees the same disk the
	// snapshot was taken with. Copy-on-write overlays come in Phase 2.
	steps := []apiStep{
		{"PUT", "/boot-source", map[string]any{
			"kernel_image_path": kernelPath,
			"boot_args":         bootArgs,
		}},
		{"PUT", "/drives/rootfs", map[string]any{
			"drive_id": "rootfs", "path_on_host": rootfsPath,
			"is_root_device": true, "is_read_only": true,
		}},
		{"PUT", "/machine-config", map[string]any{"vcpu_count": *vcpus, "mem_size_mib": *memMiB}},
		// Relative uds_path is stored in the snapshot, so each restored VM gets
		// its socket inside its own working directory.
		{"PUT", "/vsock", map[string]any{"guest_cid": guestCID, "uds_path": vsockFile}},
	}
	if *withNet {
		steps = append(steps, apiStep{"PUT", "/network-interfaces/eth0", map[string]any{
			"iface_id": "eth0", "guest_mac": "06:00:ac:10:00:02", "host_dev_name": "tap0",
		}})
	}
	steps = append(steps, apiStep{"PUT", "/actions", map[string]any{"action_type": "InstanceStart"}})
	for _, s := range steps {
		if err := vm.call(s.method, s.path, s.body); err != nil {
			return err
		}
	}

	guest, err := dialGuest(vsockPath, agentWait)
	if err != nil {
		return fmt.Errorf("%w (see %s)", err, filepath.Join(dir, "boot.log"))
	}
	coldBoot := time.Since(start)
	resp, err := guest.Exec("uname -sr; python3 --version")
	guest.Close()
	if err != nil {
		return err
	}
	fmt.Printf("cold boot to agent ready: %s\n", ms(coldBoot))
	fmt.Printf("guest says:\n%s", indent(resp.Stdout))

	snapStart := time.Now()
	if err := vm.call("PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		return err
	}
	if err := vm.call("PUT", "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": filepath.Join(dir, vmStateFile),
		"mem_file_path": filepath.Join(dir, memFile),
	}); err != nil {
		return err
	}
	fmt.Printf("snapshot created in %s -> %s\n", ms(time.Since(snapStart)), dir)
	return nil
}

// restoreTiming breaks a restore into its stages.
type restoreTiming struct {
	spawn, load, ready time.Duration // ready is end-to-end: spawn + load + first command
}

// restoreVM starts a fresh Firecracker process in workDir from the snapshot in
// snapDir and waits until envd accepts a connection. The caller must Kill the VM
// and Close the guest. Each workDir gets its own sockets, so many restores of
// one snapshot can run side by side.
func restoreVM(fcBin, snapDir, workDir string) (*VM, *Guest, restoreTiming, error) {
	var t restoreTiming
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, nil, t, err
	}
	vsockPath := filepath.Join(workDir, vsockFile)
	_ = os.Remove(vsockPath) // the snapshot recreates this socket on load

	start := time.Now()
	vm, err := startFirecracker(fcBin, workDir, filepath.Join(workDir, "restore.log"))
	if err != nil {
		return nil, nil, t, err
	}
	t.spawn = time.Since(start)

	if err := vm.call("PUT", "/snapshot/load", map[string]any{
		"snapshot_path": filepath.Join(snapDir, vmStateFile),
		"mem_backend":   map[string]any{"backend_type": "File", "backend_path": filepath.Join(snapDir, memFile)},
		"resume_vm":     true,
	}); err != nil {
		vm.Kill()
		return nil, nil, t, err
	}
	t.load = time.Since(start) - t.spawn

	guest, err := dialGuest(vsockPath, agentWait)
	if err != nil {
		vm.Kill()
		return nil, nil, t, err
	}
	t.ready = time.Since(start)
	return vm, guest, t, nil
}

// restore restores the snapshot in dir, runs cmd in the guest, and returns the
// output with timings. The VM is killed after.
func restore(fcBin, dir, cmd string) (string, restoreTiming, error) {
	start := time.Now()
	vm, guest, t, err := restoreVM(fcBin, dir, dir)
	if err != nil {
		return "", t, err
	}
	defer vm.Kill()
	defer guest.Close()
	resp, err := guest.Exec(cmd)
	if err != nil {
		return "", t, err
	}
	t.ready = time.Since(start)
	if resp.ExitCode != 0 {
		return resp.Stdout + resp.Stderr, t, fmt.Errorf("command exited %d", resp.ExitCode)
	}
	return resp.Stdout, t, nil
}

func cmdBench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	fcBin := fs.String("fc", ".build/bin/firecracker", "firecracker binary")
	snap := fs.String("snapshot", ".build/snapshot", "snapshot directory")
	n := fs.Int("n", 20, "number of restores")
	fs.Parse(args)

	dir, err := filepath.Abs(*snap)
	if err != nil {
		return err
	}
	var spawn, load, ready []time.Duration
	for i := 0; i < *n; i++ {
		out, t, err := restore(*fcBin, dir, "echo ok")
		if err != nil {
			return fmt.Errorf("restore %d: %w", i+1, err)
		}
		if strings.TrimSpace(out) != "ok" {
			return fmt.Errorf("restore %d: unexpected output %q", i+1, out)
		}
		spawn, load, ready = append(spawn, t.spawn), append(load, t.load), append(ready, t.ready)
	}

	fmt.Printf("%d restores from %s\n\n", *n, dir)
	fmt.Printf("%-34s %8s %8s %8s %8s\n", "stage", "min", "p50", "p95", "max")
	for _, row := range []struct {
		name string
		d    []time.Duration
	}{
		{"process spawn", spawn},
		{"snapshot load", load},
		{"total: spawn -> command result", ready},
	} {
		sort.Slice(row.d, func(i, j int) bool { return row.d[i] < row.d[j] })
		fmt.Printf("%-34s %8s %8s %8s %8s\n", row.name,
			ms(row.d[0]), ms(pct(row.d, 0.50)), ms(pct(row.d, 0.95)), ms(row.d[len(row.d)-1]))
	}

	p50 := pct(ready, 0.50)
	verdict := "PASS"
	if p50 >= 500*time.Millisecond {
		verdict = "FAIL"
	}
	fmt.Printf("\nM1 exit criterion (restore + command < 500 ms at p50): %s (%s)\n", verdict, ms(p50))
	return nil
}

// cmdConc restores n sandboxes at the same time, keeps them all running, and
// reports start-up latency under contention plus host memory per sandbox.
func cmdConc(args []string) error {
	fs := flag.NewFlagSet("conc", flag.ExitOnError)
	fcBin := fs.String("fc", ".build/bin/firecracker", "firecracker binary")
	snap := fs.String("snapshot", ".build/snapshot", "snapshot directory")
	n := fs.Int("n", 50, "sandboxes to restore in parallel")
	cmd := fs.String("cmd", "echo ok", "command each sandbox runs (the workload)")
	fs.Parse(args)

	dir, err := filepath.Abs(*snap)
	if err != nil {
		return err
	}
	runDir := filepath.Join(filepath.Dir(dir), "run")
	memBefore, err := memAvailable()
	if err != nil {
		return err
	}

	type result struct {
		vm    *VM
		ready time.Duration
		err   error
	}
	results := make([]result, *n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := time.Now()
			vm, guest, _, err := restoreVM(*fcBin, dir, filepath.Join(runDir, strconv.Itoa(i)))
			if err == nil {
				var resp agentproto.Response
				resp, err = guest.Exec(*cmd)
				guest.Close()
				if err == nil && resp.ExitCode != 0 {
					err = fmt.Errorf("command exited %d: %s", resp.ExitCode, resp.Stderr)
				}
			}
			results[i] = result{vm: vm, ready: time.Since(s), err: err}
		}(i)
	}
	wg.Wait()
	wall := time.Since(start)
	memAfter, _ := memAvailable() // all sandboxes are still running here

	var ready []time.Duration
	var firstErr error
	for _, r := range results {
		if r.vm != nil {
			defer r.vm.Kill()
		}
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		ready = append(ready, r.ready)
	}

	fmt.Printf("%d sandboxes restored in parallel: %d ok, %d failed, wall time %s\n\n",
		*n, len(ready), *n-len(ready), ms(wall))
	if len(ready) > 0 {
		sort.Slice(ready, func(i, j int) bool { return ready[i] < ready[j] })
		fmt.Printf("%-34s %8s %8s %8s %8s\n", "stage", "min", "p50", "p95", "max")
		fmt.Printf("%-34s %8s %8s %8s %8s\n", "restore -> command result", ms(ready[0]),
			ms(pct(ready, 0.50)), ms(pct(ready, 0.95)), ms(ready[len(ready)-1]))
		used := memBefore - memAfter
		fmt.Printf("\nhost memory used by %d running sandboxes: %d MiB (%.1f MiB each)\n",
			len(ready), used>>20, float64(used>>10)/1024/float64(len(ready)))
	}
	if firstErr != nil {
		return fmt.Errorf("%d restores failed, first error: %w", *n-len(ready), firstErr)
	}
	return nil
}

// memAvailable returns MemAvailable from /proc/meminfo in bytes.
func memAvailable() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemAvailable:" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			return kb << 10, err
		}
	}
	return 0, fmt.Errorf("MemAvailable not found in /proc/meminfo")
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fcBin := fs.String("fc", ".build/bin/firecracker", "firecracker binary")
	snap := fs.String("snapshot", ".build/snapshot", "snapshot directory")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return fmt.Errorf("run: no command given")
	}
	dir, err := filepath.Abs(*snap)
	if err != nil {
		return err
	}
	out, t, err := restore(*fcBin, dir, strings.Join(fs.Args(), " "))
	fmt.Print(out)
	fmt.Fprintf(os.Stderr, "[restored and ran in %s]\n", ms(t.ready))
	return err
}

// pct returns the q-th percentile of sorted durations (nearest-rank).
func pct(sorted []time.Duration, q float64) time.Duration {
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[max(i, 0)]
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000)
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ") + "\n"
}
