package envd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// event is one NDJSON line streamed to the client by /process/run and
// /code/run.
type event struct {
	Type     string `json:"type"` // start | stdout | stderr | result | error | exit | end | fs | keepalive
	Data     string `json:"data,omitempty"`
	PID      int    `json:"pid,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`

	// File-watch events: Op is create | write | remove | rename | chmod and
	// Name the changed path relative to the watched directory.
	Op  string `json:"op,omitempty"`
	Dir bool   `json:"dir,omitempty"`

	// Code-execution results and errors.
	Text      string `json:"text,omitempty"`
	HTML      string `json:"html,omitempty"`
	PNG       string `json:"png,omitempty"`
	Name      string `json:"name,omitempty"`
	Value     string `json:"value,omitempty"`
	Traceback string `json:"traceback,omitempty"`
}

// stream writes events as NDJSON and flushes each one immediately.
type stream struct {
	mu      sync.Mutex
	enc     *json.Encoder
	flusher http.Flusher
}

func newStream(w http.ResponseWriter) *stream {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	s := &stream{enc: json.NewEncoder(w), flusher: f}
	if f != nil {
		f.Flush()
	}
	return s
}

func (s *stream) send(ev event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enc.Encode(ev); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

type processRequest struct {
	Cmd       string            `json:"cmd"`
	Env       map[string]string `json:"env"`
	Cwd       string            `json:"cwd"`
	TimeoutMS int               `json:"timeout_ms"`
}

// handleProcessRun runs a shell command and streams its output. The command
// and its process group are killed on timeout or when the client disconnects.
// A background child that keeps stdout open keeps the stream open too.
func (s *Server) handleProcessRun(w http.ResponseWriter, r *http.Request) {
	var req processRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cmd == "" {
		writeError(w, http.StatusBadRequest, "cmd is required")
		return
	}
	ctx := r.Context()
	if req.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	cmd := exec.Command("/bin/sh", "-c", req.Cmd)
	cmd.Dir = s.resolvePath(req.Cwd)
	cmd.Env = s.processEnv(req.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := startTracked(cmd); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	out := newStream(w)
	pid := cmd.Process.Pid
	_ = out.send(event{Type: "start", PID: pid})

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go pump(&wg, stdout, "stdout", out)
	go pump(&wg, stderr, "stderr", out)
	wg.Wait()
	waitErr := waitTracked(cmd)
	close(done)

	code := cmd.ProcessState.ExitCode()
	exit := event{Type: "exit", ExitCode: &code}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		exit.Error = "timeout"
	case ctx.Err() != nil:
		exit.Error = "canceled"
	case waitErr != nil && code == -1:
		exit.Error = waitErr.Error()
	}
	_ = out.send(exit)
}

func pump(wg *sync.WaitGroup, r io.Reader, typ string, out *stream) {
	defer wg.Done()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_ = out.send(event{Type: typ, Data: string(buf[:n])})
		}
		if err != nil {
			return
		}
	}
}

// resolvePath makes p absolute relative to the workdir.
func (s *Server) resolvePath(p string) string {
	if p == "" {
		return s.workdir
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(s.workdir, p)
}

// When envd is PID 1 it inherits every orphaned process and must reap them.
// Children started through startTracked are reaped by exec.Cmd.Wait instead,
// so the reaper skips them; reapMu makes Start + registration atomic.
var (
	reapMu  sync.Mutex
	tracked = map[int]bool{}
)

func startTracked(cmd *exec.Cmd) error {
	reapMu.Lock()
	defer reapMu.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	tracked[cmd.Process.Pid] = true
	return nil
}

func waitTracked(cmd *exec.Cmd) error {
	err := cmd.Wait()
	reapMu.Lock()
	delete(tracked, cmd.Process.Pid)
	reapMu.Unlock()
	return err
}

// StartReaper reaps orphaned zombies when running as PID 1. It is a no-op otherwise.
func StartReaper() {
	if os.Getpid() != 1 {
		return
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGCHLD)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-sigs:
			case <-tick.C:
			}
			reapOrphans()
		}
	}()
}

func reapOrphans() {
	reapMu.Lock()
	defer reapMu.Unlock()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	self := []byte(" " + strconv.Itoa(os.Getpid()) + " ")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || tracked[pid] {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// Format: pid (comm) state ppid ... ; comm may contain spaces.
		rest := stat[bytes.LastIndexByte(stat, ')')+1:]
		if len(rest) > 2 && rest[1] == 'Z' && bytes.HasPrefix(rest[2:], self) {
			var ws syscall.WaitStatus
			_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		}
	}
}
