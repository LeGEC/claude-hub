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
	"runtime"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// fakeAgent connects a scripted agent to h. launched selects the --launch
// behaviour (no token, sessions end with the agent).
func fakeAgent(t *testing.T, h *Hub, name string, launched bool) (*wire.Conn, error) {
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
			launchName := ""
			if launched {
				launchName = name
			}
			_ = h.serveAgent(wire.NewConn(b, b, b), launchName, launched, nil)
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
	// The hub sends welcome before it registers the agent: wait for it, so
	// that the test can use the agent at once.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		h.mu.Lock()
		registered := h.agents[name] != nil
		h.mu.Unlock()
		if registered {
			return c, nil
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent %s not registered", name)
		}
	}
}

func sessionInfo(h *Hub, id string) SessionInfo {
	for _, s := range h.Sessions() {
		if s.ID == id {
			return s
		}
	}
	return SessionInfo{}
}

func waitState(t *testing.T, h *Hub, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sessionInfo(h, id).State == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %s never reached %q: %+v", id, want, h.Sessions())
}

func event(c *wire.Conn, id string, seq int, src, data string) {
	_ = c.Send(wire.Frame{Type: wire.Event, Session: id, Seq: seq, Src: src, Data: json.RawMessage(data)})
}

const (
	initEvent = `{"type":"system","subtype":"init","session_id":"cs"}`
	userInput = `{"type":"user","message":{"role":"user","content":"hi"}}`
	exitEvent = `{"type":"exit","code":1,"error":""}`
)

// A reconnecting agent replaces its stale connection instead of being refused.
func TestSameNameReplacesConnection(t *testing.T) {
	h := New(Config{Token: "tok"})
	first, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fakeAgent(t, h, "a", false); err != nil {
		t.Fatalf("second connection refused: %v", err)
	}
	if _, err := first.Recv(); err == nil {
		t.Error("the first connection is still open")
	}
	time.Sleep(50 * time.Millisecond) // let the first serveAgent end: it must not remove the new one
	if n := len(h.Agents()); n != 1 {
		t.Errorf("%d agents, want 1", n)
	}
	// A launched agent does not take a name that is in use.
	if _, err := fakeAgent(t, h, "a", true); err == nil {
		t.Error("launched agent took a name in use")
	}
}

func TestBadToken(t *testing.T) {
	h := New(Config{Token: "other"})
	if _, err := fakeAgent(t, h, "a", false); err == nil {
		t.Fatal("bad token accepted")
	}
	if _, err := fakeAgent(t, h, "a", true); err != nil {
		t.Fatalf("launched agent needs no token: %v", err)
	}
}

