// Package gvisor runs Labs as gVisor (runsc) containers. It needs no KVM,
// so it works on ordinary VPS hosts; isolation comes from gVisor's user-space
// kernel instead of hardware virtualization.
//
// Each Lab gets its own OCI bundle whose root is the shared, read-only
// template rootfs; writes go to an in-memory overlay (--overlay2=root:memory),
// so templates are never modified. envd is bind-mounted from the host and
// listens on a Unix socket that appears in a host directory (--host-uds).
package gvisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"sandbox/internal/sandboxrt"
)

const (
	labHostname   = "lab"
	envdInSandbox = "/usr/local/bin/envd"
	socketDir     = "/run/envd"
	socketName    = "envd.sock"
	startTimeout  = 30 * time.Second
)

// Config configures the driver. Paths should be absolute.
type Config struct {
	Runsc        string // runsc binary
	StateDir     string // runsc --root
	DataDir      string // per-Lab bundles and sockets
	TemplatesDir string // <TemplatesDir>/<name>/rootfs
	Envd         string // envd binary on the host, mounted into every Lab
	Platform     string // systrap (no KVM) or kvm
	// Network is one of:
	//   none      loopback only
	//   isolated  internet egress through a per-Lab network namespace
	//             with NAT; private ranges and the host are blocked (root only)
	//   host      shares the host network stack (development only)
	Network   string
	NetHelper string   // script that sets up/tears down isolated networking
	DNS       []string // resolvers written to the Lab's /etc/resolv.conf
	Rootless  bool     // development without root: no cgroups, no resource limits
}

// maxSlots bounds isolated-network Labs (one /30 each in 10.200.0.0/16).
const maxSlots = 16384

// Runtime is the gVisor driver.
type Runtime struct {
	cfg Config

	mu    sync.Mutex
	slots map[int]bool // isolated-network address slots in use
}

// New validates cfg and returns a driver.
func New(cfg Config) (*Runtime, error) {
	if cfg.Platform == "" {
		cfg.Platform = "systrap"
	}
	if cfg.Network == "" {
		cfg.Network = "none"
	}
	if len(cfg.DNS) == 0 {
		cfg.DNS = []string{"1.1.1.1", "8.8.8.8"}
	}
	// <DataDir>/<12-char id>/run/envd.sock
	if err := sandboxrt.CheckSocketDir(cfg.DataDir, len("/123456789012/run/"+socketName)); err != nil {
		return nil, fmt.Errorf("gvisor: %w", err)
	}
	required := []string{cfg.Runsc, cfg.Envd}
	switch cfg.Network {
	case "none", "host":
	case "isolated":
		if cfg.Rootless {
			return nil, errors.New("gvisor: isolated networking needs root")
		}
		required = append(required, cfg.NetHelper)
	default:
		return nil, fmt.Errorf("gvisor: unsupported network mode %q", cfg.Network)
	}
	for _, p := range required {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("gvisor: %w", err)
		}
	}
	for _, d := range []string{cfg.StateDir, cfg.DataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("gvisor: %w", err)
		}
	}
	return &Runtime{cfg: cfg, slots: map[int]bool{}}, nil
}

func (r *Runtime) allocSlot() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 0; i < maxSlots; i++ {
		if !r.slots[i] {
			r.slots[i] = true
			return i, nil
		}
	}
	return 0, errors.New("gvisor: no free network slots")
}

func (r *Runtime) freeSlot(slot int) {
	r.mu.Lock()
	delete(r.slots, slot)
	r.mu.Unlock()
}

// netHelper runs the isolated-network script: up|down <lab-id> <slot>.
func (r *Runtime) netHelper(ctx context.Context, action, id string, slot int) error {
	out, err := exec.CommandContext(ctx, r.cfg.NetHelper, action, id, strconv.Itoa(slot)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("network %s for %s: %w: %s", action, id, err, bytes.TrimSpace(out))
	}
	return nil
}

func (r *Runtime) runscNetwork() string {
	if r.cfg.Network == "isolated" {
		return "sandbox" // gVisor's netstack takes over the namespace's interface
	}
	return r.cfg.Network
}

func (r *Runtime) Name() string { return "gvisor" }

