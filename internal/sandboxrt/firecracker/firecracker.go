// Package firecracker runs sandboxes as Firecracker microVMs restored from
// per-template memory snapshots. It needs KVM (bare metal or nested
// virtualization) and gives hardware-level isolation.
//
// Each template is booted once and snapshotted. A sandbox is a fresh
// Firecracker process that loads that snapshot in its own directory: the VM
// config stores relative paths (disk "rootfs.ext4", vsock "v.sock"), so every
// sandbox resolves them to its private disk copy and socket. Disk copies use
// reflinks where the filesystem supports them (XFS, btrfs).
//
// Not yet supported: networking (vsock only) and per-sandbox CPU/memory
// sizes (fixed when the snapshot is taken).
package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"sandbox/internal/sandboxrt"
)

const (
	envdPort  = 49983
	vsockFile = "v.sock"
	diskFile  = "rootfs.ext4"
	bootArgs  = "console=ttyS0 reboot=k panic=1 pci=off quiet loglevel=1 init=/usr/local/bin/envd"
)

// Config configures the driver. Paths should be absolute.
type Config struct {
	Firecracker  string // firecracker binary
	Kernel       string // uncompressed guest kernel (vmlinux)
	TemplatesDir string // <TemplatesDir>/<name>/rootfs.ext4 (scripts/build-fc-image.sh)
	DataDir      string // snapshots/ and sandboxes/
	VCPUs        int
	MemoryMiB    int
}

// Runtime is the Firecracker driver.
type Runtime struct {
	cfg    Config
	snapMu sync.Mutex // serializes snapshot builds
}

// New validates cfg and returns a driver.
func New(cfg Config) (*Runtime, error) {
	if cfg.VCPUs <= 0 {
		cfg.VCPUs = 1
	}
	if cfg.MemoryMiB <= 0 {
		cfg.MemoryMiB = 1024
	}
	// Longest socket: <DataDir>/snapshots/<template, up to 32 chars>/api.sock
	if err := sandboxrt.CheckSocketDir(cfg.DataDir, len("/snapshots/")+32+len("/api.sock")); err != nil {
		return nil, fmt.Errorf("firecracker: %w", err)
	}
	for _, p := range []string{cfg.Firecracker, cfg.Kernel} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("firecracker: KVM not available: %w", err)
	}
	kvm.Close()
	for _, d := range []string{"snapshots", "sandboxes"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, d), 0o700); err != nil {
			return nil, fmt.Errorf("firecracker: %w", err)
		}
	}
	return &Runtime{cfg: cfg}, nil
}

func (r *Runtime) Name() string { return "firecracker" }

func (r *Runtime) Templates() ([]string, error) {
	entries, err := os.ReadDir(r.cfg.TemplatesDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(r.cfg.TemplatesDir, e.Name(), diskFile)); err == nil {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// snapshot returns the snapshot directory for a template, building it if it
// is missing or older than the template disk.
func (r *Runtime) snapshot(ctx context.Context, template string) (string, error) {
	r.snapMu.Lock()
	defer r.snapMu.Unlock()

	src := filepath.Join(r.cfg.TemplatesDir, template, diskFile)
	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("%w: %q", sandboxrt.ErrUnknownTemplate, template)
	}
	dir := filepath.Join(r.cfg.DataDir, "snapshots", template)
	if fi, err := os.Stat(filepath.Join(dir, "vmstate")); err == nil && fi.ModTime().After(srcInfo.ModTime()) {
		return dir, nil
	}

	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := copyDisk(ctx, src, filepath.Join(dir, diskFile)); err != nil {
		return "", err
	}
	vm, err := startVM(r.cfg.Firecracker, dir)
	if err != nil {
		return "", err
	}
	defer vm.kill()

	kernel, _ := filepath.Abs(r.cfg.Kernel)
	steps := []struct {
		method, path string
		body         any
	}{
		{"PUT", "/boot-source", map[string]any{"kernel_image_path": kernel, "boot_args": bootArgs}},
		{"PUT", "/drives/rootfs", map[string]any{"drive_id": "rootfs", "path_on_host": diskFile, "is_root_device": true, "is_read_only": false}},
		{"PUT", "/machine-config", map[string]any{"vcpu_count": r.cfg.VCPUs, "mem_size_mib": r.cfg.MemoryMiB}},
		{"PUT", "/vsock", map[string]any{"guest_cid": 3, "uds_path": vsockFile}},
		{"PUT", "/actions", map[string]any{"action_type": "InstanceStart"}},
	}
	for _, s := range steps {
		if err := vm.call(ctx, s.method, s.path, s.body); err != nil {
			return "", err
		}
	}
	bootCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := sandboxrt.WaitReady(bootCtx, &instance{dir: dir}); err != nil {
		return "", fmt.Errorf("firecracker: boot %s: %w (see %s)", template, err, filepath.Join(dir, "firecracker.log"))
	}
	if err := vm.call(ctx, "PATCH", "/vm", map[string]any{"state": "Paused"}); err != nil {
		return "", err
	}
	if err := vm.call(ctx, "PUT", "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": filepath.Join(dir, "vmstate"),
		"mem_file_path": filepath.Join(dir, "mem"),
	}); err != nil {
		_ = os.Remove(filepath.Join(dir, "vmstate")) // never leave a half-written snapshot
		return "", err
	}
	return dir, nil
}

