package gvisor

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox/internal/sandboxrt"
)

// Integration test against a real runsc. Requires:
//   - runsc at $RUNSC (default: spike/.build/gvisor/pkg/runsc)
//   - the code-interpreter template (scripts/build-template.sh code-interpreter)
func newTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	root, _ := filepath.Abs("../../..")
	runsc := os.Getenv("RUNSC")
	if runsc == "" {
		runsc = filepath.Join(root, "spike/.build/gvisor/pkg/runsc")
	}
	templates := filepath.Join(root, "var/templates")
	if _, err := os.Stat(runsc); err != nil {
		t.Skipf("runsc not found at %s", runsc)
	}
	if _, err := os.Stat(filepath.Join(templates, "code-interpreter/rootfs")); err != nil {
		t.Skip("code-interpreter template not built")
	}

	tmp := t.TempDir()
	envd := filepath.Join(tmp, "envd")
	build := exec.Command("go", "build", "-o", envd, "./cmd/envd")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build envd: %v\n%s", err, out)
	}
	// Short paths: Unix socket paths are limited to 108 bytes.
	short, err := os.MkdirTemp("/tmp", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })

	rt, err := New(Config{
		Runsc:        runsc,
		StateDir:     filepath.Join(short, "state"),
		DataDir:      filepath.Join(short, "data"),
		TemplatesDir: templates,
		Envd:         envd,
		Rootless:     os.Geteuid() != 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func call(t *testing.T, c *http.Client, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, "http://envd"+path, strings.NewReader(body))
	req.Header.Set("X-Access-Token", "tok")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// stdoutOf runs a command or code request and concatenates stdout and results.
func stdoutOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	var b strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var ev struct{ Type, Data, Text, Name, Value string }
		_ = json.Unmarshal(sc.Bytes(), &ev)
		switch ev.Type {
		case "stdout":
			b.WriteString(ev.Data)
		case "result":
			b.WriteString(ev.Text)
		case "error":
			t.Errorf("Lab error: %s: %s", ev.Name, ev.Value)
		}
	}
	return b.String()
}

// ptyRun runs cmd (or the default login shell) on a 90x30 terminal.
func ptyRun(t *testing.T, c *http.Client, cmd, input string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"cmd": cmd, "cols": 90, "rows": 30})
	resp := call(t, c, "POST", "/pty", string(body))
	if resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("create pty: %s %s", resp.Status, msg)
	}
	var info struct{ ID string }
	_ = json.NewDecoder(resp.Body).Decode(&info)
	if input != "" {
		data, _ := json.Marshal(map[string][]byte{"data": []byte(input)})
		if resp := call(t, c, "POST", "/pty/"+info.ID+"/input", string(data)); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("terminal input: %s", resp.Status)
		}
	}
	var screen strings.Builder
	sc := bufio.NewScanner(call(t, c, "GET", "/pty/"+info.ID+"/output", "").Body)
	for sc.Scan() {
		var ev struct{ Type, Data string }
		_ = json.Unmarshal(sc.Bytes(), &ev)
		if ev.Type == "data" {
			b, _ := base64.StdEncoding.DecodeString(ev.Data)
			screen.Write(b)
		}
		if ev.Type == "exit" {
			break
		}
	}
	return screen.String()
}

// Resource limits must leave no way past the memory limit (swap) and bound
// processes. Checked on the spec because rootless test runs have no cgroups.
func TestOCISpecResources(t *testing.T) {
	r := &Runtime{cfg: Config{}}
	spec := r.ociSpec(sandboxrt.Spec{ID: "x", VCPUs: 1, MemoryMiB: 512}, "/rootfs", "/dir", "")
	res, _ := json.Marshal(spec["linux"].(map[string]any)["resources"])
	want := `{"cpu":{"period":100000,"quota":100000,"shares":256},"memory":{"limit":536870912,"swap":536870912},"pids":{"limit":2048}}`
	if string(res) != want {
		t.Errorf("resources = %s\nwant        %s", res, want)
	}
}

