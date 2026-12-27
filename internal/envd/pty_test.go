package envd

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ptyClient drives one terminal session the way the browser and SDK do.
type ptyClient struct {
	t  *testing.T
	ts *httptest.Server
	id string

	mu     sync.Mutex
	output strings.Builder
	exit   chan int
	stop   context.CancelFunc
}

func startPTY(t *testing.T, ts *httptest.Server, body string) *ptyClient {
	t.Helper()
	resp := do(t, ts, "POST", "/pty", body, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create pty: %s", resp.Status)
	}
	var info ptyInfo
	_ = json.NewDecoder(resp.Body).Decode(&info)
	p := &ptyClient{t: t, ts: ts, id: info.ID}
	p.attach()
	t.Cleanup(func() { p.stop() })
	return p
}

// attach opens the output stream; any previous stream from this client ends.
func (p *ptyClient) attach() {
	if p.stop != nil {
		p.stop()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.stop = cancel
	exit := make(chan int, 1)
	p.mu.Lock()
	p.output.Reset()
	p.exit = exit
	p.mu.Unlock()
	req, _ := http.NewRequestWithContext(ctx, "GET", p.ts.URL+"/pty/"+p.id+"/output", nil)
	req.Header.Set(TokenHeader, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var ev event
			_ = json.Unmarshal(sc.Bytes(), &ev)
			switch ev.Type {
			case "data":
				b, _ := base64.StdEncoding.DecodeString(ev.Data)
				p.mu.Lock()
				p.output.Write(b)
				p.mu.Unlock()
			case "exit":
				exit <- *ev.ExitCode
			}
		}
	}()
}

func (p *ptyClient) send(s string) {
	p.t.Helper()
	body, _ := json.Marshal(ptyInputRequest{Data: base64.StdEncoding.EncodeToString([]byte(s))})
	if resp := do(p.t, p.ts, "POST", "/pty/"+p.id+"/input", string(body), true); resp.StatusCode != http.StatusNoContent {
		p.t.Fatalf("input: %s", resp.Status)
	}
}

func (p *ptyClient) waitFor(want string) {
	p.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		got := p.output.String()
		p.mu.Unlock()
		if strings.Contains(got, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.t.Fatalf("terminal never showed %q; output so far:\n%s", want, p.output.String())
}

func TestPTYEchoAndExit(t *testing.T) {
	ts, _ := newTestServer(t)
	p := startPTY(t, ts, `{"cmd":"/bin/sh","cols":80,"rows":24}`)
	p.send("echo hello-$((40+2))\n")
	p.waitFor("hello-42")
	p.send("exit 7\n")
	select {
	case code := <-p.exit:
		if code != 7 {
			t.Errorf("exit code = %d, want 7", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit event")
	}
	if resp := do(t, ts, "POST", "/pty/"+p.id+"/input", `{"data":""}`, true); resp.StatusCode != http.StatusConflict {
		t.Errorf("input after exit: %s, want 409", resp.Status)
	}
}

func TestPTYResizeAndCtrlC(t *testing.T) {
	ts, _ := newTestServer(t)
	p := startPTY(t, ts, `{"cmd":"/bin/sh"}`)
	p.send("stty size\n")
	p.waitFor("24 80") // defaults
	if resp := do(t, ts, "POST", "/pty/"+p.id+"/resize", `{"cols":132,"rows":40}`, true); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("resize: %s", resp.Status)
	}
	p.send("stty size\n")
	p.waitFor("40 132")

	// Ctrl+C reaches the foreground program through the terminal.
	p.send("sleep 30; echo slept\n")
	time.Sleep(200 * time.Millisecond)
	p.send("\x03")
	p.send("echo interrupted-ok\n")
	p.waitFor("interrupted-ok")
	p.mu.Lock()
	defer p.mu.Unlock()
	if strings.Contains(p.output.String(), "\nslept") {
		t.Error("sleep was not interrupted")
	}
}

func TestPTYReplayAndTakeover(t *testing.T) {
	ts, _ := newTestServer(t)
	p := startPTY(t, ts, `{"cmd":"/bin/sh"}`)
	p.send("echo before-reconnect\n")
	p.waitFor("before-reconnect")

	first := p.exit // channel of the first stream
	p.attach()      // reconnect: replay shows the earlier output
	p.waitFor("before-reconnect")
	p.send("echo after-reconnect\n")
	p.waitFor("after-reconnect")
	select {
	case <-first:
		t.Error("old viewer got an exit event")
	default:
	}
}

func TestPTYLimitAndKill(t *testing.T) {
	ts, _ := newTestServer(t)
	var sessions []*ptyClient
	for i := 0; i < maxPTYs; i++ {
		sessions = append(sessions, startPTY(t, ts, `{"cmd":"sleep 60"}`))
	}
	if resp := do(t, ts, "POST", "/pty", `{"cmd":"sleep 60"}`, true); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("session %d: %s, want 429", maxPTYs+1, resp.Status)
	}

	var list []ptyInfo
	_ = json.NewDecoder(do(t, ts, "GET", "/pty", "", true).Body).Decode(&list)
	if len(list) != maxPTYs {
		t.Errorf("list has %d sessions, want %d", len(list), maxPTYs)
	}

	if resp := do(t, ts, "DELETE", "/pty/"+sessions[0].id, "", true); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("kill: %s", resp.Status)
	}
	if resp := do(t, ts, "GET", "/pty/"+sessions[0].id+"/output", "", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("killed session still reachable: %s", resp.Status)
	}
	// A slot is free again.
	startPTY(t, ts, `{"cmd":"/bin/sh"}`)
	for _, s := range sessions[1:] {
		do(t, ts, "DELETE", "/pty/"+s.id, "", true)
	}
}

func TestPTYRequiresToken(t *testing.T) {
	ts, _ := newTestServer(t)
	if resp := do(t, ts, "POST", "/pty", `{}`, false); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("create without token: %s", resp.Status)
	}
}
