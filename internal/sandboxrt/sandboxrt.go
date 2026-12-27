// Package sandboxrt defines the runtime layer that isolates sandboxes. The
// control plane only talks to this interface, so the demo can run on gVisor
// (no KVM needed) and production on Firecracker without other changes.
package sandboxrt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// ErrUnknownTemplate is returned by Create for a template that is not built.
var ErrUnknownTemplate = errors.New("unknown template")

// Spec describes a sandbox to create.
type Spec struct {
	ID        string
	Template  string
	VCPUs     int
	MemoryMiB int
}

// Instance is one running sandbox.
type Instance interface {
	// Dial opens a connection to envd inside the sandbox.
	Dial(ctx context.Context) (net.Conn, error)
	// Stop destroys the sandbox and its files. It is safe to call twice.
	Stop(ctx context.Context) error
}

// Exiter is implemented by instances that can tell whether the sandbox has
// stopped on its own, for example killed for exceeding its memory limit.
type Exiter interface {
	// Exited reports whether the sandbox has stopped and, if so, why:
	// ReasonOutOfMemory or "exited".
	Exited(ctx context.Context) (bool, string)
}

// Exited reasons for a sandbox stopped at one of its limits.
const (
	ReasonOutOfMemory      = "out of memory"
	ReasonTooManyProcesses = "too many processes"
)

// Runtime creates sandboxes.
type Runtime interface {
	Name() string
	// Create starts a sandbox and returns once envd answers /health.
	Create(ctx context.Context, spec Spec) (Instance, error)
	// Templates lists the templates that can be used in Spec.Template.
	Templates() ([]string, error)
	// Cleanup destroys sandboxes left over from a previous control-plane run.
	Cleanup(ctx context.Context) error
}

// maxSocketPath is the longest usable Unix socket path (sun_path is 108
// bytes including the terminating NUL).
const maxSocketPath = 107

// CheckSocketDir reports an error if dir is too deep for Unix sockets that a
// driver creates up to suffixLen bytes below it, so a bad data directory
// fails at startup instead of on the first sandbox.
func CheckSocketDir(dir string, suffixLen int) error {
	if len(dir)+suffixLen > maxSocketPath {
		return fmt.Errorf("data directory %q is too long for Unix socket paths (max %d characters); use a shorter one such as /var/lib/sandboxd",
			dir, maxSocketPath-suffixLen)
	}
	return nil
}

// HTTPClient returns a client whose connections go to envd inside inst. The
// URL host is ignored; use any placeholder such as http://envd/.
func HTTPClient(inst Instance) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return inst.Dial(ctx)
		},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
	}}
}

// WaitReady polls envd's /health until it answers 200 or ctx ends.
func WaitReady(ctx context.Context, inst Instance) error {
	client := HTTPClient(inst)
	defer client.CloseIdleConnections()
	var lastErr error
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://envd/health", nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("health: %s", resp.Status)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("envd not ready: %w (last error: %v)", ctx.Err(), lastErr)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