func TestLabHostname(t *testing.T) {
	rt := &Runtime{cfg: Config{Network: "isolated"}}
	dir := t.TempDir()
	if err := rt.writeNetFiles(dir); err != nil {
		t.Fatal(err)
	}
	spec := rt.ociSpec(sandboxrt.Spec{ID: "x"}, "/rootfs", dir, "/netns")
	if got := spec["hostname"]; got != "lab" {
		t.Errorf("OCI hostname = %q, want lab", got)
	}
	hostname, err := os.ReadFile(filepath.Join(dir, "hostname"))
	if err != nil || string(hostname) != "lab\n" {
		t.Errorf("hostname file = %q, %v", hostname, err)
	}
	hosts, err := os.ReadFile(filepath.Join(dir, "hosts"))
	if err != nil || !strings.Contains(string(hosts), "127.0.0.1\tlab\n") || strings.Contains(string(hosts), "sandbox") {
		t.Errorf("hosts file = %q, %v", hosts, err)
	}
}

func TestSandboxLifecycle(t *testing.T) {
	rt := newTestRuntime(t)
	ctx := context.Background()

	start := time.Now()
	inst, err := rt.Create(ctx, sandboxrt.Spec{ID: "itest1", Template: "code-interpreter"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Lab ready in %s", time.Since(start).Round(time.Millisecond))
	defer inst.Stop(ctx)

	c := sandboxrt.HTTPClient(inst)
	if resp := call(t, c, "POST", "/init", `{"access_token":"tok"}`); resp.StatusCode != 200 {
		t.Fatalf("init: %s", resp.Status)
	}

	if got := stdoutOf(t, call(t, c, "POST", "/process/run", `{"cmd":"uname -s; pwd"}`)); got != "Linux\n/home/user\n" {
		t.Errorf("process output = %q", got)
	}

	if got := ptyRun(t, c, "stty size; tty; echo pty-ok", ""); !strings.Contains(got, "30 90") ||
		!strings.Contains(got, "/dev/pts/") || !strings.Contains(got, "pty-ok") {
		t.Errorf("terminal output = %q", got)
	}

	// Use the same login shell as Workspace, including its actual prompt.
	screen := ptyRun(t, c, "", "uname -n; cat /etc/hostname; hostname -f; exit\n")
	if !strings.Contains(screen, "root@lab:") || !strings.Contains(strings.ReplaceAll(screen, "\r\n", "\n"), "lab\nlab\nlab\n") {
		t.Errorf("login terminal = %q", screen)
	}

	call(t, c, "PUT", "/files?path=data.csv", "a,b\n1,2\n3,4\n")
	code := `{"code":"import pandas as pd\ndf = pd.read_csv('data.csv')\nint(df['b'].sum())"}`
	if got := stdoutOf(t, call(t, c, "POST", "/code/run", code)); got != "6" {
		t.Errorf("code result = %q, want 6", got)
	}

	// A web server inside the Lab, reached through envd's port proxy.
	call(t, c, "PUT", "/files?path=www/index.html", "hello from the Lab")
	go func() { // runs until the Lab stops; errors surface via the checks below
		req, _ := http.NewRequest("POST", "http://envd/process/run",
			strings.NewReader(`{"cmd":"cd www && exec python3 -m http.server 8000","timeout_ms":20000}`))
		req.Header.Set("X-Access-Token", "tok")
		if resp, err := c.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	var body []byte
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp := call(t, c, "GET", "/port/8000/index.html", "")
		if resp.StatusCode == 200 {
			body, _ = io.ReadAll(resp.Body)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if string(body) != "hello from the Lab" {
		t.Errorf("preview body = %q", body)
	}

	if err := inst.Stop(ctx); err != nil {
		t.Errorf("stop: %v", err)
	}
	if _, err := inst.Dial(ctx); err == nil {
		t.Error("Lab still reachable after Stop")
	}
}