func (r *Runtime) Templates() ([]string, error) {
	entries, err := os.ReadDir(r.cfg.TemplatesDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if fi, err := os.Stat(filepath.Join(r.cfg.TemplatesDir, e.Name(), "rootfs")); err == nil && fi.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// runsc runs one runsc command with the driver's global flags.
func (r *Runtime) runsc(ctx context.Context, args ...string) ([]byte, error) {
	global := []string{
		"--root", r.cfg.StateDir,
		"--platform", r.cfg.Platform,
		"--network", r.runscNetwork(),
		"--overlay2", "root:memory",
		"--host-uds", "create",
	}
	if r.cfg.Rootless {
		global = append(global, "--rootless", "--ignore-cgroups")
	}
	// Output goes to a file, not a pipe: `run --detach` leaves Lab
	// processes behind that inherit stdout, so a pipe would never reach EOF.
	f, err := os.CreateTemp("", "runsc-out-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	cmd := exec.CommandContext(ctx, r.cfg.Runsc, append(global, args...)...)
	cmd.Stdout, cmd.Stderr = f, f
	runErr := cmd.Run()
	out, _ := os.ReadFile(f.Name())
	if runErr != nil {
		return out, fmt.Errorf("runsc %s: %w: %s", args[0], runErr, bytes.TrimSpace(out))
	}
	return out, nil
}

func (r *Runtime) Create(ctx context.Context, spec sandboxrt.Spec) (sandboxrt.Instance, error) {
	rootfs := filepath.Join(r.cfg.TemplatesDir, spec.Template, "rootfs")
	if fi, err := os.Stat(rootfs); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("%w: %q", sandboxrt.ErrUnknownTemplate, spec.Template)
	}
	dir := filepath.Join(r.cfg.DataDir, spec.ID)
	inst := &instance{rt: r, id: spec.ID, dir: dir, socket: filepath.Join(dir, "run", socketName), slot: -1}
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0o755); err != nil {
		return nil, err
	}
	if err := r.writeNetFiles(dir); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	netns := ""
	if r.cfg.Network == "isolated" {
		slot, err := r.allocSlot()
		if err != nil {
			return nil, err
		}
		inst.slot = slot
		if err := r.netHelper(ctx, "up", spec.ID, slot); err != nil {
			_ = inst.Stop(context.Background())
			return nil, err
		}
		netns = "/var/run/netns/sbx-" + spec.ID
	}

	config, err := json.MarshalIndent(r.ociSpec(spec, rootfs, dir, netns), "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "config.json"), config, 0o600)
	}
	if err != nil {
		_ = inst.Stop(context.Background())
		return nil, err
	}
	if _, err := r.runsc(ctx, "run", "--bundle", dir, "--detach", spec.ID); err != nil {
		_ = inst.Stop(context.Background())
		return nil, err
	}
	if err := sandboxrt.WaitReady(ctx, inst); err != nil {
		_ = inst.Stop(context.Background())
		return nil, fmt.Errorf("gvisor: Lab %s: %w", spec.ID, err)
	}
	return inst, nil
}

// writeNetFiles keeps the Lab's hostname and loopback lookup in sync with
// its UTS namespace. Host resolvers such as 127.0.0.53 are unreachable inside.
func (r *Runtime) writeNetFiles(dir string) error {
	var resolv strings.Builder
	for _, ns := range r.cfg.DNS {
		resolv.WriteString("nameserver " + ns + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "resolv.conf"), []byte(resolv.String()), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "hostname"), []byte(labHostname+"\n"), 0o644); err != nil {
		return err
	}
	// A separate canonical name lets hostname -f return the Lab's name.
	hosts := "127.0.0.1\tlocalhost\n127.0.0.1\t" + labHostname + "\n::1\tlocalhost ip6-localhost ip6-loopback\n"
	return os.WriteFile(filepath.Join(dir, "hosts"), []byte(hosts), 0o644)
}

// ociSpec builds the OCI runtime spec for one Lab. netns is the path of a
// prepared network namespace, or "" for a fresh (loopback-only) one.
const (
	// maxPids bounds the host threads (pids cgroup) of one Lab. Each
	// process needs about two under systrap, and hitting the limit stops the
	// whole Lab. Measured on the 1-CPU server: 2048 allows ~1,000
	// processes and stops a fork bomb with no visible slowdown; at 4096 the
	// bomb stalled the server for ~5 s first.
	maxPids = 2048
	// cpuShares gives Labs a low CPU priority (cgroup v2 weight ~10,
	// against 100 for system services): an idle host still gives a Lab
	// its full quota, but under contention sandboxd, Caddy and SSH come
	// first, so one busy Lab (e.g. a fork bomb) cannot stall the server.
	cpuShares = 256
)

