package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"claude-hub/internal/agent"
	"claude-hub/internal/cli"
	"claude-hub/internal/wire"
)

// stateDir returns a short state directory for a detached agent (a unix
// socket path is limited to about 100 bytes) and the daemon's socket.
func stateDir(t *testing.T, name string) (dir, sock string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "d")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir, filepath.Join(dir, "agent-"+name+".sock")
}

// stopDaemon ends the daemon on sock, if one runs, and waits for its end.
func stopDaemon(sock string) {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return
	}
	defer c.Close()
	conn := wire.NewConn(c, c, c)
	if _, err := conn.Recv(); err != nil {
		return
	}
	_ = conn.Send(wire.Frame{Type: wire.Welcome})
	_ = conn.Send(wire.Frame{Type: wire.Shutdown})
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.Copy(io.Discard, c)
}

// daemonRuns reports whether a daemon accepts on sock.
func daemonRuns(sock string) bool {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// detachedArgs is the command line of a detached agent with the fake claude.
func detachedArgs(dir, name string, extra ...string) []string {
	return append([]string{"agent", "--hub", "stdio", "--name", name, "--state-dir", dir}, extra...)
}

// launchScript writes a script that runs a detached agent, for --launch
// (which splits its command on spaces), and returns it with the daemon's
// socket. The daemon is stopped at the end of the test.
func launchScript(t *testing.T, name string, extra ...string) (script, sock string) {
	t.Helper()
	dir, sock := stateDir(t, name)
	t.Cleanup(func() { stopDaemon(sock) })
	script = filepath.Join(dir, "launch.sh")
	args := detachedArgs(dir, name, extra...)
	text := fmt.Sprintf("#!/bin/sh\n%s=cli exec %s %s --claude '%s'\n", roleEnv, os.Args[0], strings.Join(args, " "),
		strings.Join(fakeClaudeCmd(), " "))
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, sock
}

// attachProc is an attach process: the test plays the hub on its stdio.
type attachProc struct {
	cmd    *exec.Cmd
	conn   *wire.Conn
	exited chan struct{}
}

func startAttach(t *testing.T, dir, name string, extra ...string) *attachProc {
	t.Helper()
	args := append(detachedArgs(dir, name, extra...), "--claude", strings.Join(fakeClaudeCmd(), " "))
	p := &attachProc{cmd: exec.Command(os.Args[0], args...), exited: make(chan struct{})}
	p.cmd.Env = append(os.Environ(), roleEnv+"=cli")
	p.cmd.Stderr = os.Stderr
	stdin, err := p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p.conn = wire.NewConn(stdout, stdin, stdin)
	t.Cleanup(func() { _ = p.cmd.Process.Kill(); <-p.exited })
	return p
}

// wait reaps the process. Call it when the test reads no more of its output.
func (p *attachProc) wait() {
	go func() { _ = p.cmd.Wait(); close(p.exited) }()
}

// recv reads frames until one has the type and contains sub.
func (p *attachProc) recv(t *testing.T, typ, sub string) wire.Frame {
	t.Helper()
	for {
		f, err := p.conn.Recv()
		if err != nil {
			t.Fatalf("waiting for a %s frame with %q: %v", typ, sub, err)
		}
		if f.Type == typ && strings.Contains(string(f.Data), sub) {
			return f
		}
	}
}

// waitNoAgent waits until the hub has no connection of the agent.
func (e *env) waitNoAgent(name string) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var agents []struct{ Name string }
		e.call("GET", "/api/agents", nil, &agents)
		gone := true
		for _, a := range agents {
			gone = gone && a.Name != name
		}
		if gone {
			return
		}
	}
	e.t.Fatalf("agent %q is still connected", name)
}

// AC18: the sessions of a launched agent survive a handoff, and a hub that
// was killed: the next hub attaches to the agent again, from the
// launched-agents file.
func TestLaunchedAgentSurvivesHub(t *testing.T) {
	dir := t.TempDir()
	script, _ := launchScript(t, "box")
	args := []string{"--http", "127.0.0.1:0"}
	a := startHub(t, dir, "tok", append(args, "--launch", "box="+script)...)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.waitAgent("box")
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")

	// Handoff: the second hub has no --launch.
	b := startHub(t, dir, "", args...)
	if err := a.waitExit(); err != nil {
		t.Fatalf("first hub: %v", err)
	}
	if url := b.waitServing(); url != e.base {
		t.Fatalf("second hub serves %s, want %s", url, e.base)
	}
	e.waitAgent("box")
	s = e.events(id)
	if en := s.waitFor(`"subtype":"init"`); en.Seq != 1 {
		t.Errorf("first replayed entry has seq %d", en.Seq)
	}
	s.waitFor("echo: before")
	e.send(id, "after handoff")
	s.waitFor("echo: after handoff")

	// Crash: nothing is handed over.
	_ = b.cmd.Process.Kill()
	_ = b.waitExit()
	c := startHub(t, dir, "tok", args...)
	e.base = c.waitServing()
	e.waitAgent("box")
	s = e.events(id)
	s.waitFor("echo: after handoff")
	e.send(id, "after crash")
	s.waitFor("echo: after crash")
}

