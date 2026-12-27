package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sandbox/internal/envd"
	"sandbox/internal/sandboxrt"
)

const apiKey = "test-key"

// fakeRuntime runs a real envd per sandbox on a local TCP port, so the
// control plane is tested end to end without gVisor.
type fakeRuntime struct {
	t         *testing.T
	mu        sync.Mutex
	stopped   []string
	instances map[string]*fakeInstance
}

func (f *fakeRuntime) instance(id string) *fakeInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.instances[id]
}

type fakeInstance struct {
	rt     *fakeRuntime
	id     string
	srv    *httptest.Server
	exited atomic.Bool // set by tests: the sandbox "ran out of memory"
}

func (i *fakeInstance) Exited(context.Context) (bool, string) {
	if i.exited.Load() {
		return true, sandboxrt.ReasonOutOfMemory
	}
	return false, ""
}

func (f *fakeRuntime) Name() string                  { return "fake" }
func (f *fakeRuntime) Templates() ([]string, error)  { return []string{"base"}, nil }
func (f *fakeRuntime) Cleanup(context.Context) error { return nil }

func (f *fakeRuntime) stoppedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopped...)
}

func (f *fakeRuntime) Create(ctx context.Context, spec sandboxrt.Spec) (sandboxrt.Instance, error) {
	if spec.Template != "base" {
		return nil, fmt.Errorf("%w: %q", sandboxrt.ErrUnknownTemplate, spec.Template)
	}
	dir, _ := os.MkdirTemp(f.t.TempDir(), "sbx")
	inst := &fakeInstance{rt: f, id: spec.ID, srv: httptest.NewServer(envd.New(dir))}
	f.mu.Lock()
	if f.instances == nil {
		f.instances = map[string]*fakeInstance{}
	}
	f.instances[spec.ID] = inst
	f.mu.Unlock()
	return inst, nil
}

func (i *fakeInstance) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", i.srv.Listener.Addr().String())
}

func (i *fakeInstance) Stop(context.Context) error {
	i.srv.Close()
	i.rt.mu.Lock()
	i.rt.stopped = append(i.rt.stopped, i.id)
	i.rt.mu.Unlock()
	return nil
}

func newTestAPI(t *testing.T, mutate func(*Config)) (*httptest.Server, *fakeRuntime) {
	t.Helper()
	cfg := Config{
		APIKeys: []string{apiKey}, Domain: "sbx.test", DefaultTemplate: "base",
		DefaultTimeout: time.Minute, MaxTimeout: time.Hour, MaxSandboxes: 2,
		ReapInterval: 20 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	rt := &fakeRuntime{t: t}
	s := New(cfg, rt)
	ts := httptest.NewServer(s)
	t.Cleanup(func() { ts.Close(); s.Close() })
	return ts, rt
}

func request(t *testing.T, ts *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-API-Key", apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func create(t *testing.T, ts *httptest.Server, body string) sandboxView {
	t.Helper()
	resp := request(t, ts, "POST", "/sandboxes", body)
	if resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("create: %s %s", resp.Status, msg)
	}
	var v sandboxView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	return v
}

func TestRequiresAPIKey(t *testing.T) {
	ts, _ := newTestAPI(t, nil)
	resp, _ := http.Post(ts.URL+"/sandboxes", "application/json", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("got %d, want 401", resp.StatusCode)
	}
}

