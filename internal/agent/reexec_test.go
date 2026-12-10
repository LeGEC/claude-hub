package agent

import (
	"strings"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// The readers of claude's output stop for an upgrade with an incomplete
// line in hand, and the line is whole in the log when they start again
// (as the next process image does, or this one if the exec fails).
func TestParkKeepsIncompleteLine(t *testing.T) {
	// A claude that writes one line in two parts; its arguments go to $0...
	script := `printf '{"n":1}\n{"part":'; sleep 0.5; printf '"two"}\n'; exec sleep 30`
	a := New(Config{Name: "a", Claude: []string{"sh", "-c", script}})
	defer a.Close()
	a.start(wire.Frame{Type: wire.Start, Session: "s", Cwd: t.TempDir()})
	s := a.sessions["s"]
	logged := func() []string {
		a.mu.Lock()
		defer a.mu.Unlock()
		var out []string
		for _, e := range s.log {
			out = append(out, string(e.data))
		}
		return out
	}
	for deadline := time.Now().Add(5 * time.Second); len(logged()) < 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the first line never came: %q", logged())
		}
	}
	time.Sleep(100 * time.Millisecond) // the first part of the second line is in the pipe or in the reader

	a.park()
	a.mu.Lock()
	partial, entries, exited := string(s.partial), len(s.log), s.exited
	a.mu.Unlock()
	if partial != `{"part":` || entries != 1 || exited {
		t.Fatalf("parked with partial %q, %d entries, exited %v; want the first part, 1 entry, running", partial, entries, exited)
	}

	a.mu.Lock()
	a.unparkLocked()
	a.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); len(logged()) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the second line never came: %q", logged())
		}
	}
	if got := logged(); got[1] != `{"part":"two"}` || strings.Contains(strings.Join(got, ""), "agent_text") {
		t.Errorf("log after the park: %q", got)
	}
}