// AC19: attach processes that start together start one daemon, and the
// last one to connect replaces the others.
func TestAttachStartsOneDaemon(t *testing.T) {
	dir, sock := stateDir(t, "box")
	t.Cleanup(func() { stopDaemon(sock) })
	const n = 4
	hello := make(chan *attachProc, n)
	for range n {
		p := startAttach(t, dir, "box")
		go func() {
			f, err := p.conn.Recv()
			p.wait()
			if err == nil && f.Type == wire.Hello {
				hello <- p
			}
		}()
	}
	// The replaced ones exit; one stays, and it is served.
	deadline := time.After(15 * time.Second)
	var alive *attachProc
	for alive == nil {
		select {
		case p := <-hello:
			select {
			case <-p.exited:
			case <-time.After(500 * time.Millisecond):
				alive = p
			}
		case <-deadline:
			t.Fatal("no attach process stays connected")
		}
	}
	if err := alive.conn.Send(wire.Frame{Type: wire.Welcome}); err != nil {
		t.Fatal(err)
	}
	if err := alive.conn.Send(wire.Frame{Type: wire.Start, Session: "s1", Cwd: dir}); err != nil {
		t.Fatal(err)
	}
	// Nobody reads alive's stdout from here: the log tells.
	logText := func() string { b, _ := os.ReadFile(filepath.Join(dir, "agent-box.log")); return string(b) }
	if got := strings.Count(logText(), "listening on"); got != 1 {
		t.Errorf("%d daemons started, want 1:\n%s", got, logText())
	}

	// A new attach replaces the one that stays.
	p := startAttach(t, dir, "box")
	if f, err := p.conn.Recv(); err != nil || f.Type != wire.Hello || f.Version != wire.Version || f.Build == "" {
		t.Fatalf("hello of the second attach: %+v, %v", f, err)
	}
	select {
	case <-alive.exited:
	case <-time.After(10 * time.Second):
		t.Error("the first attach process still runs after a second one connected")
	}
	p.wait()
}

// AC20: with no hub for the orphan delay, the daemon kills its Claude
// processes and exits. A hub that attaches in time keeps it.
func TestOrphanTimeout(t *testing.T) {
	dir, sock := stateDir(t, "box")
	t.Cleanup(func() { stopDaemon(sock) })
	pidFile := filepath.Join(dir, "claude.pid")
	t.Setenv("FAKE_CLAUDE_PID", pidFile)
	const delay = 600 * time.Millisecond
	attach := func() *attachProc {
		p := startAttach(t, dir, "box", "--orphan-timeout", delay.String())
		if f, err := p.conn.Recv(); err != nil || f.Type != wire.Hello {
			t.Fatalf("hello: %+v, %v", f, err)
		}
		_ = p.conn.Send(wire.Frame{Type: wire.Welcome})
		return p
	}
	p := attach()
	_ = p.conn.Send(wire.Frame{Type: wire.Start, Session: "s1", Cwd: dir})
	p.recv(t, wire.Event, `"subtype":"init"`)
	pidText, _ := os.ReadFile(pidFile)
	var pid int
	if _, err := fmt.Sscan(string(pidText), &pid); err != nil {
		t.Fatalf("pid of the fake claude: %q", pidText)
	}

	// Detached, then attached again within the delay, and for longer than it.
	_ = p.conn.Close()
	p.wait()
	time.Sleep(delay / 3)
	p = attach()
	time.Sleep(2 * delay)
	_ = p.conn.Send(wire.Frame{Type: wire.Input, Session: "s1",
		Data: []byte(`{"type":"user","message":{"role":"user","content":"still here"}}`)})
	p.recv(t, wire.Event, "echo: still here")

	_ = p.conn.Close()
	p.wait()
	for deadline := time.Now().Add(10 * time.Second); daemonRuns(sock) || syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after the orphan delay: daemon runs = %v, claude runs = %v", daemonRuns(sock), syscall.Kill(pid, 0) == nil)
		}
	}
}

// AC20: the orphan delay also ends an agent that connects out.
func TestOrphanTimeoutNoHub(t *testing.T) {
	a := agent.New(agent.Config{Name: "lonely", OrphanTimeout: 100 * time.Millisecond})
	done := make(chan error, 1)
	go func() {
		done <- a.Run(context.Background(), func() (*wire.Conn, error) { return nil, os.ErrNotExist })
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent still runs with no hub")
	}
}

// AC21: `claude-hub vk --stop` ends the agent and its sessions, and the next
// hub does not start it again.
func TestStopAgent(t *testing.T) {
	dir := t.TempDir()
	script, sock := launchScript(t, "box")
	args := []string{"--http", "127.0.0.1:0"}
	a := startHub(t, dir, "tok", append(args, "--launch", "box="+script)...)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.waitAgent("box")
	id := e.startSession("box")
	e.events(id).waitFor(`"subtype":"init"`)
	if data, _ := os.ReadFile(filepath.Join(dir, "claude-hub.launched.json")); !strings.Contains(string(data), `"box"`) {
		t.Fatalf("launched-agents file: %q", data)
	}

	t.Setenv("XDG_RUNTIME_DIR", dir) // where `claude-hub vk` finds the hub
	if code := cli.Main([]string{"vk", "--stop", "box"}); code != 0 {
		t.Fatalf("claude-hub vk --stop: exit code %d", code)
	}
	e.waitState(id, "exited")
	for deadline := time.Now().Add(10 * time.Second); daemonRuns(sock); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the daemon still runs")
		}
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "claude-hub.launched.json")); strings.Contains(string(data), `"box"`) {
		t.Errorf("launched-agents file after the stop: %q", data)
	}
	e.waitNoAgent("box")
	if code := cli.Main([]string{"vk", "--stop", "box"}); code != 1 {
		t.Errorf("stop of an unknown agent: exit code %d, want 1", code)
	}

	b := startHub(t, dir, "", args...)
	if err := a.waitExit(); err != nil {
		t.Fatalf("first hub: %v", err)
	}
	e.base = b.waitServing()
	time.Sleep(500 * time.Millisecond)
	var agents []any
	e.call("GET", "/api/agents", nil, &agents)
	if len(agents) != 0 || daemonRuns(sock) {
		t.Errorf("after the stop, the next hub has agents %v, daemon runs = %v", agents, daemonRuns(sock))
	}
}
