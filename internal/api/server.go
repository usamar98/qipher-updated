// Package api is the control plane: it authenticates API keys, creates and
// destroys sandboxes through a sandboxrt.Runtime, enforces timeouts and
// limits, and proxies SDK traffic and preview URLs to envd in each sandbox.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"sandbox/internal/envd"
	"sandbox/internal/sandboxrt"
	"sandbox/internal/store"
)

// Config configures the control plane.
type Config struct {
	APIKeys         []string      // accepted API keys (held only as SHA-256 hashes)
	Domain          string        // preview domain: <port>-<id>.<Domain>
	DefaultTemplate string        // used when a request names no template
	DefaultTimeout  time.Duration // sandbox lifetime when a request gives none
	MaxTimeout      time.Duration
	MaxSandboxes    int // running + starting
	VCPUs           int
	MemoryMiB       int
	ReapInterval    time.Duration // how often expired sandboxes are destroyed

	// Web app (dashboard + playground). Without a Store only the API keys
	// above work and the web app is disabled.
	Store         *store.Store
	SignupCode    string        // required to sign up; empty means signup is open
	SecureCookies bool          // set the Secure flag (true behind HTTPS)
	SessionTTL    time.Duration // login lifetime
}

// Server is the control-plane HTTP API.
type Server struct {
	cfg  Config
	rt   sandboxrt.Runtime
	keys map[[32]byte]bool
	mux  *http.ServeMux

	mu        sync.Mutex
	sandboxes map[string]*sandbox
	starting  int

	logins     *rateLimiter
	challenges *walletChallenges
	stopReaper context.CancelFunc
}

type sandbox struct {
	ID        string
	Owner     int64 // user ID; 0 for sandboxes created with an admin (env) key
	Template  string
	Metadata  map[string]string
	CreatedAt time.Time
	ExpiresAt time.Time // guarded by Server.mu

	inst  sandboxrt.Instance
	token string
	envd  *http.Client
}

// sandboxView is the public JSON form of a sandbox.
type sandboxView struct {
	ID        string            `json:"sandbox_id"`
	Template  string            `json:"template"`
	Metadata  map[string]string `json:"metadata"`
	CreatedAt time.Time         `json:"created_at"`
	ExpiresAt time.Time         `json:"expires_at"`
}

func (sb *sandbox) view() sandboxView {
	return sandboxView{ID: sb.ID, Template: sb.Template, Metadata: sb.Metadata, CreatedAt: sb.CreatedAt, ExpiresAt: sb.ExpiresAt}
}

// New returns a Server and starts its reaper. Call Close to stop it.
func New(cfg Config, rt sandboxrt.Runtime) *Server {
	if cfg.ReapInterval <= 0 {
		cfg.ReapInterval = time.Second
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 7 * 24 * time.Hour
	}
	s := &Server{cfg: cfg, rt: rt, keys: map[[32]byte]bool{}, mux: http.NewServeMux(), sandboxes: map[string]*sandbox{},
		logins: newRateLimiter(10, time.Minute), challenges: newWalletChallenges()}
	for _, k := range cfg.APIKeys {
		if k = strings.TrimSpace(k); k != "" {
			s.keys[sha256.Sum256([]byte(k))] = true
		}
	}

	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "runtime": rt.Name()})
	})
	s.mux.HandleFunc("GET /internal/tls-ask", s.handleTLSAsk)
	s.mux.Handle("GET /templates", s.auth(s.handleTemplates))
	s.mux.Handle("POST /sandboxes", s.auth(s.handleCreate))
	s.mux.Handle("GET /sandboxes", s.auth(s.handleList))
	s.mux.Handle("GET /sandboxes/{id}", s.auth(s.withSandbox(s.handleGet)))
	s.mux.Handle("DELETE /sandboxes/{id}", s.auth(s.withSandbox(s.handleKill)))
	s.mux.Handle("POST /sandboxes/{id}/timeout", s.auth(s.withSandbox(s.handleTimeout)))
	s.mux.Handle("/sandboxes/{id}/envd/{path...}", s.auth(s.withSandbox(s.handleEnvdProxy)))
	if cfg.Store != nil {
		s.routeWebApp()
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.stopReaper = cancel
	go s.reap(ctx)
	return s
}

