package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"sandbox/internal/store"
	"sandbox/internal/wallet"
)

func newWebTestAPI(t *testing.T) *httptest.Server {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ts, _ := newTestAPI(t, func(c *Config) {
		c.Store = db
		c.SignupCode = "invite-123"
		c.MaxSandboxes = 10
	})
	return ts
}

// browser is a cookie-carrying client that behaves like the web app.
type browser struct {
	t    *testing.T
	ts   *httptest.Server
	c    *http.Client
	csrf bool
	host string // Host passed by the dashboard's reverse proxy, if set
}

func newBrowser(t *testing.T, ts *httptest.Server) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, ts: ts, c: &http.Client{Jar: jar}, csrf: true}
}

func (b *browser) do(method, path, body string) (*http.Response, string) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.ts.URL+path, strings.NewReader(body))
	if b.host != "" {
		req.Host = b.host
	}
	req.Header.Set("Content-Type", "application/json")
	if b.csrf {
		req.Header.Set(csrfHeader, csrfValue)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(data)
}

func (b *browser) signup(email string) {
	b.t.Helper()
	resp, body := b.do("POST", "/auth/signup", `{"email":"`+email+`","password":"secret-pass","invite_code":"invite-123"}`)
	if resp.StatusCode != http.StatusCreated {
		b.t.Fatalf("signup %s: %d %s", email, resp.StatusCode, body)
	}
}

func TestSignupLoginAndCSRF(t *testing.T) {
	ts := newWebTestAPI(t)
	b := newBrowser(t, ts)

	if resp, _ := b.do("POST", "/auth/signup", `{"email":"a@x.io","password":"secret-pass","invite_code":"wrong"}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong invite code: %d", resp.StatusCode)
	}
	b.signup("a@x.io")
	if resp, body := b.do("GET", "/auth/me", ""); resp.StatusCode != 200 || !strings.Contains(body, "a@x.io") {
		t.Errorf("me: %d %s", resp.StatusCode, body)
	}

	// Cookie auth works for reads; writes need the CSRF header.
	if resp, _ := b.do("GET", "/sandboxes", ""); resp.StatusCode != 200 {
		t.Errorf("list with cookie: %d", resp.StatusCode)
	}
	b.csrf = false
	if resp, _ := b.do("POST", "/sandboxes", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("create without CSRF header: %d, want 403", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/auth/login", `{"email":"a@x.io","password":"secret-pass"}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("login without CSRF header: %d, want 403", resp.StatusCode)
	}
	b.csrf = true

	b.do("POST", "/auth/logout", "")
	if resp, _ := b.do("GET", "/sandboxes", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("after logout: %d, want 401", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/auth/login", `{"email":"a@x.io","password":"nope-nope"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad password: %d", resp.StatusCode)
	}
	if resp, _ := b.do("POST", "/auth/login", `{"email":"A@x.io","password":"secret-pass"}`); resp.StatusCode != http.StatusOK {
		t.Errorf("login: %d", resp.StatusCode)
	}
}

func TestLoginRateLimit(t *testing.T) {
	ts := newWebTestAPI(t)
	b := newBrowser(t, ts)
	var last int
	for i := 0; i < 12; i++ {
		resp, _ := b.do("POST", "/auth/login", `{"email":"x@x.io","password":"wrong-pass"}`)
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("12th failed login: %d, want 429", last)
	}
}

func TestSandboxesAreOwnedPerUser(t *testing.T) {
	ts := newWebTestAPI(t)
	alice, bob := newBrowser(t, ts), newBrowser(t, ts)
	alice.signup("alice@x.io")
	bob.signup("bob@x.io")

	resp, body := alice.do("POST", "/sandboxes", "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice create: %d %s", resp.StatusCode, body)
	}
	var sb sandboxView
	_ = json.Unmarshal([]byte(body), &sb)

	if resp, _ := bob.do("GET", "/sandboxes/"+sb.ID, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bob sees alice's sandbox: %d", resp.StatusCode)
	}
	if resp, _ := bob.do("POST", "/sandboxes/"+sb.ID+"/envd/process/run", `{"cmd":"id"}`); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bob runs commands in alice's sandbox: %d", resp.StatusCode)
	}
	if resp, _ := bob.do("DELETE", "/sandboxes/"+sb.ID, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bob kills alice's sandbox: %d", resp.StatusCode)
	}
	if _, body := bob.do("GET", "/sandboxes", ""); body != "[]\n" {
		t.Errorf("bob's list = %s", body)
	}
	// The admin (env) key sees everything.
	if resp := request(t, ts, "GET", "/sandboxes/"+sb.ID, ""); resp.StatusCode != 200 {
		t.Errorf("admin get: %d", resp.StatusCode)
	}

	// Alice's browser session drives envd (playground) and usage is recorded.
	if _, body := alice.do("POST", "/sandboxes/"+sb.ID+"/envd/process/run", `{"cmd":"echo hi"}`); !strings.Contains(body, `"data":"hi\n"`) {
		t.Errorf("playground command: %s", body)
	}
	alice.do("DELETE", "/sandboxes/"+sb.ID, "")
	_, body = alice.do("GET", "/usage", "")
	var u store.Usage
	_ = json.Unmarshal([]byte(body), &u)
	if u.Sandboxes != 1 || len(u.Recent) != 1 || u.Recent[0].EndReason != "killed" {
		t.Errorf("usage = %s", body)
	}
}

