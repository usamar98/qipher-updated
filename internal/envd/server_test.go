package envd

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testToken = "test-token"

// newTestServer starts an initialized envd with its workdir in a temp dir.
func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	ts := httptest.NewServer(New(dir))
	t.Cleanup(ts.Close)
	resp := do(t, ts, "POST", "/init", `{"access_token":"`+testToken+`","env":{"GREETING":"hi"}}`, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("init: %s", resp.Status)
	}
	return ts, dir
}

func do(t *testing.T, ts *httptest.Server, method, path, body string, auth bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth {
		req.Header.Set(TokenHeader, testToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func events(t *testing.T, resp *http.Response) []event {
	t.Helper()
	var evs []event
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var ev event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad event %q: %v", sc.Text(), err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func collect(evs []event, typ string) string {
	var b strings.Builder
	for _, ev := range evs {
		if ev.Type == typ {
			b.WriteString(ev.Data)
		}
	}
	return b.String()
}

func last(evs []event, typ string) event {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == typ {
			return evs[i]
		}
	}
	return event{}
}

func TestAuth(t *testing.T) {
	ts := httptest.NewServer(New(t.TempDir()))
	defer ts.Close()

	if got := do(t, ts, "POST", "/process/run", `{"cmd":"true"}`, true).StatusCode; got != http.StatusServiceUnavailable {
		t.Errorf("before init: got %d, want 503", got)
	}
	do(t, ts, "POST", "/init", `{"access_token":"`+testToken+`"}`, false)
	if got := do(t, ts, "POST", "/process/run", `{"cmd":"true"}`, false).StatusCode; got != http.StatusUnauthorized {
		t.Errorf("no token: got %d, want 401", got)
	}
	if got := do(t, ts, "POST", "/init", `{"access_token":"other"}`, false).StatusCode; got != http.StatusConflict {
		t.Errorf("re-init with another token: got %d, want 409", got)
	}
}

func TestProcessRun(t *testing.T) {
	ts, dir := newTestServer(t)

	evs := events(t, do(t, ts, "POST", "/process/run",
		`{"cmd":"echo $GREETING $EXTRA; pwd; echo oops >&2; exit 3","env":{"EXTRA":"there"}}`, true))
	if got := collect(evs, "stdout"); got != "hi there\n"+dir+"\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := collect(evs, "stderr"); got != "oops\n" {
		t.Errorf("stderr = %q", got)
	}
	if exit := last(evs, "exit"); exit.ExitCode == nil || *exit.ExitCode != 3 {
		t.Errorf("exit = %+v, want code 3", exit)
	}
}

func TestProcessTimeout(t *testing.T) {
	ts, _ := newTestServer(t)
	evs := events(t, do(t, ts, "POST", "/process/run", `{"cmd":"sleep 30","timeout_ms":200}`, true))
	if exit := last(evs, "exit"); exit.Error != "timeout" {
		t.Errorf("exit = %+v, want timeout", exit)
	}
}

func TestFiles(t *testing.T) {
	ts, dir := newTestServer(t)

	if resp := do(t, ts, "PUT", "/files?path=sub/a.txt", "hello", true); resp.StatusCode != http.StatusOK {
		t.Fatalf("write: %s", resp.Status)
	}
	resp := do(t, ts, "GET", "/files?path="+dir+"/sub/a.txt", "", true)
	if body, _ := io.ReadAll(resp.Body); string(body) != "hello" {
		t.Errorf("read = %q", body)
	}

	var list []fileInfo
	_ = json.NewDecoder(do(t, ts, "GET", "/files/list?path=sub", "", true).Body).Decode(&list)
	if len(list) != 1 || list[0].Name != "a.txt" || list[0].Type != "file" || list[0].Size != 5 {
		t.Errorf("list = %+v", list)
	}

	if got := do(t, ts, "DELETE", "/files?path=sub", "", true).StatusCode; got != http.StatusNoContent {
		t.Errorf("delete: got %d", got)
	}
	if got := do(t, ts, "GET", "/files?path=sub/a.txt", "", true).StatusCode; got != http.StatusNotFound {
		t.Errorf("read after delete: got %d, want 404", got)
	}
}

func TestCodeRun(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	ts, _ := newTestServer(t)
	run := func(code string) []event {
		body, _ := json.Marshal(codeRequest{Code: code})
		return events(t, do(t, ts, "POST", "/code/run", string(body), true))
	}

	evs := run("x = 40\nprint('side effect')\nx + 2")
	if got := collect(evs, "stdout"); got != "side effect\n" {
		t.Errorf("stdout = %q", got)
	}
	if res := last(evs, "result"); res.Text != "42" {
		t.Errorf("result = %+v, want 42", res)
	}

	if res := last(run("x * 2"), "result"); res.Text != "80" {
		t.Errorf("state not kept between runs: result = %+v", res)
	}

	evs = run("1 / 0")
	if e := last(evs, "error"); e.Name != "ZeroDivisionError" || !strings.Contains(e.Traceback, "ZeroDivisionError") {
		t.Errorf("error = %+v", e)
	}
	if evs[len(evs)-1].Type != "end" {
		t.Errorf("last event = %+v, want end", evs[len(evs)-1])
	}

	body, _ := json.Marshal(codeRequest{Code: "import time\ntime.sleep(30)", TimeoutMS: 300})
	evs = events(t, do(t, ts, "POST", "/code/run", string(body), true))
	if e := last(evs, "error"); e.Name != "TimeoutError" {
		t.Errorf("timeout error = %+v", e)
	}
	if res := last(run("x"), "result"); res.Text != "40" {
		t.Errorf("state lost after interrupt: result = %+v", res)
	}
}

func TestPortProxy(t *testing.T) {
	ts, _ := newTestServer(t)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(TokenHeader) != "" {
			t.Error("access token leaked to the user app")
		}
		io.WriteString(w, "app saw "+r.URL.RequestURI())
	}))
	defer app.Close()
	port := app.Listener.Addr().String()[strings.LastIndex(app.Listener.Addr().String(), ":")+1:]

	resp := do(t, ts, "GET", "/port/"+port+"/hello/world?q=1", "", true)
	if body, _ := io.ReadAll(resp.Body); string(body) != "app saw /hello/world?q=1" {
		t.Errorf("proxied body = %q", body)
	}
	free, _ := strconv.Atoi(port)
	app.Close()
	if got := do(t, ts, "GET", "/port/"+strconv.Itoa(free)+"/", "", true).StatusCode; got != http.StatusBadGateway {
		t.Errorf("closed port: got %d, want 502", got)
	}
}

