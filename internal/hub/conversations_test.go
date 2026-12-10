package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// versionAgent connects a fake agent that says the protocol version v.
func versionAgent(t *testing.T, h *Hub, name string, v int) *wire.Conn {
	t.Helper()
	c, err := fakeAgent(t, h, name, false)
	if err != nil {
		t.Fatal(err)
	}
	// The hub sends welcome before it registers the agent.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		h.mu.Lock()
		a := h.agents[name]
		if a != nil {
			a.version = v
		}
		h.mu.Unlock()
		if a != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent %s not registered", name)
		}
	}
	return c
}

// serveLists answers the list requests of the hub with list, or with errText.
func serveLists(c *wire.Conn, list []wire.Conversation, errText string) {
	go func() {
		for {
			f, err := c.Recv()
			if err != nil {
				return
			}
			if f.Type != wire.List {
				continue
			}
			data, _ := json.Marshal(list)
			_ = c.Send(wire.Frame{Type: wire.Conversations, Request: f.Request, Data: data, Error: errText})
		}
	}()
}

func TestConversations(t *testing.T) {
	old := listTimeout
	listTimeout = 200 * time.Millisecond
	t.Cleanup(func() { listTimeout = old })

	h := New(Config{Token: "tok"})
	a := versionAgent(t, h, "a", wire.Version)
	b := versionAgent(t, h, "b", wire.Version)
	oldAgent := versionAgent(t, h, "old", 3)
	versionAgent(t, h, "silent", wire.Version)
	failing := versionAgent(t, h, "failing", wire.Version)

	// The hub has seen two conversations in sessions: one that agent a
	// also lists, and one of the agent that cannot list.
	_ = a.Send(wire.Frame{Type: wire.Session, Session: "s1", Cwd: "/work"})
	event(a, "s1", 1, wire.SrcClaude, `{"type":"system","subtype":"init","session_id":"c-new"}`)
	event(a, "s1", 2, wire.SrcClaude, `{"type":"system","subtype":"session_title_changed","title":"named in the hub"}`)
	_ = oldAgent.Send(wire.Frame{Type: wire.Session, Session: "s2", Cwd: "/old"})
	event(oldAgent, "s2", 1, wire.SrcClaude, `{"type":"system","subtype":"init","session_id":"c-old"}`)
	event(oldAgent, "s2", 2, wire.SrcAgent, exitEvent)
	waitState(t, h, "s2", "exited")
	waitState(t, h, "s1", "idle")

	serveLists(a, []wire.Conversation{
		{ID: "c-older", Cwd: "/work", Prompt: "p1", Modified: "2026-01-01T00:00:00Z"},
		{ID: "c-new", Cwd: "/work", Title: "store title", Modified: "2026-03-01T00:00:00Z"},
	}, "")
	serveLists(b, []wire.Conversation{{ID: "c-b", Cwd: "/b", Modified: "2026-02-01T00:00:00Z"}}, "")
	serveLists(failing, nil, "no home directory")

	got := h.Conversations()
	type row struct{ agent, id, session, title string }
	var rows []row
	for _, c := range got.Conversations {
		rows = append(rows, row{c.Agent, c.ID, c.Session, c.Title})
	}
	want := []row{
		{"a", "c-new", "s1", "named in the hub"}, // the newest; the hub's session and name
		{"b", "c-b", "", ""},
		{"a", "c-older", "", ""},
		{"old", "c-old", "s2", ""}, // from the session only: no date, last
	}
	if len(rows) != len(want) {
		t.Fatalf("conversations %+v, want %+v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("conversation %d: %+v, want %+v", i, rows[i], want[i])
		}
	}
	if got.Conversations[3].Cwd != "/old" {
		t.Errorf("conversation of a session: cwd %q, want /old", got.Conversations[3].Cwd)
	}
	notes := map[string]string{}
	for _, n := range got.Skipped {
		notes[n.Agent] = n.Error
	}
	for agent, text := range map[string]string{"old": "protocol version 3", "silent": "did not answer", "failing": "no home directory"} {
		if !strings.Contains(notes[agent], text) {
			t.Errorf("note for agent %s: %q, want %q in it", agent, notes[agent], text)
		}
	}
	if len(notes) != 3 {
		t.Errorf("notes %+v, want 3", notes)
	}
}

// Claude does not know the conversation of a resume: the session says so.
func TestResumeError(t *testing.T) {
	h := New(Config{Token: "tok"})
	c, err := fakeAgent(t, h, "a", false)
	if err != nil {
		t.Fatal(err)
	}
	refusal := `{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"gone","errors":["No conversation found with session ID: gone"]}`
	id, err := h.StartSession(StartOptions{Agent: "a", Resume: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	recvStart(t, c)
	event(c, id, 1, wire.SrcClaude, refusal)
	event(c, id, 2, wire.SrcAgent, exitEvent)
	waitState(t, h, id, "exited")
	if got := sessionInfo(h, id); got.ResumeError != "No conversation found with session ID: gone" || got.Resume != "gone" || got.ClaudeSessionID != "" {
		t.Errorf("session %+v, want the resume error", got)
	}

	// An error of a turn, in a session that Claude did resume, is not one.
	id, _ = h.StartSession(StartOptions{Agent: "a", Resume: "known"})
	recvStart(t, c)
	event(c, id, 1, wire.SrcClaude, `{"type":"system","subtype":"init","session_id":"known"}`)
	event(c, id, 2, wire.SrcClaude, refusal)
	waitState(t, h, id, "idle")
	// The same error in a session with no resume neither.
	plain, _ := h.StartSession(StartOptions{Agent: "a"})
	recvStart(t, c)
	event(c, plain, 1, wire.SrcClaude, refusal)
	event(c, plain, 2, wire.SrcAgent, exitEvent)
	waitState(t, h, plain, "exited")
	for _, s := range []string{id, plain} {
		if got := sessionInfo(h, s).ResumeError; got != "" {
			t.Errorf("session %s: resume error %q, want none", s, got)
		}
	}
}
