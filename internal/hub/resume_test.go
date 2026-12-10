package hub

import (
	"errors"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// recvStart reads the next frame of the agent side, which must be a start.
func recvStart(t *testing.T, c *wire.Conn) wire.Frame {
	t.Helper()
	f, err := c.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != wire.Start {
		t.Fatalf("frame %q, want start", f.Type)
	}
	return f
}

func TestResumeSession(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	isConflict := func(err error) bool {
		var conflict conflictError
		return errors.As(err, &conflict)
	}

	if _, err := h.ResumeSession("nope"); !errors.Is(err, errNotFound) {
		t.Errorf("unknown session: %v, want not found", err)
	}
	id, err := h.StartSession(StartOptions{Agent: "a", Cwd: "/work", Claude: "wrapper claude"})
	if err != nil {
		t.Fatal(err)
	}
	recvStart(t, c)
	event(c, id, 1, wire.SrcClaude, `{"type":"system","subtype":"init","session_id":"cs","model":"m1","permissionMode":"plan"}`)
	waitState(t, h, id, "idle")
	if _, err := h.ResumeSession(id); !isConflict(err) {
		t.Errorf("a session that runs: %v, want a conflict", err)
	}
	event(c, id, 2, wire.SrcAgent, exitEvent)
	waitState(t, h, id, "exited")

	// The new session has the place, the command, the model and the mode
	// of the ended one, and names it.
	second, err := h.ResumeSession(id)
	if err != nil {
		t.Fatal(err)
	}
	f := recvStart(t, c)
	want := wire.Frame{Type: wire.Start, Session: second, Cwd: "/work", Claude: "wrapper claude",
		Model: "m1", PermissionMode: "plan", Resume: "cs", Resumes: id}
	if f.Session != want.Session || f.Cwd != want.Cwd || f.Claude != want.Claude || f.Model != want.Model ||
		f.PermissionMode != want.PermissionMode || f.Resume != want.Resume || f.Resumes != want.Resumes {
		t.Errorf("start frame %+v, want %+v", f, want)
	}
	if got := sessionInfo(h, second); got.Resumes != id || got.Agent != "a" {
		t.Errorf("the new session: %+v, want resumes %s on agent a", got, id)
	}
	if _, err := h.ResumeSession(id); !isConflict(err) {
		t.Errorf("a session that is already continued: %v, want a conflict", err)
	}

	// The new session ends before claude's init (no message was sent): the
	// next resume takes the Claude session id from the start options, and
	// the model and the mode from the first session.
	event(c, second, 1, wire.SrcAgent, exitEvent)
	waitState(t, h, second, "exited")
	third, err := h.ResumeSession(second)
	if err != nil {
		t.Fatal(err)
	}
	f = recvStart(t, c)
	if f.Session != third || f.Resume != "cs" || f.Resumes != second || f.Model != "m1" || f.PermissionMode != "plan" {
		t.Errorf("start frame of the second resume: %+v", f)
	}
	// The first one can be resumed again: nothing that continues it runs...
	event(c, third, 1, wire.SrcAgent, exitEvent)
	waitState(t, h, third, "exited")
	if _, err := h.ResumeSession(id); err != nil {
		t.Errorf("resume again: %v", err)
	}
	recvStart(t, c)

	// Nothing to resume: claude never started.
	none, _ := h.StartSession(StartOptions{Agent: "a"})
	recvStart(t, c)
	event(c, none, 1, wire.SrcAgent, exitEvent)
	waitState(t, h, none, "exited")
	if _, err := h.ResumeSession(none); !isConflict(err) {
		t.Errorf("no Claude session id: %v, want a conflict", err)
	}

	// The agent is gone.
	c.Close()
	for deadline := time.Now().Add(5 * time.Second); len(h.Agents()) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := h.ResumeSession(third); !isConflict(err) {
		t.Errorf("agent not connected: %v, want a conflict", err)
	}
}

// A session that an agent announces (after a hub restart) keeps its link.
func TestAnnouncedSessionResumes(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Send(wire.Frame{Type: wire.Session, Session: "s2", Cwd: "/work", Resume: "cs", Resumes: "s1"})
	event(c, "s2", 1, wire.SrcAgent, exitEvent)
	waitState(t, h, "s2", "exited")
	if got := sessionInfo(h, "s2").Resumes; got != "s1" {
		t.Errorf("resumes %q, want s1", got)
	}
	// It ended before init: the Claude session id is the one it was started with.
	if _, err := h.ResumeSession("s2"); err != nil {
		t.Fatal(err)
	}
	if f := recvStart(t, c); f.Resume != "cs" || f.Resumes != "s2" {
		t.Errorf("start frame %+v", f)
	}
}

// The Resume button of the GUI sends the resume call: it does not start a
// session of its own.
func TestGUIResumeCallsHub(t *testing.T) {
	js, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "/resume`") {
		t.Error("app.js does not send the resume call")
	}
	if strings.Contains(string(js), "resume: s.claude_session_id") {
		t.Error("app.js starts the resumed session itself")
	}
}

// The GUI has the history of the past conversations, and the place where
// it says that a Claude refused a resume.
func TestGUIHistory(t *testing.T) {
	index, _ := webFS.ReadFile("web/index.html")
	for _, id := range []string{`id="history-open"`, `<dialog id="history-dialog"`, `id="history-list"`, `id="history-notes"`} {
		if !strings.Contains(string(index), id) {
			t.Errorf("index.html lacks %s", id)
		}
	}
	js, _ := webFS.ReadFile("web/app.js")
	for _, want := range []string{`"/api/conversations"`, "c.agent", "renderResumeError", "s.resume_error"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js lacks %s", want)
		}
	}
}