// A disconnected session is not exited; the agent's replay restores it
// without duplicates, also in a hub that never saw the session.
func TestDisconnectAndReplay(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	id, err := h.StartSession(StartOptions{Agent: "a", Cwd: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := c.Recv(); f.Type != wire.Start || f.Session != id || f.Cwd != "/w" {
		t.Fatalf("frame %+v, want start", f)
	}
	event(c, id, 1, wire.SrcClaude, initEvent)
	waitState(t, h, id, "idle")
	c.Close()
	waitState(t, h, id, "disconnected")
	if err := h.SendMessage(id, "hi"); !errors.Is(err, errNotConnected) {
		t.Errorf("message to a disconnected session: %v", err)
	}

	for _, hub := range []*Hub{h, New(Config{Token: "tok"})} { // same hub, then a "restarted" one
		c, err = fakeAgent(t, hub, "a", false)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Send(wire.Frame{Type: wire.Session, Session: id, Cwd: "/w"})
		event(c, id, 1, wire.SrcClaude, initEvent)
		event(c, id, 2, wire.SrcInput, userInput)
		waitState(t, hub, id, "working")
		if s := sessionInfo(hub, id); s.Cwd != "/w" || s.ClaudeSessionID != "cs" || s.Agent != "a" {
			t.Errorf("session after replay = %+v", s)
		}
		hub.mu.Lock()
		n := len(hub.sessions[id].log)
		hub.mu.Unlock()
		if n != 2 {
			t.Errorf("log has %d entries, want 2", n)
		}
		c.Close()
		waitState(t, hub, id, "disconnected")
	}
}

// The sessions of a launched agent do not end with its stream: the agent
// can be a daemon, to which the hub attaches again.
func TestLaunchedAgentEndKeepsSessions(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "l", true)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := h.StartSession(StartOptions{Agent: "l"})
	_, _ = c.Recv()
	event(c, id, 1, wire.SrcClaude, initEvent)
	waitState(t, h, id, "idle")
	c.Close()
	waitState(t, h, id, "disconnected")
}

// The first frame that an agent gets is welcome, also when an API call
// uses the agent as soon as it is listed.
func TestWelcomeIsFirstFrame(t *testing.T) {
	for range 50 {
		h := New(Config{Token: "tok"})
		ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			if b, err := ln.Accept(); err == nil {
				_ = h.serveAgent(wire.NewConn(b, b, b), "", false, nil)
			}
		}()
		go func() { // an API client that watches the list of agents
			for deadline := time.Now().Add(5 * time.Second); len(h.Agents()) == 0; {
				if time.Now().After(deadline) {
					return
				}
				runtime.Gosched()
			}
			_, _ = h.StartSession(StartOptions{Agent: "a"})
		}()
		c, err := net.Dial("unix", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn := wire.NewConn(c, c, c)
		_ = conn.Send(wire.Frame{Type: wire.Hello, Agent: "a", Token: "tok"})
		if f, err := conn.Recv(); err != nil || f.Type != wire.Welcome {
			t.Fatalf("first frame: %+v, %v", f, err)
		}
		if f, err := conn.Recv(); err != nil || f.Type != wire.Start {
			t.Fatalf("second frame: %+v, %v", f, err)
		}
		c.Close()
		ln.Close()
	}
}

// AC28: the hub has only its own binary: it does not upgrade an agent of
// another platform, nor (version) an agent that does not know the frame.
func TestUpgradeAgentRefusals(t *testing.T) {
	h := New(Config{Token: "tok"})
	connect := func(name string, hello wire.Frame) *wire.Conn {
		ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			if b, err := ln.Accept(); err == nil {
				_ = h.serveAgent(wire.NewConn(b, b, b), "", false, nil)
			}
		}()
		c, err := net.Dial("unix", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		conn := wire.NewConn(c, c, c)
		hello.Type, hello.Agent, hello.Token = wire.Hello, name, "tok"
		_ = conn.Send(hello)
		if f, err := conn.Recv(); err != nil || f.Type != wire.Welcome {
			t.Fatalf("welcome: %+v, %v", f, err)
		}
		return conn
	}
	connect("other", wire.Frame{Version: 3, OS: "plan9", Arch: "mips", Upgradable: true})
	connect("old", wire.Frame{Version: 2, OS: runtime.GOOS, Arch: runtime.GOARCH, Upgradable: true})
	connect("locked", wire.Frame{Version: wire.Version, OS: runtime.GOOS, Arch: runtime.GOARCH})
	for len(h.Agents()) < 3 {
		runtime.Gosched()
	}
	var conflict conflictError
	if _, err := h.UpgradeAgent("other"); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "plan9/mips") {
		t.Errorf("upgrade of an agent of another platform: %v", err)
	}
	if _, err := h.UpgradeAgent("old"); !errors.Is(err, errTooOld) {
		t.Errorf("upgrade of a version 2 agent: %v", err)
	}
	if _, err := h.UpgradeAgent("locked"); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "--allow-self-upgrade") {
		t.Errorf("upgrade of an agent without --allow-self-upgrade: %v", err)
	}
	if _, err := h.UpgradeAgent("nobody"); !errors.Is(err, errNotFound) {
		t.Errorf("upgrade of an unknown agent: %v", err)
	}
	for _, a := range h.Agents() {
		if a.Upgradable != (a.Name != "locked") {
			t.Errorf("agent info %s: upgradable %v", a.Name, a.Upgradable)
		}
		if a.Name == "other" && (a.OS != "plan9" || a.Arch != "mips") {
			t.Errorf("agent info: %+v", a)
		}
	}
}

// AC21: an agent of protocol version 1 does not know shutdown.
func TestStopAgentVersions(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "old", false) // its hello has no version
	if err != nil {
		t.Fatal(err)
	}
	if a := h.Agents(); len(a) != 1 || a[0].Version != 1 {
		t.Fatalf("agents = %+v, want one of version 1", a)
	}
	if err := h.StopAgent("old"); !errors.Is(err, errTooOld) {
		t.Errorf("StopAgent of a version 1 agent: %v", err)
	}
	if err := h.StopAgent("nobody"); !errors.Is(err, errNotFound) {
		t.Errorf("StopAgent of an unknown agent: %v", err)
	}
	c.Close()
}

