// Package envd is the agent that runs inside every sandbox. It exposes
// process, filesystem, code-execution and port-forwarding APIs over HTTP on a
// listener private to the host (a Unix socket for gVisor, vsock for
// Firecracker), so nothing inside the sandbox is reachable from outside
// except through the control plane.
package envd

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
)

// TokenHeader carries the per-sandbox access token set by /init.
const TokenHeader = "X-Access-Token"

// DefaultWorkdir is where relative paths and commands start.
const DefaultWorkdir = "/home/user"

// Server is the envd HTTP API.
type Server struct {
	mux     *http.ServeMux
	kernel  *kernelManager
	ptys    *ptyManager
	bg      *bgManager
	workdir string

	mu    sync.RWMutex
	token string
	env   map[string]string
}

// New returns a Server whose commands start in workdir.
func New(workdir string) *Server {
	s := &Server{mux: http.NewServeMux(), workdir: workdir, env: map[string]string{}}
	s.kernel = newKernelManager(s.processEnv, workdir)
	s.ptys = newPTYManager()
	s.bg = newBGManager()

	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("POST /init", s.handleInit)
	s.mux.Handle("POST /process/run", s.auth(s.handleProcessRun))
	s.mux.Handle("POST /process/start", s.auth(s.handleProcessStart))
	s.mux.Handle("GET /process", s.auth(s.handleProcessList))
	s.mux.Handle("GET /process/{pid}/output", s.auth(s.withProcess(s.handleProcessOutput)))
	s.mux.Handle("POST /process/{pid}/stdin", s.auth(s.withProcess(s.handleProcessStdin)))
	s.mux.Handle("DELETE /process/{pid}", s.auth(s.withProcess(s.handleProcessKill)))
	s.mux.Handle("GET /files", s.auth(s.handleFileRead))
	s.mux.Handle("PUT /files", s.auth(s.handleFileWrite))
	s.mux.Handle("DELETE /files", s.auth(s.handleFileRemove))
	s.mux.Handle("GET /files/list", s.auth(s.handleFileList))
	s.mux.Handle("GET /files/watch", s.auth(s.handleFileWatch))
	s.mux.Handle("POST /files/mkdir", s.auth(s.handleMkdir))
	s.mux.Handle("POST /code/run", s.auth(s.handleCodeRun))
	s.mux.Handle("POST /code/restart", s.auth(s.handleCodeRestart))
	s.mux.Handle("POST /pty", s.auth(s.handlePTYCreate))
	s.mux.Handle("GET /pty", s.auth(s.handlePTYList))
	s.mux.Handle("GET /pty/{id}/output", s.auth(s.withPTY(s.handlePTYOutput)))
	s.mux.Handle("POST /pty/{id}/input", s.auth(s.withPTY(s.handlePTYInput)))
	s.mux.Handle("POST /pty/{id}/resize", s.auth(s.withPTY(s.handlePTYResize)))
	s.mux.Handle("DELETE /pty/{id}", s.auth(s.withPTY(s.handlePTYKill)))
	s.mux.Handle("/port/{port}/{path...}", s.auth(s.handlePortProxy))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

type initRequest struct {
	AccessToken string            `json:"access_token"`
	Env         map[string]string `json:"env"`
	Prewarm     bool              `json:"prewarm"`
}

// handleInit sets the access token once. Firecracker sandboxes are restored
// from a shared snapshot, so the token cannot be baked in at boot.
func (s *Server) handleInit(w http.ResponseWriter, r *http.Request) {
	var req initRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AccessToken == "" {
		writeError(w, http.StatusBadRequest, "access_token is required")
		return
	}
	s.mu.Lock()
	if s.token != "" && !tokenEqual(s.token, req.AccessToken) {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "already initialized")
		return
	}
	s.token = req.AccessToken
	for k, v := range req.Env {
		s.env[k] = v
	}
	s.mu.Unlock()

	if err := os.MkdirAll(s.workdir, 0o755); err != nil {
		log.Printf("envd: create workdir: %v", err)
	}
	if req.Prewarm {
		go s.kernel.startPrewarmed()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "initialized"})
}

func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		token := s.token
		s.mu.RUnlock()
		if token == "" {
			writeError(w, http.StatusServiceUnavailable, "not initialized")
			return
		}
		if !tokenEqual(token, r.Header.Get(TokenHeader)) {
			writeError(w, http.StatusUnauthorized, "invalid access token")
			return
		}
		next(w, r)
	})
}

// processEnv returns the environment for user processes: the sandbox
// defaults from /init, then per-request overrides.
func (s *Server) processEnv(extra map[string]string) []string {
	merged := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME": s.workdir,
		"LANG": "C.UTF-8",
		// Output goes to pipes, where Python would otherwise buffer it and
		// streamed or background output would arrive late or not at all.
		"PYTHONUNBUFFERED": "1",
	}
	s.mu.RLock()
	for k, v := range s.env {
		merged[k] = v
	}
	s.mu.RUnlock()
	for k, v := range extra {
		merged[k] = v
	}
	env := make([]string, 0, len(merged))
	for k, v := range merged {
		env = append(env, k+"="+v)
	}
	return env
}

func tokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// statusFor maps filesystem errors to HTTP status codes.
func statusFor(err error) int {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, os.ErrPermission):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}