func (r *Runtime) Create(ctx context.Context, spec sandboxrt.Spec) (sandboxrt.Instance, error) {
	snap, err := r.snapshot(ctx, spec.Template)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(r.cfg.DataDir, "sandboxes", spec.ID)
	inst := &instance{dir: dir}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := copyDisk(ctx, filepath.Join(snap, diskFile), filepath.Join(dir, diskFile)); err != nil {
		_ = inst.Stop(ctx)
		return nil, err
	}
	if inst.vm, err = startVM(r.cfg.Firecracker, dir); err != nil {
		_ = inst.Stop(ctx)
		return nil, err
	}
	if err := inst.vm.call(ctx, "PUT", "/snapshot/load", map[string]any{
		"snapshot_path": filepath.Join(snap, "vmstate"),
		"mem_backend":   map[string]any{"backend_type": "File", "backend_path": filepath.Join(snap, "mem")},
		"resume_vm":     true,
	}); err != nil {
		_ = inst.Stop(ctx)
		return nil, err
	}
	readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := sandboxrt.WaitReady(readyCtx, inst); err != nil {
		_ = inst.Stop(ctx)
		return nil, fmt.Errorf("firecracker: sandbox %s: %w", spec.ID, err)
	}
	return inst, nil
}

// Cleanup removes leftover sandbox directories. Their Firecracker processes
// died with the previous control plane (Pdeathsig).
func (r *Runtime) Cleanup(ctx context.Context) error {
	dir := filepath.Join(r.cfg.DataDir, "sandboxes")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	return errors.Join(errs...)
}

type instance struct {
	dir string
	vm  *vm
}

// Dial connects to envd through Firecracker's host-side vsock socket, which
// needs a "CONNECT <port>" handshake before the stream is usable.
func (i *instance) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(i.dir, vsockFile))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", envdPort); err != nil {
		conn.Close()
		return nil, err
	}
	// Read the reply one byte at a time so no stream data is consumed.
	var line []byte
	b := make([]byte, 1)
	for len(line) < 64 {
		if _, err := conn.Read(b); err != nil {
			conn.Close()
			return nil, fmt.Errorf("vsock handshake: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	if !strings.HasPrefix(string(line), "OK ") {
		conn.Close()
		return nil, fmt.Errorf("vsock handshake: unexpected reply %q", line)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (i *instance) Stop(ctx context.Context) error {
	if i.vm != nil {
		i.vm.kill()
	}
	return os.RemoveAll(i.dir)
}

// vm is one Firecracker process controlled through its API socket.
type vm struct {
	cmd    *exec.Cmd
	client *http.Client
}

// startVM launches Firecracker with its working directory set to dir, so
// relative paths in the VM config resolve inside dir.
func startVM(bin, dir string) (*vm, error) {
	bin, err := filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	apiSock := filepath.Join(dir, "api.sock")
	_ = os.Remove(apiSock)
	_ = os.Remove(filepath.Join(dir, vsockFile))
	logPath := filepath.Join(dir, "firecracker.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()

	cmd := exec.Command(bin, "--api-sock", apiSock)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// VMs must not outlive the control plane.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start firecracker: %w", err)
	}
	v := &vm{cmd: cmd, client: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", apiSock)
		},
	}}}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(apiSock); err == nil {
			return v, nil
		}
		if time.Now().After(deadline) {
			v.kill()
			return nil, fmt.Errorf("firecracker API socket did not appear (see %s)", logPath)
		}
		time.Sleep(time.Millisecond)
	}
}

func (v *vm) call(ctx context.Context, method, path string, body any) error {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("firecracker %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("firecracker %s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

func (v *vm) kill() {
	_ = v.cmd.Process.Kill()
	_ = v.cmd.Wait()
}

// copyDisk copies a disk image, sharing blocks (reflink) where possible and
// keeping it sparse otherwise.
func copyDisk(ctx context.Context, src, dst string) error {
	out, err := exec.CommandContext(ctx, "cp", "--reflink=auto", "--sparse=always", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("copy disk: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