// The title comes from /rename; the model from init, then from the replies
// of the main thread only.
func TestTitleAndModel(t *testing.T) {
	s := newSession("id", "a", wire.Frame{})
	steps := []struct{ data, title, model string }{
		{`{"type":"system","subtype":"init","session_id":"cs","model":"m1"}`, "", "m1"},
		{`{"type":"system","subtype":"session_title_changed","title":"my name"}`, "my name", "m1"},
		{`{"type":"assistant","message":{"model":"<synthetic>"},"parent_tool_use_id":null}`, "my name", "m1"},
		{`{"type":"assistant","message":{"model":"sub"},"parent_tool_use_id":"toolu_1"}`, "my name", "m1"},
		{`{"type":"assistant","message":{"model":"m2"},"parent_tool_use_id":null}`, "my name", "m2"},
		{`{"type":"assistant","message":{"model":"m3"}}`, "my name", "m3"},
	}
	for i, st := range steps {
		s.apply(Entry{Seq: i + 1, Src: wire.SrcClaude, Data: json.RawMessage(st.data)})
		if s.title != st.title || s.model != st.model {
			t.Errorf("after %s: title %q, model %q; want %q, %q", st.data, s.title, s.model, st.title, st.model)
		}
	}
}

// A model or mode change goes to Claude as a control request; the state
// follows Claude's answer in the log, not the request. Before init, the
// state is the start options.
func TestSetModelAndPermissionMode(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := h.StartSession(StartOptions{Agent: "a", Model: "opus", PermissionMode: "acceptEdits"})
	_, _ = c.Recv() // start
	// Claude sends its init after the first user message: until then, the
	// session has the model and the mode asked at start.
	if s := sessionInfo(h, id); s.Model != "opus" || s.PermissionMode != "acceptEdits" {
		t.Errorf("before init: model %q, mode %q; want opus, acceptEdits", s.Model, s.PermissionMode)
	}
	event(c, id, 1, wire.SrcClaude, `{"type":"system","subtype":"init","session_id":"cs","model":"m1","permissionMode":"plan"}`)

	request := func(set func() error, want string) string {
		t.Helper()
		if err := set(); err != nil {
			t.Fatal(err)
		}
		f, _ := c.Recv()
		var in struct {
			Type      string          `json:"type"`
			RequestID string          `json:"request_id"`
			Request   json.RawMessage `json:"request"`
		}
		_ = json.Unmarshal(f.Data, &in)
		if f.Type != wire.Input || in.Type != "control_request" || string(in.Request) != want {
			t.Fatalf("frame %s, want a control_request %s", f.Data, want)
		}
		return in.RequestID
	}
	waitFor := func(what string, ok func(SessionInfo) bool) {
		t.Helper()
		for i := 0; i < 1000 && !ok(sessionInfo(h, id)); i++ {
			time.Sleep(5 * time.Millisecond)
		}
		if s := sessionInfo(h, id); !ok(s) {
			t.Fatalf("%s: %+v", what, s)
		}
	}

	waitFor("after init", func(s SessionInfo) bool { return s.Model == "m1" && s.PermissionMode == "plan" })

	r := request(func() error { return h.SetModel(id, "sonnet") }, `{"model":"sonnet","subtype":"set_model"}`)
	event(c, id, 2, wire.SrcInput, `{"type":"control_request","request_id":"`+r+`","request":{"subtype":"set_model","model":"sonnet"}}`)
	event(c, id, 3, wire.SrcClaude, `{"type":"control_response","response":{"subtype":"success","request_id":"`+r+`","response":{"model":"m2"}}}`)
	waitFor("model from the answer", func(s SessionInfo) bool { return s.Model == "m2" })

	r = request(func() error { return h.SetPermissionMode(id, "auto") }, `{"mode":"auto","subtype":"set_permission_mode"}`)
	event(c, id, 4, wire.SrcInput, `{"type":"control_request","request_id":"`+r+`","request":{"subtype":"set_permission_mode","mode":"auto"}}`)
	event(c, id, 5, wire.SrcClaude, `{"type":"control_response","response":{"subtype":"error","request_id":"`+r+`","error":"no"}}`)
	event(c, id, 6, wire.SrcClaude, `{"type":"system","subtype":"status","status":null}`)
	event(c, id, 7, wire.SrcClaude, `{"type":"system","subtype":"status","permissionMode":"acceptEdits"}`)
	waitFor("mode from a status", func(s SessionInfo) bool { return s.PermissionMode == "acceptEdits" })
	h.mu.Lock()
	if n := len(h.sessions[id].controls); n != 0 {
		t.Errorf("%d control requests left, want 0", n)
	}
	h.mu.Unlock()

	if err := h.SetPermissionMode(id, "bogus"); !errors.Is(err, errInvalid) {
		t.Errorf("bad mode: %v", err)
	}
}