// ServeHTTP routes preview hosts (<port>-<id>.<domain>) to the sandbox and
// everything else to the API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if port, id, ok := s.parsePreviewHost(r.Host); ok {
		s.handlePreview(w, r, port, id)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Close stops the reaper and destroys every sandbox.
func (s *Server) Close() {
	s.stopReaper()
	s.mu.Lock()
	all := make([]*sandbox, 0, len(s.sandboxes))
	for id, sb := range s.sandboxes {
		all = append(all, sb)
		delete(s.sandboxes, id)
	}
	s.mu.Unlock()
	for _, sb := range all {
		s.destroy(sb, "shutdown")
	}
}

// principal is the authenticated caller.
type principal struct {
	userID int64
	admin  bool // configured (env) API key: sees every sandbox
}

type principalKey struct{}

func callerOf(r *http.Request) principal {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p
}

// authenticate resolves the caller from an API key (X-API-Key or Bearer) or,
// for the web app, a session cookie.
func (s *Server) authenticate(r *http.Request) (principal, int, string) {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if key != "" {
		if s.keys[sha256.Sum256([]byte(key))] {
			return principal{admin: true}, 0, ""
		}
		if s.cfg.Store != nil {
			if uid, err := s.cfg.Store.APIKeyUser(key); err == nil {
				return principal{userID: uid}, 0, ""
			}
		}
		return principal{}, http.StatusUnauthorized, "invalid API key"
	}
	if u, ok := s.sessionUser(r); ok {
		// Browsers only send this header from our own pages (it would need a
		// CORS preflight), so it blocks cross-site and preview-subdomain CSRF.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(csrfHeader) != csrfValue {
			return principal{}, http.StatusForbidden, "missing " + csrfHeader + " header"
		}
		return principal{userID: u.ID}, 0, ""
	}
	return principal{}, http.StatusUnauthorized, "missing API key or login"
}

func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticate(r)
		if status != 0 {
			writeError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

type sandboxHandler func(http.ResponseWriter, *http.Request, *sandbox)

// withSandbox loads the sandbox in the path. Other users' sandboxes are
// reported as not found.
func (s *Server) withSandbox(next sandboxHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sb := s.lookup(r.PathValue("id"))
		if p := callerOf(r); sb == nil || (!p.admin && sb.Owner != p.userID) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		next(w, r, sb)
	}
}

func (s *Server) lookup(id string) *sandbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandboxes[id]
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request) {
	names, err := s.rt.Templates()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, names)
}

