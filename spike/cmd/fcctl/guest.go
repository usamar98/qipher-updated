package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	"sandbox/spike/internal/agentproto"
)

// Guest is a connection to envd inside a microVM, made through Firecracker's
// host-side vsock Unix socket.
type Guest struct {
	conn net.Conn
	enc  *json.Encoder
	dec  *json.Decoder
}

// dialGuest retries until envd accepts a connection or the timeout expires.
// Before envd is listening, Firecracker closes the connection after CONNECT.
func dialGuest(udsPath string, timeout time.Duration) (*Guest, error) {
	deadline := time.Now().Add(timeout)
	for {
		g, err := tryDialGuest(udsPath)
		if err == nil {
			return g, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("guest agent not reachable after %s: %w", timeout, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func tryDialGuest(udsPath string) (*Guest, error) {
	conn, err := net.Dial("unix", udsPath)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", agentproto.Port); err != nil {
		conn.Close()
		return nil, err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, err
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, fmt.Errorf("unexpected vsock handshake %q", line)
	}
	return &Guest{conn: conn, enc: json.NewEncoder(conn), dec: json.NewDecoder(r)}, nil
}

// Exec runs a shell command in the guest and waits for its result.
func (g *Guest) Exec(cmd string) (agentproto.Response, error) {
	var resp agentproto.Response
	if err := g.enc.Encode(agentproto.Request{Cmd: cmd}); err != nil {
		return resp, fmt.Errorf("send: %w", err)
	}
	if err := g.dec.Decode(&resp); err != nil {
		return resp, fmt.Errorf("receive: %w", err)
	}
	return resp, nil
}

func (g *Guest) Close() error {
	return g.conn.Close()
}
