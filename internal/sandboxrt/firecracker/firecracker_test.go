package firecracker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox/internal/sandboxrt"
)

// Integration test against real Firecracker. Requires /dev/kvm, the binary
// and kernel from the spike (spike/.build/bin) and the code-interpreter disk
// image (scripts/build-fc-image.sh code-interpreter).
func newTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	root, _ := filepath.Abs("../../..")
	bin := filepath.Join(root, "spike/.build/bin/firecracker")
	kernel := filepath.Join(root, "spike/.build/bin/vmlinux")
	templates := filepath.Join(root, "var/templates")
	for _, p := range []string{"/dev/kvm", bin, kernel, filepath.Join(templates, "code-interpreter", diskFile)} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("missing %s", p)
		}
	}
	data, err := os.MkdirTemp("/tmp", "fc") // short: Unix socket paths max 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(data) })
	rt, err := New(Config{Firecracker: bin, Kernel: kernel, TemplatesDir: templates, DataDir: data, VCPUs: 2, MemoryMiB: 1024})
	if err != nil {
		t.Skipf("firecracker unavailable: %v", err)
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

func output(t *testing.T, resp *http.Response) string {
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
			t.Errorf("sandbox error: %s: %s", ev.Name, ev.Value)
		}
	}
	return b.String()
}

// ptyRun runs cmd on a terminal (90x30) inside the VM and returns what the
// terminal showed.
func ptyRun(t *testing.T, c *http.Client, cmd string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"cmd": cmd, "cols": 90, "rows": 30})
	resp := call(t, c, "POST", "/pty", string(body))
	if resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("create pty: %s %s", resp.Status, msg)
	}
	var info struct{ ID string }
	_ = json.NewDecoder(resp.Body).Decode(&info)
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

func TestSandboxLifecycle(t *testing.T) {
	rt := newTestRuntime(t)
	ctx := context.Background()

	start := time.Now()
	if _, err := rt.snapshot(ctx, "code-interpreter"); err != nil {
		t.Fatal(err)
	}
	t.Logf("template snapshot built in %s", time.Since(start).Round(time.Millisecond))

	for _, id := range []string{"fca", "fcb"} { // two sandboxes from one snapshot
		start = time.Now()
		inst, err := rt.Create(ctx, sandboxrt.Spec{ID: id, Template: "code-interpreter"})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("sandbox %s ready in %s", id, time.Since(start).Round(time.Millisecond))
		defer inst.Stop(ctx)

		c := sandboxrt.HTTPClient(inst)
		if resp := call(t, c, "POST", "/init", `{"access_token":"tok"}`); resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("init: %s %s", resp.Status, body)
		}
		if got := ptyRun(t, c, "stty size; tty; echo pty-ok"); !strings.Contains(got, "30 90") ||
			!strings.Contains(got, "/dev/pts/") || !strings.Contains(got, "pty-ok") {
			t.Errorf("%s: terminal output = %q", id, got)
		}
		// Each sandbox has its own writable disk.
		call(t, c, "PUT", "/files?path=whoami.txt", id+"\n")
		if got := output(t, call(t, c, "POST", "/process/run", `{"cmd":"cat whoami.txt; ls /home/user"}`)); got != id+"\nwhoami.txt\n" {
			t.Errorf("%s: disk contents = %q", id, got)
		}
		// A command that outlives net/http's background read (regression test
		// for request contexts being cancelled on vsock connections).
		if got := output(t, call(t, c, "POST", "/process/run", `{"cmd":"sleep 0.5; echo done"}`)); got != "done\n" {
			t.Errorf("%s: slow command output = %q", id, got)
		}
		if got := output(t, call(t, c, "POST", "/code/run", `{"code":"import numpy as np\nint(np.arange(5).sum())"}`)); got != "10" {
			t.Errorf("%s: code result = %q", id, got)
		}
	}
}