func TestPendingPermissionLifecycle(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := h.StartSession(StartOptions{Agent: "a"})
	_, _ = c.Recv() // start
	ask := func(seq int, req string) {
		event(c, id, seq, wire.SrcClaude,
			`{"type":"control_request","request_id":"`+req+`","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"}}}`)
	}
	waitPending := func(n int) {
		t.Helper()
		for i := 0; i < 1000 && sessionInfo(h, id).Pending != n; i++ {
			time.Sleep(5 * time.Millisecond)
		}
		if got := sessionInfo(h, id).Pending; got != n {
			t.Fatalf("pending = %d, want %d", got, n)
		}
	}

	ask(1, "r1")
	waitPending(1)
	waitState(t, h, id, "permission")
	event(c, id, 2, wire.SrcClaude, `{"type":"control_cancel_request","request_id":"r1"}`)
	waitPending(0)
	if err := h.AnswerPermission(id, "r1", true, "", nil); !errors.Is(err, errNotFound) {
		t.Errorf("answer to cancelled request: %v", err)
	}

	// An answer seen in the log (for example in a replay) clears the request.
	ask(3, "r2")
	waitPending(1)
	event(c, id, 4, wire.SrcInput, `{"type":"control_response","response":{"subtype":"success","request_id":"r2","response":{"behavior":"allow"}}}`)
	waitPending(0)

	// The answer carries the tool input back, and cannot be given twice.
	ask(5, "r3")
	waitPending(1)
	if err := h.AnswerPermission(id, "r3", true, "", nil); err != nil {
		t.Fatal(err)
	}
	f, _ := c.Recv()
	if f.Type != wire.Input || !bytes.Contains(f.Data, []byte(`"updatedInput":{"command":"ls"}`)) {
		t.Errorf("answer frame = %s", f.Data)
	}
	if err := h.AnswerPermission(id, "r3", true, "", nil); !errors.Is(err, errNotFound) {
		t.Errorf("second answer: %v", err)
	}

	// A question of Claude: its own state, and the answers replace the input.
	event(c, id, 6, wire.SrcClaude,
		`{"type":"control_request","request_id":"q1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[]}}}`)
	waitState(t, h, id, "question")
	if err := h.AnswerPermission(id, "q1", true, "", json.RawMessage(`{"questions":[],"answers":{"Q":"A"}}`)); err != nil {
		t.Fatal(err)
	}
	f, _ = c.Recv()
	if !bytes.Contains(f.Data, []byte(`"updatedInput":{"questions":[],"answers":{"Q":"A"}}`)) {
		t.Errorf("question answer frame = %s", f.Data)
	}
	waitState(t, h, id, "idle")

	ask(7, "r4")
	waitPending(1)
	event(c, id, 8, wire.SrcAgent, exitEvent)
	waitState(t, h, id, "exited")
	if got := sessionInfo(h, id).Pending; got != 0 {
		t.Errorf("pending after exit = %d", got)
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
		{"POST", "/api/sessions/nope/interrupt", "", 404},
		{"POST", "/api/sessions/nope/permission-mode", `{"mode":"auto"}`, 404},
		{"POST", "/api/sessions/nope/permission-mode", `{"mode":"bogus"}`, 400},
		{"POST", "/api/sessions/nope/model", `{"model":"sonnet"}`, 404},
		{"POST", "/api/sessions/nope/model", `{"model":" "}`, 400},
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
