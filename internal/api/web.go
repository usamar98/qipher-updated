package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sandbox/internal/store"
	"sandbox/internal/wallet"
	"sandbox/internal/webui"
)

const (
	sessionCookie = "sbx_session"
	// csrfHeader must accompany cookie-authenticated requests that change
	// state. Cross-origin pages (including preview subdomains, which are
	// same-site) cannot send it without a CORS preflight, which we never allow.
	csrfHeader = "X-Requested-With"
	csrfValue  = "sandbox-web"
)

// routeWebApp registers the dashboard, playground and account endpoints.
func (s *Server) routeWebApp() {
	s.mux.Handle("GET /{$}", webui.Index())
	s.mux.Handle("GET /static/", webui.Static())
	// The sign-in form lives on "/"; send common bookmarks there.
	for _, path := range []string{"/login", "/signup", "/register", "/signin"} {
		s.mux.Handle("GET "+path, http.RedirectHandler("/", http.StatusFound))
	}
	s.mux.HandleFunc("GET /api/config", s.handleConfig)
	s.mux.HandleFunc("POST /auth/signup", s.handleSignup)
	s.mux.HandleFunc("POST /auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /auth/logout", s.handleLogout)
	s.mux.HandleFunc("POST /auth/wallet/nonce", s.handleWalletNonce)
	s.mux.HandleFunc("POST /auth/wallet/verify", s.handleWalletVerify)
	s.mux.HandleFunc("GET /auth/me", s.handleMe)
	s.mux.Handle("GET /api-keys", s.auth(s.userOnly(s.handleListKeys)))
	s.mux.Handle("POST /api-keys", s.auth(s.userOnly(s.handleCreateKey)))
	s.mux.Handle("DELETE /api-keys/{id}", s.auth(s.userOnly(s.handleDeleteKey)))
	s.mux.Handle("GET /usage", s.auth(s.handleUsage))
}

// userOnly rejects the configured admin keys, which have no user account.
func (s *Server) userOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if callerOf(r).admin {
			writeError(w, http.StatusForbidden, "admin keys have no account; log in as a user")
			return
		}
		next(w, r)
	}
}

func (s *Server) sessionUser(r *http.Request) (store.User, bool) {
	if s.cfg.Store == nil {
		return store.User{}, false
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return store.User{}, false
	}
	u, err := s.cfg.Store.SessionUser(c.Value)
	return u, err == nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string, maxAge time.Duration) {
	// No Domain attribute: the cookie stays on the API host and is never
	// sent to preview subdomains, which run untrusted code.
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	templates, _ := s.rt.Templates()
	writeJSON(w, http.StatusOK, map[string]any{
		"signup_requires_code": s.cfg.SignupCode != "",
		"preview_domain":       s.cfg.Domain,
		"templates":            templates,
		"default_template":     s.cfg.DefaultTemplate,
		"max_sandboxes":        s.cfg.MaxSandboxes,
		"default_timeout":      int(s.cfg.DefaultTimeout.Seconds()),
		"max_timeout":          int(s.cfg.MaxTimeout.Seconds()),
		"runtime":              s.rt.Name(),
	})
}

type credentials struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	InviteCode string `json:"invite_code"`
}

// beginAuthRequest applies the CSRF and rate-limit checks shared by signup
// and login, and decodes the body.
func (s *Server) beginAuthRequest(w http.ResponseWriter, r *http.Request) (credentials, bool) {
	var c credentials
	if r.Header.Get(csrfHeader) != csrfValue {
		writeError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
		return c, false
	}
	if !s.logins.allow(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; wait a minute")
		return c, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&c); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return c, false
	}
	return c, true
}

func (s *Server) startSession(w http.ResponseWriter, u store.User, status int) {
	token, err := s.cfg.Store.CreateSession(u.ID, s.cfg.SessionTTL)
	if err != nil {
		log.Printf("sandboxd: create session: %v", err)
		writeError(w, http.StatusInternalServerError, "could not log in")
		return
	}
	s.setSessionCookie(w, token, s.cfg.SessionTTL)
	writeJSON(w, status, u)
}