type createRequest struct {
	Template string            `json:"template"`
	Timeout  int               `json:"timeout"` // seconds
	Metadata map[string]string `json:"metadata"`
	EnvVars  map[string]string `json:"env_vars"`
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	if req.Template == "" {
		req.Template = s.cfg.DefaultTemplate
	}
	timeout, err := s.clampTimeout(req.Timeout)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	if len(s.sandboxes)+s.starting >= s.cfg.MaxSandboxes {
		s.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("sandbox limit reached (%d); kill one first", s.cfg.MaxSandboxes))
		return
	}
	s.starting++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.starting--
		s.mu.Unlock()
	}()

	start := time.Now()
	sb := &sandbox{ID: newID(), Owner: callerOf(r).userID, Template: req.Template, Metadata: req.Metadata, token: newToken()}
	if sb.Metadata == nil {
		sb.Metadata = map[string]string{}
	}
	inst, err := s.rt.Create(r.Context(), sandboxrt.Spec{
		ID: sb.ID, Template: sb.Template, VCPUs: s.cfg.VCPUs, MemoryMiB: s.cfg.MemoryMiB,
	})
	if errors.Is(err, sandboxrt.ErrUnknownTemplate) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		log.Printf("sandboxd: create %s: %v", sb.ID, err)
		writeError(w, http.StatusInternalServerError, "failed to start sandbox")
		return
	}
	sb.inst = inst
	sb.envd = sandboxrt.HTTPClient(inst)
	if err := s.initEnvd(r.Context(), sb, req.EnvVars); err != nil {
		log.Printf("sandboxd: init %s: %v", sb.ID, err)
		s.destroy(sb, "init failed")
		writeError(w, http.StatusInternalServerError, "failed to initialize sandbox")
		return
	}

	sb.CreatedAt = time.Now().UTC()
	s.mu.Lock()
	sb.ExpiresAt = sb.CreatedAt.Add(timeout)
	s.sandboxes[sb.ID] = sb
	v := sb.view()
	s.mu.Unlock()
	if s.cfg.Store != nil {
		if err := s.cfg.Store.StartSandbox(sb.ID, sb.Owner, sb.Template, sb.CreatedAt); err != nil {
			log.Printf("sandboxd: record usage %s: %v", sb.ID, err)
		}
	}
	log.Printf("sandboxd: created %s (template %s) in %s", sb.ID, sb.Template, time.Since(start).Round(time.Millisecond))
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) initEnvd(ctx context.Context, sb *sandbox, env map[string]string) error {
	body, _ := json.Marshal(map[string]any{"access_token": sb.token, "env": env, "prewarm": true})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://envd/init", strings.NewReader(string(body)))
	resp, err := sb.envd.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("envd init: %s", resp.Status)
	}
	return nil
}