func TestLifecycleAndProxy(t *testing.T) {
	ts, rt := newTestAPI(t, nil)
	sb := create(t, ts, `{"metadata":{"user":"alice"},"env_vars":{"GREETING":"hello"}}`)
	if sb.Template != "base" || sb.Metadata["user"] != "alice" || len(sb.ID) != 12 {
		t.Errorf("created = %+v", sb)
	}

	// SDK traffic reaches envd with the per-sandbox token added server-side.
	resp := request(t, ts, "POST", "/sandboxes/"+sb.ID+"/envd/process/run", `{"cmd":"echo $GREETING"}`)
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"data":"hello\n"`) {
		t.Errorf("process output = %s", body)
	}

	var list []sandboxView
	_ = json.NewDecoder(request(t, ts, "GET", "/sandboxes", "").Body).Decode(&list)
	if len(list) != 1 || list[0].ID != sb.ID {
		t.Errorf("list = %+v", list)
	}

	if got := request(t, ts, "DELETE", "/sandboxes/"+sb.ID, "").StatusCode; got != http.StatusNoContent {
		t.Errorf("delete: %d", got)
	}
	if got := request(t, ts, "GET", "/sandboxes/"+sb.ID, "").StatusCode; got != http.StatusNotFound {
		t.Errorf("get after delete: %d", got)
	}
	if ids := rt.stoppedIDs(); len(ids) != 1 || ids[0] != sb.ID {
		t.Errorf("stopped = %v", ids)
	}
}

func TestLimitsAndValidation(t *testing.T) {
	ts, _ := newTestAPI(t, nil)
	create(t, ts, "")
	create(t, ts, "")
	if got := request(t, ts, "POST", "/sandboxes", "").StatusCode; got != http.StatusTooManyRequests {
		t.Errorf("third sandbox: got %d, want 429", got)
	}
	ts2, _ := newTestAPI(t, nil)
	if got := request(t, ts2, "POST", "/sandboxes", `{"template":"nope"}`).StatusCode; got != http.StatusBadRequest {
		t.Errorf("unknown template: got %d, want 400", got)
	}
	if got := request(t, ts2, "POST", "/sandboxes", `{"timeout":999999}`).StatusCode; got != http.StatusBadRequest {
		t.Errorf("timeout over max: got %d, want 400", got)
	}
}

// A sandbox that dies on its own (e.g. killed at its memory limit) is
// removed and reported clearly, both on the next request and by the reaper.
func TestExitedSandboxIsRemoved(t *testing.T) {
	ts, rt := newTestAPI(t, func(c *Config) { c.MemoryMiB = 1024 })
	die := func(id string) {
		inst := rt.instance(id)
		inst.srv.Close() // envd is gone
		inst.exited.Store(true)
	}

	sb := create(t, ts, "")
	die(sb.ID)
	resp := request(t, ts, "POST", "/sandboxes/"+sb.ID+"/envd/process/run", `{"cmd":"true"}`)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusGone || !strings.Contains(string(body), "ran out of memory (limit 1024 MiB") {
		t.Errorf("request to a dead sandbox: %d %s", resp.StatusCode, body)
	}
	if got := request(t, ts, "GET", "/sandboxes/"+sb.ID, "").StatusCode; got != http.StatusNotFound {
		t.Errorf("dead sandbox still listed: %d", got)
	}

	// Without any request, the reaper notices too and frees the slot.
	sb2 := create(t, ts, "")
	die(sb2.ID)
	deadline := time.Now().Add(3 * time.Second)
	for request(t, ts, "GET", "/sandboxes/"+sb2.ID, "").StatusCode != http.StatusNotFound {
		if time.Now().After(deadline) {
			t.Fatal("reaper did not remove the dead sandbox")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ids := rt.stoppedIDs(); len(ids) != 2 {
		t.Errorf("stopped = %v, want both", ids)
	}
	create(t, ts, "")
	create(t, ts, "") // both slots are free again (MaxSandboxes is 2)
}

func TestTimeoutReaps(t *testing.T) {
	ts, rt := newTestAPI(t, func(c *Config) { c.DefaultTimeout = 100 * time.Millisecond })
	sb := create(t, ts, "")
	deadline := time.Now().Add(3 * time.Second)
	for len(rt.stoppedIDs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ids := rt.stoppedIDs(); len(ids) != 1 || ids[0] != sb.ID {
		t.Fatalf("expired sandbox not reaped: stopped = %v", ids)
	}

	sb2 := create(t, ts, "")
	resp := request(t, ts, "POST", "/sandboxes/"+sb2.ID+"/timeout", `{"timeout":60}`)
	var v sandboxView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	if time.Until(v.ExpiresAt) < 50*time.Second {
		t.Errorf("timeout not extended: expires_at = %s", v.ExpiresAt)
	}
}

func TestPreviewAndTLSAsk(t *testing.T) {
	ts, _ := newTestAPI(t, nil)
	sb := create(t, ts, "")

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "preview "+r.URL.Path)
	}))
	defer app.Close()
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())

	req, _ := http.NewRequest("GET", ts.URL+"/some/page", nil)
	req.Host = port + "-" + sb.ID + ".sbx.test"
	resp, err := http.DefaultClient.Do(req) // no API key: preview URLs are public
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "preview /some/page" {
		t.Errorf("preview = %d %q", resp.StatusCode, body)
	}

	for host, want := range map[string]int{
		"sbx.test":                    http.StatusOK,
		"8000-" + sb.ID + ".sbx.test": http.StatusOK,
		"8000-unknown.sbx.test":       http.StatusNotFound,
		"evil.example.com":            http.StatusNotFound,
	} {
		resp, _ := http.Get(ts.URL + "/internal/tls-ask?domain=" + host)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("tls-ask %s: got %d, want %d", host, resp.StatusCode, want)
		}
	}
}
