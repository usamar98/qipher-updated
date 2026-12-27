package envd

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

const (
	// maxPTYs bounds live terminal sessions per sandbox.
	maxPTYs = 4
	// ptyReplayBytes of recent output are replayed to a viewer that
	// (re)attaches, so a reloaded browser tab shows the screen again.
	ptyReplayBytes = 64 << 10
	// ptyExitedTTL keeps a finished session listed long enough for a viewer
	// to collect its exit code.
	ptyExitedTTL = 30 * time.Second
)

// ptySession is one program running on a pseudo-terminal. It outlives any
// single connection: output keeps flowing to the replay buffer while nobody
// watches, and at most one viewer receives live output at a time (a new
// viewer takes over), so a slow or vanished client can never stall others.
type ptySession struct {
	id   string
	cmd  *exec.Cmd
	tty  *os.File // master side
	done chan struct{}

	mu       sync.Mutex
	replay   []byte
	viewer   *ptyViewer
	exitCode int
	exited   bool
}

type ptyViewer struct {
	ch   chan []byte
	gone chan struct{}
	once sync.Once
}

func (v *ptyViewer) close() { v.once.Do(func() { close(v.gone) }) }

type ptyManager struct {
	mu       sync.Mutex
	sessions map[string]*ptySession
}

func newPTYManager() *ptyManager { return &ptyManager{sessions: map[string]*ptySession{}} }

func (m *ptyManager) get(id string) *ptySession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

var errTooManyPTYs = errors.New("too many terminal sessions in this sandbox")

// start launches cmd on a new pseudo-terminal.
func (m *ptyManager) start(cmd *exec.Cmd, cols, rows uint16) (*ptySession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := 0
	for _, s := range m.sessions {
		if !s.isExited() {
			live++
		}
	}
	if live >= maxPTYs {
		return nil, errTooManyPTYs
	}

	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer slave.Close() // the child keeps its own copy
	if err := pty.Setsize(master, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		master.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	// A new session with the terminal as its controlling tty: Ctrl+C,
	// job control and resize signals then reach the program.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := startTracked(cmd); err != nil {
		master.Close()
		return nil, err
	}

	s := &ptySession{id: newSessionID(), cmd: cmd, tty: master, done: make(chan struct{})}
	m.sessions[s.id] = s
	go s.pump()
	go func() {
		<-s.done
		time.AfterFunc(ptyExitedTTL, func() { m.remove(s.id) })
	}()
	return s, nil
}

func (m *ptyManager) remove(id string) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

// pump copies terminal output to the replay buffer and the current viewer
// until the program exits. A viewer that is attached but slow applies
// backpressure, as a real terminal would.
func (s *ptySession) pump() {
	buf := make([]byte, 32*1024)
	for {
		n, err := s.tty.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			s.replay = append(s.replay, chunk...)
			if over := len(s.replay) - ptyReplayBytes; over > 0 {
				s.replay = s.replay[over:]
			}
			v := s.viewer
			s.mu.Unlock()
			if v != nil {
				select {
				case v.ch <- chunk:
				case <-v.gone:
				}
			}
		}
		if err != nil { // EIO once the program and its children exit
			break
		}
	}
	_ = waitTracked(s.cmd)
	s.tty.Close()
	s.mu.Lock()
	s.exited, s.exitCode = true, s.cmd.ProcessState.ExitCode()
	s.mu.Unlock()
	close(s.done)
}

func (s *ptySession) isExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