func (s *Server) clampTimeout(seconds int) (time.Duration, error) {
	if seconds < 0 {
		return 0, errors.New("timeout must be positive")
	}
	if seconds == 0 {
		return s.cfg.DefaultTimeout, nil
	}
	d := time.Duration(seconds) * time.Second
	if d > s.cfg.MaxTimeout {
		return 0, fmt.Errorf("timeout may be at most %d seconds", int(s.cfg.MaxTimeout.Seconds()))
	}
	return d, nil
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	p := callerOf(r)
	s.mu.Lock()
	list := make([]sandboxView, 0, len(s.sandboxes))
	for _, sb := range s.sandboxes {
		if p.admin || sb.Owner == p.userID {
			list = append(list, sb.view())
		}
	}
	s.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request, sb *sandbox) {
	s.mu.Lock()
	v := sb.view()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleKill(w http.ResponseWriter, r *http.Request, sb *sandbox) {
	s.mu.Lock()
	_, ok := s.sandboxes[sb.ID]
	delete(s.sandboxes, sb.ID)
	s.mu.Unlock()
	if ok {
		s.destroy(sb, "killed")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTimeout(w http.ResponseWriter, r *http.Request, sb *sandbox) {
	var req struct {
		Timeout int `json:"timeout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Timeout <= 0 {
		writeError(w, http.StatusBadRequest, "timeout (seconds) is required")
		return
	}
	d, err := s.clampTimeout(req.Timeout)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	sb.ExpiresAt = time.Now().UTC().Add(d)
	v := sb.view()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, v)
}

// handleEnvdProxy forwards /sandboxes/{id}/envd/<path> to envd, adding the
// sandbox's access token so clients only ever need their API key.
func (s *Server) handleEnvdProxy(w http.ResponseWriter, r *http.Request, sb *sandbox) {
	s.proxy(sb, "/"+r.PathValue("path")).ServeHTTP(w, r)
}

func (s *Server) proxy(sb *sandbox, path string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: "envd"})
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del("X-API-Key")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Set(envd.TokenHeader, sb.token)
		},
		Transport:     sb.envd.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("sandboxd: proxy %s%s: %v", sb.ID, path, err)
			if reason, dead := s.checkExited(sb); dead {
				writeError(w, http.StatusGone, s.stoppedMessage(reason))
				return
			}
			writeError(w, http.StatusBadGateway, "sandbox is not reachable")
		},
	}
}

var previewLabel = regexp.MustCompile(`^([0-9]{1,5})-([a-z0-9]+)$`)

// parsePreviewHost recognizes <port>-<id>.<domain>.
func (s *Server) parsePreviewHost(host string) (port, id string, ok bool) {
	if s.cfg.Domain == "" {
		return "", "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, found := strings.CutSuffix(strings.ToLower(host), "."+s.cfg.Domain)
	if !found {
		return "", "", false
	}
	m := previewLabel.FindStringSubmatch(label)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// handlePreview serves a public preview URL by forwarding to the port inside
// the sandbox. Like E2B, preview URLs need no API key.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, port, id string) {
	sb := s.lookup(id)
	if sb == nil {
		writeError(w, http.StatusNotFound, "sandbox not found")
		return
	}
	s.proxy(sb, "/port/"+port+r.URL.Path).ServeHTTP(w, r)
}

// handleTLSAsk lets Caddy's on-demand TLS issue certificates only for the
// API domain and for preview hosts of sandboxes that exist.
func (s *Server) handleTLSAsk(w http.ResponseWriter, r *http.Request) {
	domain := r.URL.Query().Get("domain")
	if domain == s.cfg.Domain {
		w.WriteHeader(http.StatusOK)
		return
	}
	if _, id, ok := s.parsePreviewHost(domain); ok && s.lookup(id) != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// exitCheckEvery is how many reap ticks pass between checks for sandboxes
// that stopped on their own (each check may run a runtime command).
const exitCheckEvery = 5

func (s *Server) reap(ctx context.Context) {
	tick := time.NewTicker(s.cfg.ReapInterval)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		var expired, live []*sandbox
		s.mu.Lock()
		for id, sb := range s.sandboxes {
			if now.After(sb.ExpiresAt) {
				expired = append(expired, sb)
				delete(s.sandboxes, id)
			} else {
				live = append(live, sb)
			}
		}
		s.mu.Unlock()
		for _, sb := range expired {
			s.destroy(sb, "timeout")
		}
		if n%exitCheckEvery == 0 {
			for _, sb := range live {
				s.checkExited(sb)
			}
		}
	}
}

// checkExited destroys sb if its runtime reports that it stopped on its own
// (freeing its slot) and returns why.
func (s *Server) checkExited(sb *sandbox) (string, bool) {
	ex, ok := sb.inst.(sandboxrt.Exiter)
	if !ok {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dead, reason := ex.Exited(ctx)
	if !dead {
		return "", false
	}
	s.mu.Lock()
	mine := s.sandboxes[sb.ID] == sb
	if mine {
		delete(s.sandboxes, sb.ID)
	}
	s.mu.Unlock()
	if mine {
		s.destroy(sb, reason)
	}
	return reason, true
}

func (s *Server) stoppedMessage(reason string) string {
	if reason == sandboxrt.ReasonOutOfMemory && s.cfg.MemoryMiB > 0 {
		return fmt.Sprintf("the sandbox stopped: it ran out of memory (limit %d MiB, which includes files written to its disk)", s.cfg.MemoryMiB)
	}
	if reason == sandboxrt.ReasonTooManyProcesses {
		return "the sandbox stopped: it started too many processes (about 1,000 at once is the limit)"
	}
	return "the sandbox stopped: " + reason
}

func (s *Server) destroy(sb *sandbox, reason string) {
	if s.cfg.Store != nil && !sb.CreatedAt.IsZero() {
		if err := s.cfg.Store.EndSandbox(sb.ID, reason, time.Now()); err != nil {
			log.Printf("sandboxd: record usage %s: %v", sb.ID, err)
		}
	}
	sb.envd.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sb.inst.Stop(ctx); err != nil {
		log.Printf("sandboxd: stop %s (%s): %v", sb.ID, reason, err)
		return
	}
	log.Printf("sandboxd: stopped %s (%s)", sb.ID, reason)
}

// newID returns a short, DNS-safe sandbox ID (lowercase base32, 60 bits).
func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:12]
}

func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
