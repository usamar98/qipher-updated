package envd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	// maxBackground bounds running background processes per sandbox.
	maxBackground = 16
	// maxBackgroundKept bounds listed processes, running or finished; the
	// oldest finished ones are forgotten first.
	maxBackgroundKept = 64
	// bgOutputBytes of recent stdout+stderr are kept per process.
	bgOutputBytes = 1 << 20
	// bgExitedTTL keeps a finished process listed so its output and exit
	// code can still be read.
	bgExitedTTL = 10 * time.Minute
	// bgPipeGrace is how long output is still awaited after the process
	// exits; a child it left behind may hold the pipes open indefinitely.
	bgPipeGrace = time.Second
)

// bgProcess is a command started by /process/start. It is not tied to any
// request: it runs until it exits, is killed or times out, and its output
// is kept in a log that any number of followers can read and tail.
type bgProcess struct {
	pid     int
	cmdline string
	started time.Time
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	done    chan struct{} // closed once exited is set

	mu       sync.Mutex
	log      []event // stdout/stderr events, oldest first
	logBytes int
	dropped  int           // events dropped from the front of log
	changed  chan struct{} // closed and replaced whenever log grows
	exited   bool
	exitCode int
	errText  string // "timeout" or "killed"
}

type bgManager struct {
	mu    sync.Mutex
	procs map[int]*bgProcess
}

func newBGManager() *bgManager { return &bgManager{procs: map[int]*bgProcess{}} }

func (m *bgManager) get(pid int) *bgProcess {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.procs[pid]
}

var errTooManyBackground = errors.New("too many background processes in this sandbox")

// start launches cmd in its own process group with output captured.
func (m *bgManager) start(cmd *exec.Cmd, cmdline string, timeout time.Duration) (*bgProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := 0
	for _, p := range m.procs {
		if !p.isExited() {
			live++
		}
	}
	if live >= maxBackground {
		return nil, errTooManyBackground
	}

	// os.Pipe rather than StdoutPipe: Wait must not close the read ends
	// before the pumps have drained them.
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = startTracked(cmd)
	outW.Close() // the child keeps its own copies
	errW.Close()
	if err != nil {
		outR.Close()
		errR.Close()
		return nil, err
	}

	p := &bgProcess{
		pid: cmd.Process.Pid, cmdline: cmdline, started: time.Now(), cmd: cmd,
		stdin: stdin, done: make(chan struct{}), changed: make(chan struct{}),
	}
	m.procs[p.pid] = p
	m.evict()

	var pumps sync.WaitGroup
	pumps.Add(2)
	go p.pump(&pumps, outR, "stdout")
	go p.pump(&pumps, errR, "stderr")
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() { p.kill("timeout") })
	}
	go func() {
		_ = waitTracked(cmd)
		if timer != nil {
			timer.Stop()
		}
		drained := make(chan struct{})
		go func() { pumps.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(bgPipeGrace):
		}
		p.mu.Lock()
		p.exited, p.exitCode = true, cmd.ProcessState.ExitCode()
		p.notifyLocked()
		p.mu.Unlock()
		close(p.done)
		time.AfterFunc(bgExitedTTL, func() { m.remove(p.pid) })
	}()
	return p, nil
}

// evict forgets the oldest finished processes beyond maxBackgroundKept.
// Called with m.mu held.
func (m *bgManager) evict() {
	if len(m.procs) <= maxBackgroundKept {
		return
	}
	var finished []*bgProcess
	for _, p := range m.procs {
		if p.isExited() {
			finished = append(finished, p)
		}
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].started.Before(finished[j].started) })
	for _, p := range finished {
		if len(m.procs) <= maxBackgroundKept {
			return
		}
		delete(m.procs, p.pid)
	}
}

func (m *bgManager) remove(pid int) {
	m.mu.Lock()
	delete(m.procs, pid)
	m.mu.Unlock()
}

func (p *bgProcess) pump(wg *sync.WaitGroup, r *os.File, typ string) {
	defer wg.Done()
	defer r.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.append(event{Type: typ, Data: string(buf[:n])})
		}
		if err != nil {
			return
		}
	}
}

func (p *bgProcess) append(ev event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, ev)
	p.logBytes += len(ev.Data)
	for p.logBytes > bgOutputBytes && len(p.log) > 1 {
		p.logBytes -= len(p.log[0].Data)
		p.log = p.log[1:]
		p.dropped++
	}
	p.notifyLocked()
}