func TestUserAPIKeys(t *testing.T) {
	ts := newWebTestAPI(t)
	alice, bob := newBrowser(t, ts), newBrowser(t, ts)
	alice.signup("alice@x.io")
	bob.signup("bob@x.io")

	resp, body := alice.do("POST", "/api-keys", `{"name":"agent"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create key: %d %s", resp.StatusCode, body)
	}
	var created struct {
		Key    string       `json:"key"`
		APIKey store.APIKey `json:"api_key"`
	}
	_ = json.Unmarshal([]byte(body), &created)
	keyPath := "/api-keys/" + strconv.FormatInt(created.APIKey.ID, 10)

	// The SDK path: the user's key creates a sandbox owned by that user.
	req, _ := http.NewRequest("POST", ts.URL+"/sandboxes", nil)
	req.Header.Set("X-API-Key", created.Key)
	r2, err := http.DefaultClient.Do(req)
	if err != nil || r2.StatusCode != http.StatusCreated {
		t.Fatalf("create with user key: %v %v", err, r2.Status)
	}
	r2.Body.Close()
	if _, body := alice.do("GET", "/sandboxes", ""); !strings.Contains(body, "sandbox_id") {
		t.Errorf("sandbox created with alice's key is not hers: %s", body)
	}

	if resp, _ := bob.do("DELETE", keyPath, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bob deleted alice's key: %d", resp.StatusCode)
	}
	if resp, _ := alice.do("DELETE", keyPath, ""); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete key: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("GET", ts.URL+"/sandboxes", nil)
	req.Header.Set("X-API-Key", created.Key)
	r3, _ := http.DefaultClient.Do(req)
	r3.Body.Close()
	if r3.StatusCode != http.StatusUnauthorized {
		t.Errorf("deleted key still works: %d", r3.StatusCode)
	}
}

// walletLogin runs the MetaMask flow: get the server's message, sign it with
// key, and post the signature. It returns the verify response.
func (b *browser) walletLogin(key *secp256k1.PrivateKey, address, invite string) (*http.Response, string) {
	b.t.Helper()
	resp, body := b.do("POST", "/auth/wallet/nonce", `{"address":"`+address+`"}`)
	if resp.StatusCode != http.StatusOK {
		b.t.Fatalf("nonce: %d %s", resp.StatusCode, body)
	}
	var challenge struct{ Message string }
	_ = json.Unmarshal([]byte(body), &challenge)
	sig := wallet.Sign(key, challenge.Message)
	return b.do("POST", "/auth/wallet/verify", `{"address":"`+address+`","signature":"`+sig+`","invite_code":"`+invite+`"}`)
}

func TestWalletSignupAndLogin(t *testing.T) {
	ts := newWebTestAPI(t)
	key, _ := secp256k1.GeneratePrivateKey()
	addr := wallet.AddressFromPublicKey(key.PubKey().SerializeUncompressed())
	b := newBrowser(t, ts)

	// The message names this host and the address, and is the server's own.
	_, body := b.do("POST", "/auth/wallet/nonce", `{"address":"`+addr+`"}`)
	if !strings.Contains(body, "wants you to sign in with your Ethereum account") ||
		!strings.Contains(body, addr) || !strings.Contains(body, "Sign in to Qipher.") {
		t.Errorf("challenge = %s", body)
	}

	// A new wallet is a signup: the invite code is required.
	if resp, body := b.walletLogin(key, addr, ""); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, `"needs_invite":true`) {
		t.Errorf("new wallet without invite: %d %s", resp.StatusCode, body)
	}
	resp, body := b.walletLogin(key, addr, "invite-123")
	if resp.StatusCode != http.StatusCreated || !strings.Contains(body, `"wallet_address":"`+addr+`"`) {
		t.Fatalf("wallet signup: %d %s", resp.StatusCode, body)
	}
	if _, body := b.do("GET", "/auth/me", ""); !strings.Contains(body, addr) {
		t.Errorf("me after wallet signup = %s", body)
	}
	if resp, _ := b.do("POST", "/api-keys", `{"name":"wallet-key"}`); resp.StatusCode != http.StatusCreated {
		t.Errorf("wallet user creating an API key: %d", resp.StatusCode)
	}

	// Returning wallet: no invite code needed.
	b2 := newBrowser(t, ts)
	if resp, body := b2.walletLogin(key, addr, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("wallet login: %d %s", resp.StatusCode, body)
	}
}

func TestWalletChallengesStayOnTheirDashboard(t *testing.T) {
	ts := newWebTestAPI(t)
	key, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := wallet.AddressFromPublicKey(key.PubKey().SerializeUncompressed())
	app, alias := newBrowser(t, ts), newBrowser(t, ts)
	app.host, alias.host = "app.qipher.xyz", "python-two-xi.vercel.app"

	_, body := app.do("POST", "/auth/wallet/nonce", `{"address":"`+addr+`"}`)
	var challenge struct{ Message string }
	if err := json.Unmarshal([]byte(body), &challenge); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(challenge.Message, app.host+" wants you to sign in") ||
		!strings.Contains(challenge.Message, "\nURI: https://"+app.host+"\n") {
		t.Fatalf("unexpected wallet domain in %q", challenge.Message)
	}
	verify := `{"address":"` + addr + `","signature":"` + wallet.Sign(key, challenge.Message) + `","invite_code":"invite-123"}`
	if resp, _ := alias.do("POST", "/auth/wallet/verify", verify); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("different dashboard accepted the challenge, status %d", resp.StatusCode)
	}
	// Starting a sign-in on another domain must not overwrite the first challenge.
	if resp, _ := alias.do("POST", "/auth/wallet/nonce", `{"address":"`+addr+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("alias challenge failed, status %d", resp.StatusCode)
	}
	if resp, body := app.do("POST", "/auth/wallet/verify", verify); resp.StatusCode != http.StatusCreated {
		t.Fatalf("original dashboard lost its challenge: %d %s", resp.StatusCode, body)
	}
}

func TestWalletRejectsForgeriesAndReplays(t *testing.T) {
	ts := newWebTestAPI(t)
	owner, _ := secp256k1.GeneratePrivateKey()
	attacker, _ := secp256k1.GeneratePrivateKey()
	addr := wallet.AddressFromPublicKey(owner.PubKey().SerializeUncompressed())
	b := newBrowser(t, ts)

	// Signed by a different key than the claimed address.
	if resp, _ := b.walletLogin(attacker, addr, "invite-123"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("forged signature: %d, want 401", resp.StatusCode)
	}

	// A signature can be used once.
	_, body := b.do("POST", "/auth/wallet/nonce", `{"address":"`+addr+`"}`)
	var challenge struct{ Message string }
	_ = json.Unmarshal([]byte(body), &challenge)
	verify := `{"address":"` + addr + `","signature":"` + wallet.Sign(owner, challenge.Message) + `","invite_code":"invite-123"}`
	if resp, body := b.do("POST", "/auth/wallet/verify", verify); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first use: %d %s", resp.StatusCode, body)
	}
	if resp, _ := newBrowser(t, ts).do("POST", "/auth/wallet/verify", verify); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("replayed signature: %d, want 400", resp.StatusCode)
	}

	// Malformed input and missing CSRF header.
	if resp, _ := b.do("POST", "/auth/wallet/nonce", `{"address":"0x123"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad address: %d", resp.StatusCode)
	}
	b.csrf = false
	if resp, _ := b.do("POST", "/auth/wallet/nonce", `{"address":"`+addr+`"}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("nonce without CSRF header: %d", resp.StatusCode)
	}
}

func TestWebAppServed(t *testing.T) {
	ts := newWebTestAPI(t)
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "<title>Qipher</title>") || !strings.Contains(string(body), "/static/app.js") ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Errorf("index: %d csp=%q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}
	for path, mime := range map[string]string{"/static/qipher.png": "image/png", "/static/favicon.svg": "image/svg+xml"} {
		asset, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		asset.Body.Close()
		if asset.StatusCode != http.StatusOK || !strings.HasPrefix(asset.Header.Get("Content-Type"), mime) {
			t.Errorf("%s: %d %s", path, asset.StatusCode, asset.Header.Get("Content-Type"))
		}
	}
	resp, _ = http.Get(ts.URL + "/static/app.js")
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") {
		t.Errorf("app.js: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp, _ = http.Get(ts.URL + "/api/config")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"signup_requires_code":true`) || strings.Contains(string(body), "invite-123") {
		t.Errorf("config leaks or lacks fields: %s", body)
	}
}