func (r *Runtime) ociSpec(spec sandboxrt.Spec, rootfs, dir, netns string) map[string]any {
	namespaces := []map[string]string{{"type": "pid"}, {"type": "ipc"}, {"type": "uts"}, {"type": "mount"}}
	switch {
	case netns != "":
		namespaces = append(namespaces, map[string]string{"type": "network", "path": netns})
	case r.cfg.Network != "host":
		namespaces = append(namespaces, map[string]string{"type": "network"})
	}
	hostSocketDir := filepath.Join(dir, "run")
	linux := map[string]any{"namespaces": namespaces}
	if !r.cfg.Rootless {
		// pids caps host threads: under systrap every application thread
		// has one, so this also bounds fork bombs.
		resources := map[string]any{"pids": map[string]any{"limit": maxPids}}
		if spec.MemoryMiB > 0 {
			// swap is memory+swap in OCI: equal to the limit means no swap,
			// so a Lab cannot spill past its limit into the host's swap.
			limit := int64(spec.MemoryMiB) << 20
			resources["memory"] = map[string]any{"limit": limit, "swap": limit}
		}
		cpu := map[string]any{"shares": cpuShares}
		if spec.VCPUs > 0 {
			cpu["quota"], cpu["period"] = int64(spec.VCPUs)*100000, 100000
		}
		resources["cpu"] = cpu
		linux["resources"] = resources
	}
	return map[string]any{
		"ociVersion": "1.0.2",
		"hostname":   labHostname,
		"process": map[string]any{
			"terminal": false,
			"user":     map[string]int{"uid": 0, "gid": 0},
			"args":     []string{envdInSandbox, "-listen", "unix:" + socketDir + "/" + socketName},
			"env":      []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root"},
			"cwd":      "/",
		},
		"root": map[string]any{"path": rootfs, "readonly": false},
		"mounts": []map[string]any{
			{"destination": "/proc", "type": "proc", "source": "proc"},
			{"destination": "/dev", "type": "tmpfs", "source": "tmpfs", "options": []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
			{"destination": "/dev/pts", "type": "devpts", "source": "devpts", "options": []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
			{"destination": "/dev/shm", "type": "tmpfs", "source": "shm", "options": []string{"nosuid", "noexec", "nodev", "mode=1777", "size=65536k"}},
			{"destination": "/sys", "type": "sysfs", "source": "sysfs", "options": []string{"nosuid", "noexec", "nodev", "ro"}},
			{"destination": "/tmp", "type": "tmpfs", "source": "tmpfs", "options": []string{"nosuid", "nodev", "mode=1777"}},
			{"destination": envdInSandbox, "type": "bind", "source": r.cfg.Envd, "options": []string{"rbind", "ro"}},
			{"destination": socketDir, "type": "bind", "source": hostSocketDir, "options": []string{"rbind", "rw"}},
			{"destination": "/etc/resolv.conf", "type": "bind", "source": filepath.Join(dir, "resolv.conf"), "options": []string{"rbind", "ro"}},
			{"destination": "/etc/hosts", "type": "bind", "source": filepath.Join(dir, "hosts"), "options": []string{"rbind", "ro"}},
			{"destination": "/etc/hostname", "type": "bind", "source": filepath.Join(dir, "hostname"), "options": []string{"rbind", "ro"}},
		},
		"linux": linux,
	}
}

// Cleanup deletes every container in the driver's state dir and removes
// leftover Lab directories.
func (r *Runtime) Cleanup(ctx context.Context) error {
	out, err := r.runsc(ctx, "list", "--quiet")
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(string(out)) {
		_, _ = r.runsc(ctx, "delete", "--force", id)
	}
	entries, err := os.ReadDir(r.cfg.DataDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(r.cfg.DataDir, e.Name())))
	}
	return errors.Join(errs...)
}

type instance struct {
	rt     *Runtime
	id     string
	dir    string
	socket string
	slot   int // isolated-network slot, or -1
}

func (i *instance) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", i.socket)
}

// Exited reports a Lab whose gVisor kernel has stopped, e.g. killed by
// the host for exceeding its memory cgroup (which the cgroup records).
func (i *instance) Exited(ctx context.Context) (bool, string) {
	out, err := i.rt.runsc(ctx, "state", i.id)
	if err != nil {
		if !strings.Contains(err.Error(), "does not exist") {
			return false, "" // cannot tell; assume it is still running
		}
	} else {
		var st struct{ Status string }
		if json.Unmarshal(out, &st) != nil || st.Status != "stopped" {
			return false, ""
		}
	}
	cg := filepath.Join("/sys/fs/cgroup", i.id)
	if cgroupCount(filepath.Join(cg, "memory.events"), "oom_kill") > 0 {
		return true, sandboxrt.ReasonOutOfMemory
	}
	if cgroupCount(filepath.Join(cg, "pids.events"), "max") > 0 {
		return true, sandboxrt.ReasonTooManyProcesses
	}
	return true, "exited"
}

// cgroupCount reads one counter from a cgroup events file such as
// memory.events ("oom_kill 1"); 0 if absent.
func cgroupCount(file, key string) int {
	data, _ := os.ReadFile(file)
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, key+" "); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
	}
	return 0
}

func (i *instance) Stop(ctx context.Context) error {
	_, _ = i.rt.runsc(ctx, "kill", i.id, "KILL")
	_, delErr := i.rt.runsc(ctx, "delete", "--force", i.id)
	if i.slot >= 0 {
		if err := i.rt.netHelper(ctx, "down", i.id, i.slot); err != nil {
			return err // keep the slot reserved; its interfaces may still exist
		}
		i.rt.freeSlot(i.slot)
		i.slot = -1
	}
	if err := os.RemoveAll(i.dir); err != nil {
		return err
	}
	if delErr != nil && !strings.Contains(delErr.Error(), "does not exist") {
		return delErr
	}
	return nil
}
