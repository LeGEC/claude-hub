package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// A wrapper (such as a bwrap sandbox) can start claude, then exit first:
// claude keeps stdout open. The agent reaps the wrapper at once (no zombie
// while the session runs), and a stop kills claude too.
func TestWrapperExitsFirst(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The wrapper: claude (a sleep) in the background, then the wrapper exits.
	script := `sleep 60 & echo $! > "$PID_FILE"; echo '{"n":1}'`
	t.Setenv("PID_FILE", pidFile)
	a := New(Config{Name: "a", Claude: []string{"sh", "-c", script}})
	defer a.Close()
	a.start(wire.Frame{Type: wire.Start, Session: "s", Cwd: t.TempDir()})
	s := a.sessions["s"]

	select {
	case <-s.waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the wrapper was not reaped")
	}
	if state := procState(s.proc.Pid); state != "" {
		t.Fatalf("the wrapper is still there, state %q", state)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	a.mu.Lock()
	exited := s.exited
	a.mu.Unlock()
	if exited || child <= 0 || syscall.Kill(child, 0) != nil {
		t.Fatalf("exited %v with claude (pid %d) running: the session must go on", exited, child)
	}

	a.mu.Lock()
	s.kill() // as a stop frame does
	a.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		a.mu.Lock()
		exited = s.exited
		a.mu.Unlock()
		if exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stop did not end the session: claude (pid %d) in state %q", child, procState(child))
		}
	}
}

// procState returns the state letter of a process (Z: a zombie), or "" if
// there is no such process.
func procState(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	return f[0]
}

// A process that left claude's process group (setsid, as bwrap
// --new-session does) survives the kill and keeps stdout open: the session
// still ends, within killGrace, and Close (the shutdown) returns.
func TestKillWithEscapedProcess(t *testing.T) {
	old := killGrace
	killGrace = 200 * time.Millisecond
	t.Cleanup(func() { killGrace = old })
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("PID_FILE", pidFile)
	// setsid -f forks a process of a new session, with this stdout.
	script := `setsid -f sh -c 'echo $$ > "$PID_FILE"; exec sleep 60'; echo '{"n":1}'; exec sleep 60`
	a := New(Config{Name: "a", Claude: []string{"sh", "-c", script}})
	a.start(wire.Frame{Type: wire.Start, Session: "s", Cwd: t.TempDir()})
	var escaped int
	for deadline := time.Now().Add(5 * time.Second); escaped <= 0; time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		escaped, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		if time.Now().After(deadline) {
			t.Fatal("the escaped process did not start")
		}
	}
	t.Cleanup(func() { _ = syscall.Kill(escaped, syscall.SIGKILL) })

	closed := make(chan struct{})
	go func() { a.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("Close did not return; the escaped process (pid %d) holds stdout", escaped)
	}
	if syscall.Kill(escaped, 0) != nil {
		t.Fatal("the escaped process is gone: the test does not test the escape")
	}
	s := a.sessions["s"]
	last := s.log[len(s.log)-1]
	if !s.exited || last.src != wire.SrcAgent || !strings.Contains(string(last.data), "output stayed open") {
		t.Errorf("exited %v, last entry %s %s", s.exited, last.src, last.data)
	}
	if state := procState(s.proc.Pid); state != "" {
		t.Errorf("claude is still there, state %q", state)
	}
}