func (s *Server) handleSignup(w http.ResponseWriter, r *http.Request) {
	c, ok := s.beginAuthRequest(w, r)
	if !ok {
		return
	}
	if s.cfg.SignupCode != "" && subtle.ConstantTimeCompare([]byte(c.InviteCode), []byte(s.cfg.SignupCode)) != 1 {
		writeError(w, http.StatusForbidden, "invalid invite code")
		return
	}
	u, err := s.cfg.Store.CreateUser(c.Email, c.Password)
	switch {
	case errors.Is(err, store.ErrEmailTaken):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("sandboxd: new user %d", u.ID)
	s.startSession(w, u, http.StatusCreated)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	c, ok := s.beginAuthRequest(w, r)
	if !ok {
		return
	}
	u, err := s.cfg.Store.Authenticate(c.Email, c.Password)
	if errors.Is(err, store.ErrBadLogin) {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		log.Printf("sandboxd: login: %v", err)
		writeError(w, http.StatusInternalServerError, "could not log in")
		return
	}
	s.startSession(w, u, http.StatusOK)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(csrfHeader) != csrfValue {
		writeError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.cfg.Store.DeleteSession(c.Value)
	}
	s.setSessionCookie(w, "", -time.Second)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := s.sessionUser(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "not logged in")
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.cfg.Store.ListAPIKeys(callerOf(r).userID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, keys)
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	k, secret, err := s.cfg.Store.CreateAPIKey(callerOf(r).userID, req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"key": secret, "api_key": k})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid key id")
		return
	}
	err = s.cfg.Store.DeleteAPIKey(callerOf(r).userID, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	u, err := s.cfg.Store.Usage(callerOf(r).userID, time.Now().AddDate(0, 0, -30))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// walletChallengeTTL is how long a sign-in message may wait for a signature.
const walletChallengeTTL = 5 * time.Minute

// walletChallenges holds the sign-in message for each host and address. The
// server keeps the message, so the client can neither choose its text nor
// replay an old one: verify only accepts a signature over what is stored here,
// and each message can be used once.
type walletChallenges struct {
	mu      sync.Mutex
	pending map[walletChallengeKey]walletChallenge
}

type walletChallengeKey struct {
	host    string
	address string // lowercase
}

type walletChallenge struct {
	message string
	expires time.Time
}

func newWalletChallenges() *walletChallenges {
	return &walletChallenges{pending: make(map[walletChallengeKey]walletChallenge)}
}

func (c *walletChallenges) put(key walletChallengeKey, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.pending) > 10000 { // bound memory under a flood of addresses
		for a, ch := range c.pending {
			if now.After(ch.expires) {
				delete(c.pending, a)
			}
		}
	}
	c.pending[key] = walletChallenge{message: message, expires: now.Add(walletChallengeTTL)}
}

// take consumes only a challenge issued for the same dashboard and wallet.
func (c *walletChallenges) take(key walletChallengeKey) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.pending[key]
	delete(c.pending, key)
	return ch.message, ok && time.Now().Before(ch.expires)
}

// checkBrowserRequest applies the CSRF and rate-limit checks shared by every
// unauthenticated sign-in endpoint.
func (s *Server) checkBrowserRequest(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(csrfHeader) != csrfValue {
		writeError(w, http.StatusForbidden, "missing "+csrfHeader+" header")
		return false
	}
	if !s.logins.allow(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; wait a minute")
		return false
	}
	return true
}

func (s *Server) handleWalletNonce(w http.ResponseWriter, r *http.Request) {
	if !s.checkBrowserRequest(w, r) {
		return
	}
	var req struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || !wallet.ValidAddress(req.Address) {
		writeError(w, http.StatusBadRequest, "a wallet address is required")
		return
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	// The domain is the host the browser is on, so a signature gathered for
	// another site is worthless here, and wallets can warn on a mismatch.
	message := wallet.Message(r.Host, req.Address, hex.EncodeToString(nonce), time.Now())
	s.challenges.put(walletChallengeKey{host: r.Host, address: strings.ToLower(req.Address)}, message)
	writeJSON(w, http.StatusOK, map[string]string{"message": message})
}

func (s *Server) handleWalletVerify(w http.ResponseWriter, r *http.Request) {
	if !s.checkBrowserRequest(w, r) {
		return
	}
	var req struct {
		Address    string `json:"address"`
		Signature  string `json:"signature"`
		InviteCode string `json:"invite_code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || !wallet.ValidAddress(req.Address) {
		writeError(w, http.StatusBadRequest, "a wallet address and signature are required")
		return
	}
	address := strings.ToLower(req.Address)
	message, ok := s.challenges.take(walletChallengeKey{host: r.Host, address: address})
	if !ok {
		writeError(w, http.StatusBadRequest, "that sign-in attempt timed out; start again")
		return
	}
	signer, err := wallet.Recover(message, req.Signature)
	if err != nil || signer != address {
		writeError(w, http.StatusUnauthorized, "that signature could not be verified")
		return
	}

	u, err := s.cfg.Store.WalletUser(address)
	switch {
	case err == nil:
		s.startSession(w, u, http.StatusOK)
		return
	case !errors.Is(err, store.ErrNotFound):
		log.Printf("sandboxd: wallet lookup: %v", err)
		writeError(w, http.StatusInternalServerError, "could not sign in")
		return
	}
	// A wallet we have not seen: this is a signup, so the invite rule applies.
	if s.cfg.SignupCode != "" && subtle.ConstantTimeCompare([]byte(req.InviteCode), []byte(s.cfg.SignupCode)) != 1 {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":        "this wallet has no account yet; enter your invite code to sign up",
			"needs_invite": true,
		})
		return
	}
	u, err = s.cfg.Store.CreateWalletUser(address)
	if err != nil {
		log.Printf("sandboxd: create wallet user: %v", err)
		writeError(w, http.StatusInternalServerError, "could not create the account")
		return
	}
	log.Printf("sandboxd: new wallet user %d", u.ID)
	s.startSession(w, u, http.StatusCreated)
}

// clientIP returns the caller's address, trusting X-Forwarded-For only when
// the request comes from a local reverse proxy (Caddy).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			return strings.TrimSpace(strings.Split(fwd, ",")[0])
		}
	}
	return host
}

// rateLimiter allows at most limit events per key within window.
type rateLimiter struct {
	limit  int
	window time.Duration

	mu     sync.Mutex
	events map[string][]time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, events: map[string][]time.Time{}}
}

func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-l.window)
	recent := l.events[key][:0]
	for _, t := range l.events[key] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.limit {
		l.events[key] = recent
		return false
	}
	l.events[key] = append(recent, now)
	if len(l.events) > 10000 { // bound memory under a flood of distinct IPs
		for k, ts := range l.events {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(l.events, k)
			}
		}
	}
	return true
}
