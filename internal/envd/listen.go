package envd

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Listen opens the listener described by addr:
//
//	unix:/run/envd/envd.sock   gVisor (socket shared with the host via --host-uds)
//	vsock:49983                Firecracker (host side is the VM's vsock Unix socket)
//	tcp:127.0.0.1:49983        local development and tests
func Listen(addr string) (net.Listener, error) {
	scheme, rest, ok := strings.Cut(addr, ":")
	if !ok {
		return nil, fmt.Errorf("listen address %q: want scheme:address", addr)
	}
	switch scheme {
	case "unix":
		if err := os.MkdirAll(filepath.Dir(rest), 0o755); err != nil {
			return nil, err
		}
		_ = os.Remove(rest)
		return net.Listen("unix", rest)
	case "tcp":
		return net.Listen("tcp", rest)
	case "vsock":
		port, err := strconv.ParseUint(rest, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("vsock port %q: %w", rest, err)
		}
		return listenVsock(uint32(port))
	default:
		return nil, fmt.Errorf("listen address %q: unknown scheme %q", addr, scheme)
	}
}

// vsockListener adapts a raw AF_VSOCK socket; the net package cannot wrap
// vsock file descriptors itself.
type vsockListener struct {
	fd   int
	port uint32
}

func listenVsock(port uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind: %w", err)
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock listen: %w", err)
	}
	return &vsockListener{fd: fd, port: port}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	for {
		nfd, _, err := unix.Accept4(l.fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &vsockConn{File: os.NewFile(uintptr(nfd), "vsock"), port: l.port}, nil
	}
}

func (l *vsockListener) Close() error   { return unix.Close(l.fd) }
func (l *vsockListener) Addr() net.Addr { return vsockAddr(l.port) }

// vsockConn is a net.Conn over a non-blocking vsock fd. os.File provides
// Read/Write/Close and deadlines through the runtime poller.
type vsockConn struct {
	*os.File
	port uint32
}

// Read and Write unwrap *os.PathError: net/http aborts its background read
// with a past deadline and only treats the result as benign if it is a
// net.Error timeout, which the PathError wrapper is not. Without this every
// request context is cancelled mid-flight.
func (c *vsockConn) Read(b []byte) (int, error) {
	n, err := c.File.Read(b)
	return n, unwrapPathError(err)
}

func (c *vsockConn) Write(b []byte) (int, error) {
	n, err := c.File.Write(b)
	return n, unwrapPathError(err)
}

func unwrapPathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func (c *vsockConn) LocalAddr() net.Addr                { return vsockAddr(c.port) }
func (c *vsockConn) RemoteAddr() net.Addr               { return vsockAddr(0) }
func (c *vsockConn) SetDeadline(t time.Time) error      { return c.File.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.File.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.File.SetWriteDeadline(t) }

type vsockAddr uint32

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return "vsock:" + strconv.FormatUint(uint64(a), 10) }
