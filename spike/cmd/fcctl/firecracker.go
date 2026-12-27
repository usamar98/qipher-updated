package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// VM is one running Firecracker process, controlled through its API socket.
type VM struct {
	cmd    *exec.Cmd
	client *http.Client
}

// startFirecracker launches a Firecracker process and waits for its API socket.
func startFirecracker(bin, workDir, logPath string) (*VM, error) {
	bin, err := filepath.Abs(bin) // cmd.Dir below would break a relative path
	if err != nil {
		return nil, err
	}
	apiSock := filepath.Join(workDir, "api.sock")
	_ = os.Remove(apiSock)

	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("create log: %w", err)
	}
	defer logFile.Close()

	cmd := exec.Command(bin, "--api-sock", apiSock)
	cmd.Dir = workDir // relative paths in the VM config (the vsock socket) resolve here
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// Don't leak VMs if fcctl dies before its deferred Kill runs.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start firecracker: %w", err)
	}

	vm := &VM{
		cmd: cmd,
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", apiSock)
			},
		}},
	}
	if err := waitFor(2*time.Second, func() bool {
		_, err := os.Stat(apiSock)
		return err == nil
	}); err != nil {
		vm.Kill()
		return nil, fmt.Errorf("api socket %s: %w (see %s)", apiSock, err, logPath)
	}
	return vm, nil
}

// call sends one request to the Firecracker API.
func (vm *VM) call(method, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	req, err := http.NewRequest(method, "http://localhost"+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := vm.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// Kill stops the Firecracker process and reaps it.
func (vm *VM) Kill() {
	_ = vm.cmd.Process.Kill()
	_ = vm.cmd.Wait()
}

func waitFor(timeout time.Duration, ok func() bool) error {
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s", timeout)
		}
		time.Sleep(time.Millisecond)
	}
	return nil
}
