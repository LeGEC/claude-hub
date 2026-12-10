package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// fakeAgent connects a scripted agent to h over an in-memory pipe.
func fakeAgent(t *testing.T, h *Hub, name string) (*wire.Conn, error) {
	t.Helper()
	// A real socket, not net.Pipe: net.Pipe has no buffer, so a hub send
	// would block until the test reads it.
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if b, err := ln.Accept(); err == nil {
			_ = h.serveAgent(wire.NewConn(b, b, b), "", true)
		}
	}()
	a, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := wire.NewConn(a, a, a)
	t.Cleanup(func() { c.Close() })
	if err := c.Send(wire.Frame{Type: wire.Hello, Agent: name, Token: "tok"}); err != nil {
		return nil, err
	}
	f, err := c.Recv()
	if err != nil {
		return nil, err
	}
	if f.Type != wire.Welcome {
		return nil, errors.New(f.Error)
	}
	return c, nil
}

func waitStatus(t *testing.T, h *Hub, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range h.Sessions() {
			if s.ID == id && s.Status == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s never reached %q: %+v", id, want, h.Sessions())
}

func TestDuplicateAgentName(t *testing.T) {
	h := New(Config{Token: "tok"})
	if _, err := fakeAgent(t, h, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := fakeAgent(t, h, "a"); err == nil {
		t.Fatal("second agent with the same name accepted")
	}
}

func TestAgentDisconnectEndsSessions(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a")
	if err != nil {
		t.Fatal(err)
	}
	id, err := h.StartSession(StartOptions{Agent: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := c.Recv(); f.Type != wire.Start || f.Session != id {
		t.Fatalf("frame %+v, want start", f)
	}
	c.Close()
	waitStatus(t, h, id, "exited")
	if len(h.Agents()) != 0 {
		t.Errorf("agents = %+v", h.Agents())
	}
	if err := h.SendMessage(id, "hi"); !errors.Is(err, errNotFound) {
		t.Errorf("message to exited session: %v", err)
	}
}

func TestPendingPermissionLifecycle(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := h.StartSession(StartOptions{Agent: "a"})
	_, _ = c.Recv() // start
	ask := func(req string) {
		_ = c.Send(wire.Frame{Type: wire.Event, Session: id, Data: json.RawMessage(
			`{"type":"control_request","request_id":"` + req + `","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}`)})
	}
	pending := func() int {
		for _, s := range h.Sessions() {
			if s.ID == id {
				return s.Pending
			}
		}
		return -1
	}
	waitPending := func(n int) {
		t.Helper()
		for i := 0; i < 500 && pending() != n; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if pending() != n {
			t.Fatalf("pending = %d, want %d", pending(), n)
		}
	}

	ask("r1")
	waitPending(1)
	_ = c.Send(wire.Frame{Type: wire.Event, Session: id, Data: json.RawMessage(`{"type":"control_cancel_request","request_id":"r1"}`)})
	waitPending(0)
	if err := h.AnswerPermission(id, "r1", true, ""); !errors.Is(err, errNotFound) {
		t.Errorf("answer to cancelled request: %v", err)
	}

	ask("r2")
	waitPending(1)
	_ = c.Send(wire.Frame{Type: wire.Exit, Session: id, Code: 1})
	waitStatus(t, h, id, "exited")
	if pending() != 0 {
		t.Errorf("pending after exit = %d", pending())
	}
}

func TestHTTPErrors(t *testing.T) {
	h := New(Config{Token: "tok"})
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()
	do := func(method, path, body string) int {
		req, _ := http.NewRequestWithContext(context.Background(), method, srv.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/api/sessions", `{"agent":"nobody"}`, 404},
		{"POST", "/api/sessions", `{bad json`, 400},
		{"GET", "/api/sessions/nope/events", "", 404},
		{"POST", "/api/sessions/nope/messages", `{"text":"x"}`, 404},
		{"POST", "/api/sessions/nope/permissions/r", `{"allow":true}`, 404},
		{"POST", "/api/sessions/nope/stop", "", 404},
		{"DELETE", "/api/sessions", "", 405},
	} {
		if got := do(c.method, c.path, c.body); got != c.want {
			t.Errorf("%s %s %s: %d, want %d", c.method, c.path, c.body, got, c.want)
		}
	}
}

func TestLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost:8765": true, "127.0.0.1:1": true, "[::1]:80": true, "127.0.0.1": true,
		"example.com": false, "10.0.0.1:80": false, "localhost.evil.com": false, "": false,
	} {
		if got := loopbackHost(host); got != want {
			t.Errorf("loopbackHost(%q) = %v", host, got)
		}
	}
}
