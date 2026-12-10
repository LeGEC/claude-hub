package e2e

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/agent"
	"claude-hub/internal/hub"
)

// AC31: the resume call starts a session that continues an ended one, and
// the link between the two outlives the hub.
func TestResumeSession(t *testing.T) {
	old := agent.RetryDelay
	agent.RetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { agent.RetryDelay = old })

	e := newEnv(t)
	args := filepath.Join(t.TempDir(), "args")
	e.runAgent("host", fakeClaudeCmd("FAKE_CLAUDE_ARGS="+args))
	cwd := t.TempDir()
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": "host", "cwd": cwd}, &r)
	s := e.events(r.ID)
	s.waitFor(`"subtype":"init"`)
	e.send(r.ID, "before")
	s.waitFor("echo: before")

	// A session that runs is not resumed.
	resp := e.request("POST", "/api/sessions/"+r.ID+"/resume", nil)
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Errorf("resume of a running session: status %d, want 409", resp.StatusCode)
	}
	resp = e.request("POST", "/api/sessions/nope/resume", nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("resume of an unknown session: status %d, want 404", resp.StatusCode)
	}

	e.call("POST", "/api/sessions/"+r.ID+"/stop", nil, nil)
	e.waitState(r.ID, "exited")
	var resumed struct{ ID string }
	e.call("POST", "/api/sessions/"+r.ID+"/resume", nil, &resumed)
	if resumed.ID == "" || resumed.ID == r.ID {
		t.Fatalf("resumed session id %q", resumed.ID)
	}
	s = e.events(resumed.ID)
	if en := s.waitFor(`"subtype":"init"`); !strings.Contains(string(en.Data), cwd) {
		t.Errorf("the resumed session runs in %s, want %s", en.Data, cwd)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "--resume\nfake-sess") {
		t.Errorf("claude of the resumed session: args %q, want --resume fake-sess", got)
	}
	e.send(resumed.ID, "after")
	s.waitFor("echo: after")

	checkLink := func() {
		t.Helper()
		var sessions []struct{ ID, Agent, Resumes string }
		e.call("GET", "/api/sessions", nil, &sessions)
		for _, se := range sessions {
			if se.ID == resumed.ID {
				if se.Resumes != r.ID || se.Agent != "host" {
					t.Errorf("the resumed session: %+v, want resumes %s on agent host", se, r.ID)
				}
				return
			}
		}
		t.Errorf("no session %s in %+v", resumed.ID, sessions)
	}
	checkLink()

	// A new hub, with no state: the agent announces the link again.
	e.ln.Close()
	e.hub.Close()
	e.srv.CloseClientConnections()
	e.srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.hub = hub.New(hub.Config{Token: e.token, Context: ctx})
	e.srv = httptest.NewServer(e.hub.Handler())
	t.Cleanup(e.srv.Close)
	e.listen()
	e.waitAgent("host")
	e.waitState(resumed.ID, "idle")
	checkLink()
}
