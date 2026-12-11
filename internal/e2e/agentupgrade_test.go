package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"claude-hub/internal/build"
	"claude-hub/internal/cli"
)

// copyBinary writes the test binary to path, with extra bytes at its end:
// the same program, another build.
func copyBinary(t *testing.T, path, extra string) string {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	// A new file under the name, as a build does: the old one may run.
	tmp := path + ".new"
	if err := os.WriteFile(tmp, append(data, extra...), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	hash, err := build.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func (e *env) agentBuild(name string) string {
	e.t.Helper()
	var agents []struct{ Name, Build string }
	e.call("GET", "/api/agents", nil, &agents)
	for _, a := range agents {
		if a.Name == name {
			return a.Build
		}
	}
	e.t.Fatalf("agent %q is not connected", name)
	return ""
}

func readPID(t *testing.T, file string) int {
	t.Helper()
	text, _ := os.ReadFile(file)
	var pid int
	if _, err := fmt.Sscan(string(text), &pid); err != nil {
		t.Fatalf("pid in %s: %q", file, text)
	}
	return pid
}

// hubBuild returns the build of the hub of the test: the test binary.
func hubBuild(t *testing.T) (sum string) {
	t.Helper()
	sum, err := build.SumFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// sentBinaries lists the binaries that a hub sent to the agent of dir.
func sentBinaries(dir string) []string {
	files, _ := filepath.Glob(filepath.Join(dir, "bin", "claude-hub-*"))
	return files
}

// AC27: an agent of another build becomes the hub's build in place: same
// process, same claude, and the log continues.
// AC28: the hub sends its binary when the agent does not have it.
func TestAgentUpgradeInPlace(t *testing.T) {
	e := newEnv(t)
	dir, _ := stateDir(t, "box")
	bin := filepath.Join(dir, "claude-hub")
	old := copyBinary(t, bin, "\nan older build\n")
	want := hubBuild(t)
	pidFile := filepath.Join(dir, "claude.pid")
	agent := e.startAgentBinary(bin, dir, "box", "unix:"+e.sock, selfUpgrade, "FAKE_CLAUDE_PID="+pidFile)
	if got := e.agentBuild("box"); got != old || old == build.Short(want) {
		t.Fatalf("build of the agent: %s, want %s (the hub has %s)", got, old, build.Short(want))
	}
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")
	s.waitFor(`"type":"result"`)
	claudePID := readPID(t, pidFile)

	// The file at the agent's path is the old build: the hub sends its own.
	t.Setenv("CLAUDE_HUB_TOKEN", e.token)
	if code := cli.Main([]string{"upgrade", "--hub", e.srv.URL, "--agent", "box"}); code != 0 {
		t.Fatalf("claude-hub upgrade --agent: exit code %d", code)
	}
	if got := e.agentBuild("box"); got != build.Short(want) {
		t.Fatalf("build of the agent after the upgrade: %s, want the hub's, %s", got, build.Short(want))
	}
	sent := sentBinaries(dir)
	if len(sent) != 1 || filepath.Base(sent[0]) != "claude-hub-"+build.Short(want) {
		t.Fatalf("binaries that the hub sent: %v", sent)
	}
	if got, _ := build.SumFile(sent[0]); got != want {
		t.Errorf("the binary that the hub sent has hash %s, want %s", got, want)
	}
	if st, err := os.Stat(sent[0]); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("mode of the binary that the hub sent: %v, %v", st, err)
	}
	if err := agent.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the agent process ended: %v", err)
	}
	if got := readPID(t, pidFile); got != claudePID || syscall.Kill(claudePID, 0) != nil {
		t.Fatalf("claude: pid %d, was %d; runs = %v", got, claudePID, syscall.Kill(claudePID, 0) == nil)
	}
	e.waitState(id, "idle")
	e.send(id, "after")
	s.waitFor("echo: after")
	last := s.waitFor(`"type":"result"`)
	// init; then twice: user, assistant, result.
	if last.Seq != 7 {
		t.Errorf("last seq = %d, want 7 (lost or doubled entries)", last.Seq)
	}

	// A second upgrade: the agent has the binary, and the restored pipes
	// still take a read deadline.
	e.call("POST", "/api/agents/box/upgrade", nil, nil)
	e.send(id, "twice")
	s.waitFor("echo: twice")
	if got := readPID(t, pidFile); got != claudePID {
		t.Errorf("claude was started again: pid %d, was %d", got, claudePID)
	}
	if got := sentBinaries(dir); len(got) != 1 {
		t.Errorf("binaries after the second upgrade: %v", got)
	}
}

// AC28: an agent whose own path holds the hub's build (a build in place)
// takes that file: nothing is sent.
// selfUpgrade is the agent option that allows an upgrade in place.
var selfUpgrade = []string{"--allow-self-upgrade"}

// An agent without --allow-self-upgrade: the hub reports it, refuses to
// upgrade it, and the agent keeps its build and its sessions.
func TestAgentUpgradeNeedsFlag(t *testing.T) {
	e := newEnv(t)
	dir, _ := stateDir(t, "box")
	bin := filepath.Join(dir, "claude-hub")
	old := copyBinary(t, bin, "\nan older build\n")
	e.startAgentBinary(bin, dir, "box", "unix:"+e.sock, nil)
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)

	var agents []struct {
		Name       string
		Upgradable bool
	}
	e.call("GET", "/api/agents", nil, &agents)
	if len(agents) != 1 || agents[0].Upgradable {
		t.Fatalf("agents: %+v, want box, not upgradable", agents)
	}
	resp := e.request("POST", "/api/agents/box/upgrade", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "--allow-self-upgrade") {
		t.Fatalf("upgrade: %d %s, want 409 that names --allow-self-upgrade", resp.StatusCode, body)
	}
	if got := e.agentBuild("box"); got != old {
		t.Errorf("build after the refusal: %s, want %s", got, old)
	}
	if sent := sentBinaries(dir); len(sent) != 0 {
		t.Errorf("the hub sent a binary: %v", sent)
	}
	e.send(id, "still here")
	s.waitFor("echo: still here")
}

