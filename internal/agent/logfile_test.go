package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The files of the sessions that ended long ago are removed at startup; a
// file with a line cut by a crash loads up to that line.
func TestLoadLogs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string, age time.Duration) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return path
	}
	start := `{"start":{"type":"start","session":"S","cwd":"/w"},"time":%d}` + "\n"
	exit := `{"src":"agent","data":{"type":"exit","code":0,"error":""}}` + "\n"
	entry := `{"src":"claude","data":{"type":"system","subtype":"init"}}` + "\n"
	old := write("old.jsonl", fmt.Sprintf(start, 1)+entry+exit, 8*24*time.Hour)
	write("recent.jsonl", fmt.Sprintf(start, 3)+entry+exit, time.Hour)
	// Old, but claude ran when the agent ended: kept, and exited now.
	write("alive.jsonl", fmt.Sprintf(start, 2)+entry, 8*24*time.Hour)
	write("cut.jsonl", fmt.Sprintf(start, 4)+entry+`{"src":"claude","data":{"type":"assis`, time.Hour)
	write("garbage.jsonl", "not json\n", time.Hour)

	a := New(Config{Name: "a", LogDir: dir})
	if _, err := os.Stat(old); err == nil {
		t.Error("the file of a session that ended 8 days ago was kept")
	}
	if got, want := a.order, []string{"alive", "recent", "cut"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("sessions %v, want %v (by start time)", got, want)
	}
	for id, entries := range map[string]int{"alive": 2, "recent": 2, "cut": 2} {
		s := a.sessions[id]
		if len(s.log) != entries || !s.exited || s.meta.Cwd != "/w" {
			t.Errorf("session %s: %d entries, exited %v, cwd %q", id, len(s.log), s.exited, s.meta.Cwd)
		}
	}
	// The exit that the agent added is in the file: the next load is the same.
	b := New(Config{Name: "a", LogDir: dir})
	if len(b.sessions["alive"].log) != 2 {
		t.Errorf("after a second load, session alive has %d entries", len(b.sessions["alive"].log))
	}
}