func (p *bgProcess) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// since returns the events after position next (counted from the first
// event ever logged), the new position, whether the process has exited,
// and a channel that is closed when there is more to read.
func (p *bgProcess) since(next int) ([]event, int, bool, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if next < p.dropped { // the follower fell behind the buffer
		next = p.dropped
	}
	evs := append([]event(nil), p.log[next-p.dropped:]...)
	return evs, p.dropped + len(p.log), p.exited, p.changed
}

func (p *bgProcess) isExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

func (p *bgProcess) kill(reason string) {
	p.mu.Lock()
	if !p.exited && p.errText == "" {
		p.errText = reason
	}
	p.mu.Unlock()
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
}

// ---------------------------------------------------------------- handlers

type bgInfo struct {
	PID       int       `json:"pid"`
	Cmd       string    `json:"cmd"`
	StartedAt time.Time `json:"started_at"`
	Exited    bool      `json:"exited"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Error     string    `json:"error,omitempty"`
}

func (p *bgProcess) info() bgInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := bgInfo{PID: p.pid, Cmd: p.cmdline, StartedAt: p.started, Exited: p.exited}
	if p.exited {
		code := p.exitCode
		i.ExitCode, i.Error = &code, p.errText
	}
	return i
}

func (s *Server) handleProcessStart(w http.ResponseWriter, r *http.Request) {
	var req processRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cmd == "" {
		writeError(w, http.StatusBadRequest, "cmd is required")
		return
	}
	cmd := exec.Command("/bin/sh", "-c", req.Cmd)
	cmd.Dir = s.resolvePath(req.Cwd)
	cmd.Env = s.processEnv(req.Env)
	p, err := s.bg.start(cmd, req.Cmd, time.Duration(req.TimeoutMS)*time.Millisecond)
	switch {
	case errors.Is(err, errTooManyBackground):
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, p.info())
}

func (s *Server) handleProcessList(w http.ResponseWriter, r *http.Request) {
	s.bg.mu.Lock()
	list := make([]bgInfo, 0, len(s.bg.procs))
	for _, p := range s.bg.procs {
		list = append(list, p.info())
	}
	s.bg.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].StartedAt.Before(list[j].StartedAt) })
	writeJSON(w, http.StatusOK, list)
}

// withProcess loads the background process named in the path or writes a 404.
func (s *Server) withProcess(next func(http.ResponseWriter, *http.Request, *bgProcess)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pid, err := strconv.Atoi(r.PathValue("pid"))
		p := s.bg.get(pid)
		if err != nil || p == nil {
			writeError(w, http.StatusNotFound, "process not found")
			return
		}
		next(w, r, p)
	}
}

// handleProcessOutput streams the kept output, then (unless ?follow=0) live
// output, then an exit event once the process has finished.
func (s *Server) handleProcessOutput(w http.ResponseWriter, r *http.Request, p *bgProcess) {
	follow := r.URL.Query().Get("follow") != "0"
	out := newStream(w)
	if out.send(event{Type: "start", PID: p.pid}) != nil {
		return
	}
	next := 0
	for {
		evs, n, exited, changed := p.since(next)
		next = n
		for _, ev := range evs {
			if out.send(ev) != nil {
				return
			}
		}
		if exited {
			info := p.info()
			_ = out.send(event{Type: "exit", ExitCode: info.ExitCode, Error: info.Error})
			return
		}
		if !follow {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

type processStdinRequest struct {
	Data string `json:"data"` // base64
	EOF  bool   `json:"eof"`  // close stdin after writing data
}

func (s *Server) handleProcessStdin(w http.ResponseWriter, r *http.Request, p *bgProcess) {
	var req processStdinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "data must be base64")
		return
	}
	if p.isExited() {
		writeError(w, http.StatusConflict, "the process has exited")
		return
	}
	if len(data) > 0 {
		if _, err := p.stdin.Write(data); err != nil {
			writeError(w, http.StatusConflict, "stdin is closed")
			return
		}
	}
	if req.EOF {
		_ = p.stdin.Close()
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleProcessKill kills the process group and waits briefly for it to go.
// The process stays listed with its output until bgExitedTTL.
func (s *Server) handleProcessKill(w http.ResponseWriter, r *http.Request, p *bgProcess) {
	p.kill("killed")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-p.done:
	case <-ctx.Done():
	}
	writeJSON(w, http.StatusOK, p.info())
}