// The warm-up must not hold up executions that do not import anything, and
// its output must not leak into them.
func TestCodePrewarm(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	mods := t.TempDir()
	if err := os.WriteFile(filepath.Join(mods, "slowmod.py"),
		[]byte("import time\nprint('noisy import')\ntime.sleep(1.5)\nVALUE = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := prewarmModules
	prewarmModules = "slowmod"
	t.Cleanup(func() { prewarmModules = old })

	ts := httptest.NewServer(New(t.TempDir()))
	t.Cleanup(ts.Close)
	init := `{"access_token":"` + testToken + `","prewarm":true,"env":{"PYTHONPATH":"` + mods + `"}}`
	if resp := do(t, ts, "POST", "/init", init, false); resp.StatusCode != http.StatusOK {
		t.Fatalf("init: %s", resp.Status)
	}
	run := func(code string) ([]event, time.Duration) {
		start := time.Now()
		body, _ := json.Marshal(codeRequest{Code: code})
		return events(t, do(t, ts, "POST", "/code/run", string(body), true)), time.Since(start)
	}

	evs, took := run("1 + 1")
	if res := last(evs, "result"); res.Text != "2" || took > 700*time.Millisecond {
		t.Errorf("first run during warm-up: result %+v after %s", res, took)
	}
	evs, _ = run("import slowmod\nslowmod.VALUE")
	if res := last(evs, "result"); res.Text != "42" {
		t.Errorf("import during warm-up: result %+v", res)
	}
	if got := collect(evs, "stdout"); got != "" {
		t.Errorf("warm-up output leaked: %q", got)
	}

	do(t, ts, "POST", "/code/restart", "", true) // the new kernel warms up too
	evs, took = run("1 + 1")
	if res := last(evs, "result"); res.Text != "2" || took > 700*time.Millisecond {
		t.Errorf("first run after restart: result %+v after %s", res, took)
	}
	evs, _ = run("import sys\n'slowmod' in sys.modules")
	if res := last(evs, "result"); res.Text != "True" {
		t.Errorf("restarted kernel did not warm up: %+v", res)
	}
}
