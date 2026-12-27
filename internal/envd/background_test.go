package envd

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func startBG(t *testing.T, ts *httptest.Server, body string) int {
	t.Helper()
	resp := do(t, ts, "POST", "/process/start", body, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("start: %s", resp.Status)
	}
	var info bgInfo
	_ = json.NewDecoder(resp.Body).Decode(&info)
	if info.PID == 0 || info.Exited {
		t.Fatalf("start: %+v", info)
	}
	t.Cleanup(func() { do(t, ts, "DELETE", fmt.Sprintf("/process/%d", info.PID), "", true) })
	return info.PID
}

func bgOutput(t *testing.T, ts *httptest.Server, pid int, query string) []event {
	t.Helper()
	return events(t, do(t, ts, "GET", fmt.Sprintf("/process/%d/output%s", pid, query), "", true))
}

func bgInput(t *testing.T, ts *httptest.Server, pid int, data string, eof bool) *http.Response {
	t.Helper()
	body, _ := json.Marshal(processStdinRequest{Data: base64.StdEncoding.EncodeToString([]byte(data)), EOF: eof})
	return do(t, ts, "POST", fmt.Sprintf("/process/%d/stdin", pid), string(body), true)
}

func TestBackgroundOutputAndExit(t *testing.T) {
	ts, _ := newTestServer(t)
	// The start request returns at once; the process carries on without it.
	start := time.Now()
	pid := startBG(t, ts, `{"cmd":"echo one; echo err >&2; sleep 0.3; echo $GREETING; exit 3"}`)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("start took %s", d)
	}

	// Two followers at once both see everything, then the exit.
	var wg sync.WaitGroup
	results := make([][]event, 2)
	for i := range results {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = bgOutput(t, ts, pid, "") }()
	}
	wg.Wait()
	for i, evs := range results {
		if got := collect(evs, "stdout"); got != "one\nhi\n" {
			t.Errorf("follower %d stdout = %q", i, got)
		}
		if got := collect(evs, "stderr"); got != "err\n" {
			t.Errorf("follower %d stderr = %q", i, got)
		}
		if ev := last(evs, "exit"); ev.ExitCode == nil || *ev.ExitCode != 3 {
			t.Errorf("follower %d exit = %+v", i, ev)
		}
	}

	// After exit the output is still there, and the list shows the code.
	if got := collect(bgOutput(t, ts, pid, ""), "stdout"); got != "one\nhi\n" {
		t.Errorf("replay after exit = %q", got)
	}
	var list []bgInfo
	_ = json.NewDecoder(do(t, ts, "GET", "/process", "", true).Body).Decode(&list)
	if len(list) != 1 || list[0].PID != pid || !list[0].Exited || *list[0].ExitCode != 3 {
		t.Errorf("list = %+v", list)
	}
}

func TestBackgroundSnapshotAndStdin(t *testing.T) {
	ts, _ := newTestServer(t)
	pid := startBG(t, ts, `{"cmd":"echo ready; while read line; do echo got:$line; done; echo bye"}`)

	// follow=0 returns what is there now, without waiting for the exit.
	deadline := time.Now().Add(5 * time.Second)
	for collect(bgOutput(t, ts, pid, "?follow=0"), "stdout") != "ready\n" {
		if time.Now().After(deadline) {
			t.Fatal("never saw ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if evs := bgOutput(t, ts, pid, "?follow=0"); last(evs, "exit").Type != "" {
		t.Error("snapshot of a running process has an exit event")
	}

	if resp := bgInput(t, ts, pid, "a\nb\n", false); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("stdin: %s", resp.Status)
	}
	bgInput(t, ts, pid, "", true) // EOF ends the read loop
	evs := bgOutput(t, ts, pid, "")
	if got := collect(evs, "stdout"); got != "ready\ngot:a\ngot:b\nbye\n" {
		t.Errorf("stdout = %q", got)
	}
	if resp := bgInput(t, ts, pid, "late\n", false); resp.StatusCode != http.StatusConflict {
		t.Errorf("stdin after exit: %s, want 409", resp.Status)
	}
}

func TestBackgroundKillAndTimeout(t *testing.T) {
	ts, _ := newTestServer(t)
	// The child keeps the output pipes open; killing the group must end it.
	pid := startBG(t, ts, `{"cmd":"sleep 60 & echo started; wait"}`)
	resp := do(t, ts, "DELETE", fmt.Sprintf("/process/%d", pid), "", true)
	var info bgInfo
	_ = json.NewDecoder(resp.Body).Decode(&info)
	if !info.Exited || info.Error != "killed" {
		t.Errorf("after kill: %+v", info)
	}

	pid = startBG(t, ts, `{"cmd":"sleep 60","timeout_ms":200}`)
	start := time.Now()
	ev := last(bgOutput(t, ts, pid, ""), "exit")
	if ev.Error != "timeout" || time.Since(start) > 3*time.Second {
		t.Errorf("timeout exit = %+v after %s", ev, time.Since(start))
	}
}

func TestBackgroundLimits(t *testing.T) {
	ts, _ := newTestServer(t)
	for i := 0; i < maxBackground; i++ {
		startBG(t, ts, `{"cmd":"sleep 60"}`)
	}
	if resp := do(t, ts, "POST", "/process/start", `{"cmd":"sleep 60"}`, true); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("process %d: %s, want 429", maxBackground+1, resp.Status)
	}
	for _, path := range []string{"/process/999999/output", "/process/abc/output"} {
		if resp := do(t, ts, "GET", path, "", true); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s, want 404", path, resp.Status)
		}
	}
	if resp := do(t, ts, "GET", "/process", "", false); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("list without token: %s, want 401", resp.Status)
	}
}

// Python output reaches followers while the program runs, not when it exits.
func TestBackgroundPythonUnbuffered(t *testing.T) {
	ts, _ := newTestServer(t)
	pid := startBG(t, ts, `{"cmd":"python3 -c 'import time; print(\"up\"); time.sleep(60)'"}`)
	deadline := time.Now().Add(5 * time.Second)
	for collect(bgOutput(t, ts, pid, "?follow=0"), "stdout") != "up\n" {
		if time.Now().After(deadline) {
			t.Fatal("python output never arrived while it ran")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBackgroundOutputCap(t *testing.T) {
	ts, _ := newTestServer(t)
	// ~3 MB of output; only the most recent ~1 MB is kept for later readers
	// (a follower attached all along still receives everything).
	pid := startBG(t, ts, `{"cmd":"head -c 3000000 /dev/zero | tr '\\0' x; echo; echo END"}`)
	bgOutput(t, ts, pid, "") // wait for the exit
	out := collect(bgOutput(t, ts, pid, ""), "stdout")
	if len(out) > bgOutputBytes+64*1024 || !strings.HasSuffix(out, "\nEND\n") {
		t.Errorf("kept %d bytes, ends %q", len(out), out[max(0, len(out)-10):])
	}
}