func TestAgentUpgradeFromOwnPath(t *testing.T) {
	e := newEnv(t)
	dir, _ := stateDir(t, "box")
	bin := filepath.Join(dir, "claude-hub")
	copyBinary(t, bin, "\nan older build\n")
	e.startAgentBinary(bin, dir, "box", "unix:"+e.sock, selfUpgrade)
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)

	want := hubBuild(t)
	if got := copyBinary(t, bin, ""); got != build.Short(want) { // the build in place
		t.Fatalf("copy of the test binary: build %s, want %s", got, build.Short(want))
	}
	var r struct{ Build string }
	e.call("POST", "/api/agents/box/upgrade", nil, &r)
	if r.Build != build.Short(want) || e.agentBuild("box") != r.Build {
		t.Fatalf("build after the upgrade: %s (agent: %s), want %s", r.Build, e.agentBuild("box"), build.Short(want))
	}
	if sent := sentBinaries(dir); len(sent) != 0 {
		t.Errorf("the hub sent a binary that the agent had: %v", sent)
	}
	e.send(id, "after")
	s.waitFor("echo: after")
}

// AC27: a detached agent upgrades in place: the daemon keeps its process
// and its socket, and the hub attaches again.
func TestDetachedAgentUpgrade(t *testing.T) {
	hubDir := t.TempDir()
	dir, sock := stateDir(t, "box")
	t.Cleanup(func() { stopDaemon(sock) })
	bin := filepath.Join(dir, "claude-hub")
	old := copyBinary(t, bin, "\nan older build\n")
	want := build.Short(hubBuild(t))
	script := filepath.Join(dir, "launch.sh")
	text := fmt.Sprintf("#!/bin/sh\n%s=cli exec %s %s --claude '%s'\n", roleEnv, bin,
		strings.Join(detachedArgs(dir, "box", selfUpgrade...), " "), strings.Join(fakeClaudeCmd(), " "))
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	a := startHub(t, hubDir, "tok", "--http", "127.0.0.1:0", "--launch", "box="+script)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.waitAgent("box")
	if got := e.agentBuild("box"); got != old || old == want {
		t.Fatalf("build of the agent: %s, want %s (the hub has %s)", got, old, want)
	}
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")

	t.Setenv("XDG_RUNTIME_DIR", hubDir)
	if code := cli.Main([]string{"upgrade", "--agent", "box"}); code != 0 {
		t.Fatalf("claude-hub upgrade --agent: exit code %d", code)
	}
	if got := e.agentBuild("box"); got != want {
		t.Fatalf("build of the agent after the upgrade: %s, want %s", got, want)
	}
	logText, _ := os.ReadFile(filepath.Join(dir, "agent-box.log"))
	if strings.Count(string(logText), "listening on") != 2 || !strings.Contains(string(logText), "continues 1 session(s), 1 with a running claude") {
		t.Errorf("daemon log:\n%s", logText)
	}
	var pids [2]int
	for _, line := range strings.Split(strings.TrimSpace(string(logText)), "\n") {
		if j := strings.Index(line, "(pid "); j >= 0 && strings.Contains(line, "listening on") {
			var pid int
			_, _ = fmt.Sscanf(line[j:], "(pid %d)", &pid)
			pids[0], pids[1] = pids[1], pid
		}
	}
	if pids[0] != pids[1] || pids[0] == 0 {
		t.Errorf("the daemon changed its process: %v", pids)
	}
	s = e.events(id)
	s.waitFor("echo: before")
	e.send(id, "after")
	s.waitFor("echo: after")
}