// attach makes a new viewer current, displacing any previous one, and
// returns it with a copy of the replay buffer. Taking both under the lock
// means no output is lost or repeated between the two.
func (s *ptySession) attach() (*ptyViewer, []byte) {
	v := &ptyViewer{ch: make(chan []byte, 16), gone: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewer != nil {
		s.viewer.close()
	}
	s.viewer = v
	return v, append([]byte(nil), s.replay...)
}

func (s *ptySession) detach(v *ptyViewer) {
	s.mu.Lock()
	if s.viewer == v {
		s.viewer = nil
	}
	s.mu.Unlock()
	v.close()
}

func (s *ptySession) kill() {
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------- handlers

type ptyCreateRequest struct {
	Cols int               `json:"cols"`
	Rows int               `json:"rows"`
	Cmd  string            `json:"cmd"` // default: a login shell
	Cwd  string            `json:"cwd"`
	Env  map[string]string `json:"env"`
}

type ptyInfo struct {
	ID       string `json:"id"`
	PID      int    `json:"pid"`
	Exited   bool   `json:"exited"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

func (s *ptySession) info() ptyInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := ptyInfo{ID: s.id, PID: s.cmd.Process.Pid, Exited: s.exited}
	if s.exited {
		code := s.exitCode
		i.ExitCode = &code
	}
	return i
}

// clampSize keeps terminal dimensions sane; zero means the default.
func clampSize(v, def int) uint16 {
	switch {
	case v <= 0:
		return uint16(def)
	case v > 1000:
		return 1000
	default:
		return uint16(v)
	}
}

func (s *Server) handlePTYCreate(w http.ResponseWriter, r *http.Request) {
	var req ptyCreateRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	var cmd *exec.Cmd
	switch {
	case req.Cmd != "":
		cmd = exec.Command("/bin/sh", "-c", req.Cmd)
	case fileExists("/bin/bash"):
		cmd = exec.Command("/bin/bash", "-l")
	default:
		cmd = exec.Command("/bin/sh")
	}
	cmd.Dir = s.resolvePath(req.Cwd)
	env := map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"}
	for k, v := range req.Env {
		env[k] = v
	}
	cmd.Env = s.processEnv(env)

	sess, err := s.ptys.start(cmd, clampSize(req.Cols, 80), clampSize(req.Rows, 24))
	switch {
	case errors.Is(err, errTooManyPTYs):
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sess.info())
}

func (s *Server) handlePTYList(w http.ResponseWriter, r *http.Request) {
	s.ptys.mu.Lock()
	list := make([]ptyInfo, 0, len(s.ptys.sessions))
	for _, sess := range s.ptys.sessions {
		list = append(list, sess.info())
	}
	s.ptys.mu.Unlock()
	writeJSON(w, http.StatusOK, list)
}

// withPTY loads the session named in the path or writes a 404.
func (s *Server) withPTY(next func(http.ResponseWriter, *http.Request, *ptySession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.ptys.get(r.PathValue("id"))
		if sess == nil {
			writeError(w, http.StatusNotFound, "terminal session not found")
			return
		}
		next(w, r, sess)
	}
}

// handlePTYOutput streams the session's output: first the replay buffer,
// then live output, then an exit event. A newer viewer ends this stream.
func (s *Server) handlePTYOutput(w http.ResponseWriter, r *http.Request, sess *ptySession) {
	v, replay := sess.attach()
	defer sess.detach(v)
	out := newStream(w)
	send := func(b []byte) error {
		return out.send(event{Type: "data", Data: base64.StdEncoding.EncodeToString(b)})
	}
	if len(replay) > 0 && send(replay) != nil {
		return
	}
	for {
		select {
		case chunk := <-v.ch:
			if send(chunk) != nil {
				return
			}
		case <-sess.done:
			for drained := false; !drained; { // output that raced with exit
				select {
				case chunk := <-v.ch:
					_ = send(chunk)
				default:
					drained = true
				}
			}
			info := sess.info()
			_ = out.send(event{Type: "exit", ExitCode: info.ExitCode})
			return
		case <-v.gone: // another viewer took over
			return
		case <-r.Context().Done():
			return
		}
	}
}

type ptyInputRequest struct {
	Data string `json:"data"` // base64
}

func (s *Server) handlePTYInput(w http.ResponseWriter, r *http.Request, sess *ptySession) {
	var req ptyInputRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.Data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "data must be base64")
		return
	}
	if sess.isExited() {
		writeError(w, http.StatusConflict, "the terminal session has ended")
		return
	}
	if _, err := sess.tty.Write(data); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		writeError(w, http.StatusConflict, "the terminal session has ended")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePTYResize(w http.ResponseWriter, r *http.Request, sess *ptySession) {
	var req struct {
		Cols int `json:"cols"`
		Rows int `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cols <= 0 || req.Rows <= 0 {
		writeError(w, http.StatusBadRequest, "cols and rows are required")
		return
	}
	if err := pty.Setsize(sess.tty, &pty.Winsize{Cols: clampSize(req.Cols, 80), Rows: clampSize(req.Rows, 24)}); err != nil {
		writeError(w, http.StatusConflict, "the terminal session has ended")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePTYKill(w http.ResponseWriter, r *http.Request, sess *ptySession) {
	sess.kill()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-sess.done:
	case <-ctx.Done():
	}
	s.ptys.remove(sess.id)
	w.WriteHeader(http.StatusNoContent)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
