package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type historyAnswer struct {
	Conversations []struct {
		Agent, ID, Cwd, Title, Prompt, Modified, Session string
	}
	Skipped []struct{ Agent, Error string }
}

// AC32: the hub lists the conversations of Claude's store of each agent,
// with the agent's name, and a conversation of the list is resumed with a
// plain start.
func TestConversationHistory(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	cwd := t.TempDir()
	file := filepath.Join(store, "projects", "-some-project", "past-conversation.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"type":"user","cwd":"` + cwd + `","message":{"role":"user","content":"what was asked first"}}` + "\n" +
		`{"type":"custom-title","customTitle":"a past talk"}` + "\n"
	if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	e := newEnv(t)
	args := filepath.Join(t.TempDir(), "args")
	e.runAgent("host", fakeClaudeCmd("FAKE_CLAUDE_ARGS="+args))
	var h historyAnswer
	e.call("GET", "/api/conversations", nil, &h)
	if len(h.Conversations) != 1 || len(h.Skipped) != 0 {
		t.Fatalf("history %+v, want one conversation and no note", h)
	}
	c := h.Conversations[0]
	if c.Agent != "host" || c.ID != "past-conversation" || c.Cwd != cwd || c.Title != "a past talk" ||
		c.Prompt != "what was asked first" || c.Modified == "" || c.Session != "" {
		t.Errorf("conversation %+v", c)
	}

	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": c.Agent, "cwd": c.Cwd, "resume": c.ID}, &r)
	s := e.events(r.ID)
	if en := s.waitFor(`"subtype":"init"`); !strings.Contains(string(en.Data), cwd) {
		t.Errorf("the session runs in %s, want %s", en.Data, cwd)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "--resume\npast-conversation") {
		t.Errorf("claude args %q, want --resume past-conversation", got)
	}
	// The conversation of that session (the fake claude names it
	// fake-sess) is in the history too, with the session.
	e.call("GET", "/api/conversations", nil, &h)
	found := false
	for _, c := range h.Conversations {
		if c.Agent == "host" && c.ID == "fake-sess" && c.Session == r.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("history %+v, want fake-sess with session %s", h.Conversations, r.ID)
	}
}

// AC33: a resume that goes to a Claude that does not know the conversation
// ends the session at once, and the session carries Claude's answer.
func TestResumeUnknownConversation(t *testing.T) {
	// As the real claude does: an error result on stdout, then status 1.
	script := filepath.Join(t.TempDir(), "claude")
	body := "#!/bin/sh\n" +
		`echo '{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: elsewhere"]}'` + "\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.runAgent("stranger", []string{script})
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": "stranger", "resume": "elsewhere"}, &r)
	e.waitState(r.ID, "exited")
	var sessions []struct {
		ID, Agent, Resume string
		ResumeError       string `json:"resume_error"`
		ClaudeSessionID   string `json:"claude_session_id"`
	}
	e.call("GET", "/api/sessions", nil, &sessions)
	if len(sessions) != 1 || sessions[0].ResumeError != "No conversation found with session ID: elsewhere" ||
		sessions[0].Resume != "elsewhere" || sessions[0].Agent != "stranger" || sessions[0].ClaudeSessionID != "" {
		t.Errorf("sessions %+v, want the resume error of claude", sessions)
	}
}
