// Command envd is the minimal in-sandbox agent for the Phase 0 spike.
// It runs as PID 1 inside the microVM and executes shell commands sent
// by the host over vsock.
//
// Not yet handled (Phase 1): zombie reaping, streaming output, files, PTY, auth.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"

	"sandbox/spike/internal/agentproto"
)

func main() {
	if os.Getpid() == 1 {
		initSystem()
	}
	fd, err := listenVsock(agentproto.Port)
	if err != nil {
		log.Fatalf("envd: listen vsock: %v", err)
	}
	log.Printf("envd: listening on vsock port %d", agentproto.Port)
	for {
		nfd, _, err := unix.Accept(fd)
		if err != nil {
			if !errors.Is(err, unix.EINTR) {
				log.Printf("envd: accept: %v", err)
			}
			continue
		}
		go serve(os.NewFile(uintptr(nfd), "vsock-conn"))
	}
}

// initSystem does the minimum a PID 1 needs before running user commands.
func initSystem() {
	mounts := []struct{ source, target, fstype string }{
		{"proc", "/proc", "proc"},
		{"sysfs", "/sys", "sysfs"},
		{"devtmpfs", "/dev", "devtmpfs"},
		{"tmpfs", "/tmp", "tmpfs"},
	}
	for _, m := range mounts {
		if err := unix.Mount(m.source, m.target, m.fstype, 0, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			log.Printf("envd: mount %s: %v", m.target, err)
		}
	}
	os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	os.Setenv("HOME", "/root")
}

// listenVsock returns a listening AF_VSOCK socket. The net package cannot wrap
// vsock fds, so the raw fd is used directly.
func listenVsock(port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("bind: %w", err)
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("listen: %w", err)
	}
	return fd, nil
}

func serve(conn io.ReadWriteCloser) {
	defer conn.Close()
	dec := json.NewDecoder(conn)
	enc := json.NewEncoder(conn)
	for {
		var req agentproto.Request
		if err := dec.Decode(&req); err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("envd: decode: %v", err)
			}
			return
		}
		if err := enc.Encode(run(req.Cmd)); err != nil {
			log.Printf("envd: encode: %v", err)
			return
		}
	}
}

func run(cmd string) agentproto.Response {
	var stdout, stderr bytes.Buffer
	c := exec.Command("/bin/sh", "-c", cmd)
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	resp := agentproto.Response{Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		resp.ExitCode = exitErr.ExitCode()
	case err != nil:
		resp.ExitCode = -1
		resp.Error = err.Error()
	}
	return resp
}
