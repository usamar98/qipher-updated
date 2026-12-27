package envd

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// watchStream opens a watch and returns its fs events as "op name" strings.
func watchStream(t *testing.T, ts *httptest.Server, query string) (<-chan string, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/files/watch?"+query, nil)
	req.Header.Set(TokenHeader, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watch: %s", resp.Status)
	}
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"start"`) {
		t.Fatalf("first event = %q, want start", sc.Text())
	}
	out := make(chan string, 100)
	go func() {
		defer resp.Body.Close()
		defer close(out)
		for sc.Scan() {
			var ev event
			_ = json.Unmarshal(sc.Bytes(), &ev)
			switch ev.Type {
			case "fs":
				out <- ev.Op + " " + ev.Name
			case "end":
				out <- "end " + ev.Error
			}
		}
	}()
	return out, cancel
}

// expect reads events until want arrives, failing after a timeout. Events
// it skips are returned so callers can assert what must not appear.
func expect(t *testing.T, events <-chan string, want string) []string {
	t.Helper()
	var seen []string
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("stream ended before %q; saw %v", want, seen)
			}
			if ev == want {
				return seen
			}
			seen = append(seen, ev)
		case <-timeout:
			t.Fatalf("no %q event; saw %v", want, seen)
		}
	}
}

func TestWatchChanges(t *testing.T) {
	ts, dir := newTestServer(t)
	os.MkdirAll(filepath.Join(dir, "proj", "old"), 0o755)
	events, _ := watchStream(t, ts, "path=proj")
	p := func(name string) string { return filepath.Join(dir, "proj", name) }

	os.WriteFile(p("a.txt"), []byte("1"), 0o644)
	expect(t, events, "create a.txt")
	f, _ := os.OpenFile(p("a.txt"), os.O_APPEND|os.O_WRONLY, 0)
	for i := 0; i < 50; i++ { // many small writes are coalesced
		f.WriteString(strings.Repeat("x", 1000))
	}
	f.Close()
	expect(t, events, "write a.txt")
	os.Chmod(p("a.txt"), 0o600)
	expect(t, events, "chmod a.txt")
	os.Rename(p("a.txt"), p("b.txt"))
	expect(t, events, "rename a.txt")
	expect(t, events, "create b.txt")
	os.WriteFile(p("old/deep.txt"), []byte("x"), 0o644) // not recursive: not reported
	os.Remove(p("b.txt"))
	if skipped := expect(t, events, "remove b.txt"); strings.Contains(strings.Join(skipped, ","), "deep") {
		t.Errorf("non-recursive watch reported a subdirectory change: %v", skipped)
	}
}

func TestWatchRecursive(t *testing.T) {
	ts, dir := newTestServer(t)
	os.MkdirAll(filepath.Join(dir, "proj", "src"), 0o755)
	events, _ := watchStream(t, ts, "path=proj&recursive=1")

	os.WriteFile(filepath.Join(dir, "proj", "src", "main.py"), []byte("x"), 0o644)
	expect(t, events, "create src/main.py")
	// A directory created after the watch started is followed too.
	os.Mkdir(filepath.Join(dir, "proj", "out"), 0o755)
	expect(t, events, "create out")
	os.WriteFile(filepath.Join(dir, "proj", "out", "result.csv"), []byte("x"), 0o644)
	expect(t, events, "create out/result.csv")

	os.RemoveAll(filepath.Join(dir, "proj"))
	expect(t, events, "end the watched directory was removed")
}

func TestWatchErrorsAndCleanup(t *testing.T) {
	ts, dir := newTestServer(t)
	os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644)
	for query, want := range map[string]int{
		"path=missing":  http.StatusNotFound,
		"path=file.txt": http.StatusBadRequest,
		"":              http.StatusBadRequest,
	} {
		if got := do(t, ts, "GET", "/files/watch?"+query, "", true).StatusCode; got != want {
			t.Errorf("watch ?%s: %d, want %d", query, got, want)
		}
	}
	if got := do(t, ts, "GET", "/files/watch?path=.", "", false).StatusCode; got != http.StatusUnauthorized {
		t.Errorf("watch without token: %d, want 401", got)
	}

	// Disconnecting releases the inotify descriptor.
	openFDs := func() int { e, _ := os.ReadDir("/proc/self/fd"); return len(e) }
	before := openFDs()
	for i := 0; i < 5; i++ {
		_, cancel := watchStream(t, ts, "path=.")
		cancel()
	}
	deadline := time.Now().Add(3 * time.Second)
	for openFDs() > before+2 { // allow for idle HTTP connections
		if time.Now().After(deadline) {
			t.Fatalf("file descriptors leaked: %d before, %d after", before, openFDs())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