// AC29: a session moves to another agent, which resumes the Claude session.
func TestMoveSession(t *testing.T) {
	e := newEnv(t)
	args := filepath.Join(t.TempDir(), "args")
	e.runAgent("old", fakeClaudeCmd())
	e.runAgent("new", fakeClaudeCmd("FAKE_CLAUDE_ARGS="+args))
	cwd := t.TempDir()
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": "old", "cwd": cwd}, &r)
	s := e.events(r.ID)
	s.waitFor(`"subtype":"init"`)
	e.send(r.ID, "before")
	s.waitFor("echo: before")

	var moved struct{ ID string }
	e.call("POST", "/api/sessions/"+r.ID+"/move", map[string]any{"agent": "new"}, &moved)
	if moved.ID == "" || moved.ID == r.ID {
		t.Fatalf("moved session id %q", moved.ID)
	}
	e.waitState(r.ID, "exited")
	s = e.events(moved.ID)
	if en := s.waitFor(`"subtype":"init"`); !strings.Contains(string(en.Data), cwd) {
		t.Errorf("the moved session runs in %s, want %s", en.Data, cwd)
	}
	got, _ := os.ReadFile(args)
	if !strings.Contains(string(got), "--resume\nfake-sess") {
		t.Errorf("claude of the moved session: args %q, want --resume fake-sess", got)
	}
	var sessions []struct{ ID, Agent string }
	e.call("GET", "/api/sessions", nil, &sessions)
	for _, se := range sessions {
		if se.ID == moved.ID && se.Agent != "new" {
			t.Errorf("the moved session is on agent %q", se.Agent)
		}
	}
	e.send(moved.ID, "after")
	s.waitFor("echo: after")

	// Nothing to resume: claude did not start.
	e.runAgent("broken", []string{"/nonexistent/claude"})
	e.call("POST", "/api/sessions", map[string]any{"agent": "broken", "cwd": cwd}, &r)
	e.waitState(r.ID, "exited")
	for path, want := range map[string]int{
		"/api/sessions/" + r.ID + "/move": 409,
		"/api/sessions/nope/move":         404,
	} {
		resp := e.request("POST", path, map[string]any{"agent": "new"})
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("POST %s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// AC30: an agent that starts again with the same state directory announces
// the sessions of the previous process, exited, with their logs.
func TestLogsOutliveAgent(t *testing.T) {
	e := newEnv(t)
	dir, _ := stateDir(t, "box")
	agent := e.startAgentBinary(os.Args[0], dir, "box", "unix:"+e.sock, nil)
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")
	s.waitFor(`"type":"result"`)

	_ = agent.Process.Kill()
	_, _ = agent.Process.Wait()
	e.waitState(id, "disconnected")
	// A new hub too: nothing is left but the files.
	e.ln.Close()
	e.hub.Close()
	e.srv.CloseClientConnections()
	e.srv.Close()
	e2 := newEnv(t)
	e2.startAgentBinary(os.Args[0], dir, "box", "unix:"+e2.sock, nil)
	e2.waitState(id, "exited")
	s = e2.events(id)
	if en := s.waitFor(`"subtype":"init"`); en.Seq != 1 {
		t.Errorf("first entry has seq %d", en.Seq)
	}
	s.waitFor("echo: before")
	if en := s.waitFor("the agent restarted"); en.Src != "agent" || en.Seq != 5 {
		t.Errorf("exit entry: %+v, want src agent and seq 5", en)
	}
	var sessions []struct {
		ID              string
		ClaudeSessionID string `json:"claude_session_id"`
	}
	e2.call("GET", "/api/sessions", nil, &sessions)
	if len(sessions) != 1 || sessions[0].ClaudeSessionID != "fake-sess" {
		t.Errorf("sessions of the new hub: %+v", sessions)
	}

	// A state directory that cannot be written: memory only, and it works.
	ro, _ := stateDir(t, "ro")
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	e2.startAgentBinary(os.Args[0], ro, "ro", "unix:"+e2.sock, nil)
	id = e2.startSession("ro")
	s = e2.events(id)
	e2.send(id, "no files")
	s.waitFor("echo: no files")
}
