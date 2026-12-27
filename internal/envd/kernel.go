package envd

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed kernel.py
var kernelSource []byte

// interruptGrace is how long an interrupted execution may take to stop before
// the kernel is killed (and its state lost).
const interruptGrace = 5 * time.Second

// prewarmModules are imported by the kernel in a background thread when it
// starts, so the first "import pandas" is fast without delaying the first
// execution. Importing them takes about a second of CPU.
var prewarmModules = "json,numpy,pandas,matplotlib.pyplot"

type kernelManager struct {
	envFn   func(map[string]string) []string
	workdir string

	execMu  sync.Mutex // one execution at a time
	k       *kernel    // guarded by execMu
	prewarm bool       // guarded by execMu: kernels warm up their libraries
}

type kernel struct {
	cmd    *exec.Cmd
	req    *os.File   // kernel fd 3
	events chan event // from kernel fd 4; closed when the kernel exits
	output chan event // raw fd 1/2 output (subprocesses, C extensions)

	stderrMu   sync.Mutex
	stderrTail []byte // last bytes written to fd 2, reported if the kernel dies
}

const stderrTailSize = 2048

func (k *kernel) recordStderr(b []byte) {
	k.stderrMu.Lock()
	defer k.stderrMu.Unlock()
	k.stderrTail = append(k.stderrTail, b...)
	if over := len(k.stderrTail) - stderrTailSize; over > 0 {
		k.stderrTail = k.stderrTail[over:]
	}
}

func (k *kernel) lastStderr() string {
	k.stderrMu.Lock()
	defer k.stderrMu.Unlock()
	return string(k.stderrTail)
}

func newKernelManager(envFn func(map[string]string) []string, workdir string) *kernelManager {
	return &kernelManager{envFn: envFn, workdir: workdir}
}

func (m *kernelManager) start() (*kernel, error) {
	dir := filepath.Join(os.TempDir(), ".envd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	script := filepath.Join(dir, "kernel.py")
	if err := os.WriteFile(script, kernelSource, 0o644); err != nil {
		return nil, err
	}

	reqR, reqW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	evR, evW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		reqW.Close()
		return nil, err
	}
	cmd := exec.Command("python3", "-u", script)
	cmd.Dir = m.workdir
	cmd.Env = append(m.envFn(nil), "MPLBACKEND=Agg", "PYTHONUNBUFFERED=1")
	if m.prewarm {
		cmd.Env = append(cmd.Env, "ENVD_PREWARM="+prewarmModules)
	}
	cmd.ExtraFiles = []*os.File{reqR, evW} // fd 3, fd 4
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	startErr := startTracked(cmd)
	reqR.Close()
	evW.Close()
	if startErr != nil {
		reqW.Close()
		evR.Close()
		return nil, fmt.Errorf("start python kernel: %w", startErr)
	}

	k := &kernel{cmd: cmd, req: reqW, events: make(chan event, 64), output: make(chan event, 64)}
	go func() {
		defer close(k.events)
		defer evR.Close()
		dec := json.NewDecoder(evR)
		for {
			var ev event
			if err := dec.Decode(&ev); err != nil {
				return
			}
			k.events <- ev
		}
	}()
	forward := func(r io.Reader, typ string) {
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if typ == "stderr" {
					k.recordStderr(buf[:n])
				}
				select {
				case k.output <- event{Type: typ, Data: string(buf[:n])}:
				default: // nobody is listening between executions; drop
				}
			}
			if err != nil {
				return
			}
		}
	}
	go forward(stdout, "stdout")
	go forward(stderr, "stderr")
	go func() { _ = waitTracked(cmd) }()
	return k, nil
}

// kill stops the kernel and its children. The caller holds execMu.
func (m *kernelManager) kill() {
	if m.k == nil {
		return
	}
	_ = syscall.Kill(-m.k.cmd.Process.Pid, syscall.SIGKILL)
	m.k.req.Close()
	m.k = nil
}

// run executes code in the persistent kernel and streams events to out.
// Cancelling ctx interrupts the execution (KeyboardInterrupt); if it does not
// stop within interruptGrace, the kernel is killed and restarted next time.
func (m *kernelManager) run(ctx context.Context, code string, out *stream) {
	m.execMu.Lock()
	defer m.execMu.Unlock()

	fail := func(name, msg string) {
		_ = out.send(event{Type: "error", Name: name, Value: msg})
		_ = out.send(event{Type: "end"})
	}
	if m.k == nil {
		k, err := m.start()
		if err != nil {
			fail("KernelError", err.Error())
			return
		}
		m.k = k
	}
	k := m.k
	payload, _ := json.Marshal(map[string]string{"code": code})
	if _, err := k.req.Write(append(payload, '\n')); err != nil {
		m.kill()
		fail("KernelError", "the code kernel is not running; it has been restarted, so try again")
		return
	}

	done := ctx.Done()
	var killDeadline <-chan time.Time
	for {
		select {
		case ev, ok := <-k.events:
			if !ok {
				drainOutput(k, out, 50*time.Millisecond)
				m.kill()
				msg := "the code kernel exited (out of memory, or os._exit); variables were lost"
				if tail := strings.TrimSpace(k.lastStderr()); tail != "" {
					msg += "; last stderr: " + tail
				}
				fail("KernelDied", msg)
				return
			}
			if ev.Type == "end" {
				drainOutput(k, out, 10*time.Millisecond)
				_ = out.send(ev)
				return
			}
			if ev.Type == "error" && ev.Name == "KeyboardInterrupt" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				ev.Name, ev.Value = "TimeoutError", "execution exceeded its timeout"
			}
			_ = out.send(ev)
		case ev := <-k.output:
			_ = out.send(ev)
		case <-done:
			_ = syscall.Kill(-k.cmd.Process.Pid, syscall.SIGINT)
			done = nil
			killDeadline = time.After(interruptGrace)
		case <-killDeadline:
			m.kill()
			fail("TimeoutError", "execution did not stop after interrupt; the kernel was restarted and variables were lost")
			return
		}
	}
}

// drainOutput forwards raw output that arrives shortly after an execution
// ends, since fd 1/2 are not ordered with the event channel.
func drainOutput(k *kernel, out *stream, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		select {
		case ev := <-k.output:
			_ = out.send(ev)
		case <-timer.C:
			return
		}
	}
}

// startPrewarmed starts the kernel now, warming up its libraries in the
// background. Executions sent meanwhile are not held up.
func (m *kernelManager) startPrewarmed() {
	m.execMu.Lock()
	defer m.execMu.Unlock()
	m.prewarm = true
	if m.k == nil {
		if k, err := m.start(); err == nil {
			m.k = k
		}
	}
}

func (m *kernelManager) restart() {
	m.execMu.Lock()
	defer m.execMu.Unlock()
	m.kill()
	if m.prewarm { // start the fresh kernel warming up right away
		if k, err := m.start(); err == nil {
			m.k = k
		}
	}
}

type codeRequest struct {
	Code      string `json:"code"`
	TimeoutMS int    `json:"timeout_ms"`
}

func (s *Server) handleCodeRun(w http.ResponseWriter, r *http.Request) {
	var req codeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	ctx := r.Context()
	if req.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	s.kernel.run(ctx, req.Code, newStream(w))
}

func (s *Server) handleCodeRestart(w http.ResponseWriter, r *http.Request) {
	s.kernel.restart()
	writeJSON(w, http.StatusOK, map[string]string{"status": "restarted"})
}
