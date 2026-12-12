// End-to-end tests: hub + agent + a fake claude that speaks stream-json.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/agent"
	"claude-hub/internal/cli"
	"claude-hub/internal/hub"
	"claude-hub/internal/wire"
)

const roleEnv = "CLAUDE_HUB_TEST_ROLE"

func TestMain(m *testing.M) {
	// No configuration file of the machine: XDG_CONFIG_HOME is a temporary
	// directory below, which the processes of the tests inherit.
	cli.SystemConfig = ""
	switch os.Getenv(roleEnv) {
	case "fakeclaude":
		os.Exit(fakeClaude())
	case "cli":
		if d, err := time.ParseDuration(os.Getenv("TEST_HANDOFF_READY")); err == nil {
			cli.HandoffReady = d
		}
		os.Exit(cli.Main(os.Args[1:]))
	case "badhub":
		os.Exit(badHub())
	}
	// Agents that the tests kill leave their temporary plugin directory.
	tmp, err := os.MkdirTemp("", "claude-hub-e2e-")
	if err != nil {
		panic(err)
	}
	os.Setenv("TMPDIR", tmp)
	os.Setenv("XDG_CACHE_HOME", tmp)  // the default state directory of the agents
	os.Setenv("XDG_CONFIG_HOME", tmp) // no configuration file of the user
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

// fakeClaude imitates `claude -p --input-format stream-json --output-format stream-json`.
// "tool:CMD" asks for a Bash permission; "ask:Q" asks the user the question Q;
// "sleep" blocks; anything else is echoed.
func fakeClaude() int {
	if p := os.Getenv("FAKE_CLAUDE_PID"); p != "" {
		_ = os.WriteFile(p, []byte(fmt.Sprint(os.Getpid())), 0o600)
	}
	if p := os.Getenv("FAKE_CLAUDE_ARGS"); p != "" {
		_ = os.WriteFile(p, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	out := json.NewEncoder(os.Stdout)
	cwd, _ := os.Getwd()
	_ = out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": "fake-sess", "cwd": cwd})
	in := bufio.NewScanner(os.Stdin)
	say := func(text string) {
		_ = out.Encode(map[string]any{"type": "assistant", "message": map[string]any{
			"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}})
		_ = out.Encode(map[string]any{"type": "result", "subtype": "success", "total_cost_usd": 0.01})
	}
	for in.Scan() {
		var msg struct {
			Type    string `json:"type"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if strings.Contains(in.Text(), `"subtype":"interrupt"`) {
			say("interrupted")
			continue
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || msg.Type != "user" {
			say("unexpected input: " + in.Text())
			continue
		}
		text := msg.Message.Content
		switch {
		case text == "garbage":
			_, _ = os.Stdout.WriteString("this is not JSON\n")
			say("after garbage")
		case text == "sleep":
			select {}
		case text == "wait": // the turn stays open until the next input (an interrupt)
			continue
		case strings.HasPrefix(text, "ask:"):
			q := text[4:]
			_ = out.Encode(map[string]any{"type": "control_request", "request_id": "ask-1", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "input": map[string]any{"questions": []any{
					map[string]any{"question": q, "header": "Test", "multiSelect": false, "options": []any{
						map[string]any{"label": "red", "description": "warm"}, map[string]any{"label": "blue", "description": "cold"}}}}}}})
			if !in.Scan() {
				return 1
			}
			var resp struct {
				Response struct {
					Response struct {
						Behavior     string `json:"behavior"`
						Message      string `json:"message"`
						UpdatedInput struct {
							Questions []any             `json:"questions"`
							Answers   map[string]string `json:"answers"`
						} `json:"updatedInput"`
					} `json:"response"`
				} `json:"response"`
			}
			_ = json.Unmarshal(in.Bytes(), &resp)
			r := resp.Response.Response
			if r.Behavior == "allow" {
				say(fmt.Sprintf("answer: %s (%d question)", r.UpdatedInput.Answers[q], len(r.UpdatedInput.Questions)))
			} else {
				say("no answer: " + r.Message)
			}
		case strings.HasPrefix(text, "tool:"):
			_ = out.Encode(map[string]any{"type": "control_request", "request_id": "req-1", "request": map[string]any{
				"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": text[5:]}}})
			if !in.Scan() {
				return 1
			}
			var resp struct {
				Type     string `json:"type"`
				Response struct {
					Subtype   string `json:"subtype"`
					RequestID string `json:"request_id"`
					Response  struct {
						Behavior     string `json:"behavior"`
						Message      string `json:"message"`
						UpdatedInput struct {
							Command string `json:"command"`
						} `json:"updatedInput"`
					} `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(in.Bytes(), &resp) != nil || resp.Type != "control_response" ||
				resp.Response.Subtype != "success" || resp.Response.RequestID != "req-1" {
				say("bad control_response: " + in.Text())
				continue
			}
			r := resp.Response.Response
			if r.Behavior == "allow" {
				say("allowed: " + r.UpdatedInput.Command)
			} else {
				say("denied: " + r.Message)
			}
		default:
			say("echo: " + text)
		}
	}
	return 0
}

// fakeClaudeCmd is the agent --claude command line that runs the fake claude.
func fakeClaudeCmd(extraEnv ...string) []string {
	return append(append([]string{"env", roleEnv + "=fakeclaude"}, extraEnv...), os.Args[0])
}

type env struct {
	t     *testing.T
	hub   *hub.Hub
	srv   *httptest.Server
	token string
	sock  string
	ln    net.Listener
	base  string // the hub URL, when the hub is not e.srv
	// client makes the requests (default: http.DefaultClient): an HTTPS
	// client that trusts the hub.
	client *http.Client
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, token: "test-token"}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.hub = hub.New(hub.Config{Token: e.token, Context: ctx})
	e.srv = httptest.NewServer(e.hub.Handler())
	t.Cleanup(e.srv.Close)
	e.sock = filepath.Join(t.TempDir(), "agents.sock")
	e.listen()
	return e
}

// listen serves the current hub on the agent socket.
func (e *env) listen() {
	e.t.Helper()
	_ = os.Remove(e.sock)
	ln, err := net.Listen("unix", e.sock)
	if err != nil {
		e.t.Fatal(err)
	}
	e.ln = ln
	e.t.Cleanup(func() { ln.Close() })
	go e.hub.ServeAgents(ln)
}

// runAgent runs an in-process agent connected to the hub unix socket.
// It connects again when the connection closes, as the agent command does.
func (e *env) runAgent(name string, claude []string) {
	e.t.Helper()
	sock := e.sock
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.t.Cleanup(func() { cancel(); <-done })
	a := agent.New(agent.Config{Name: name, Token: e.token, Claude: claude})
	go func() {
		defer close(done)
		_ = a.Run(ctx, func() (*wire.Conn, error) {
			c, err := net.Dial("unix", sock)
			if err != nil {
				return nil, err
			}
			return wire.NewConn(c, c, c), nil
		})
	}()
	e.waitAgent(name)
}

func (e *env) waitAgent(name string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var agents []struct{ Name string }
		e.call("GET", "/api/agents", nil, &agents)
		for _, a := range agents {
			if a.Name == name {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("agent %q never registered", name)
}

func (e *env) request(method, path string, body any) *http.Response {
	e.t.Helper()
	var r *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	base := e.base
	if base == "" {
		base = e.srv.URL
	}
	req, _ := http.NewRequest(method, base+path, r)
	req.Header.Set("Authorization", "Bearer "+e.token)
	client := e.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func (e *env) call(method, path string, body, out any) {
	e.t.Helper()
	resp := e.request(method, path, body)
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		e.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b.String())
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) startSession(agentName string) string {
	e.t.Helper()
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": agentName, "cwd": e.t.TempDir(), "model": "haiku"}, &r)
	return r.ID
}

type entry struct {
	Seq  int             `json:"seq"`
	Src  string          `json:"src"`
	Data json.RawMessage `json:"data"`
}

type stream struct {
	t  *testing.T
	ch chan entry
}

func (e *env) events(id string) *stream {
	e.t.Helper()
	resp := e.request("GET", "/api/sessions/"+id+"/events", nil)
	if resp.StatusCode != 200 {
		e.t.Fatalf("events: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		e.t.Fatalf("events content type %q", ct)
	}
	s := &stream{t: e.t, ch: make(chan entry, 100)}
	e.t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(s.ch)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var en entry
				if json.Unmarshal([]byte(d), &en) == nil {
					s.ch <- en
				}
			}
		}
	}()
	return s
}

// waitFor reads entries until one contains all the substrings.
func (s *stream) waitFor(subs ...string) entry {
	s.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case en, ok := <-s.ch:
			if !ok {
				s.t.Fatalf("stream closed while waiting for %q", subs)
			}
			all := true
			for _, sub := range subs {
				all = all && strings.Contains(string(en.Data), sub)
			}
			if all {
				return en
			}
		case <-timeout:
			s.t.Fatalf("timeout waiting for %q", subs)
		}
	}
}

func (e *env) waitState(id, want string) {
	e.t.Helper()
	var sessions []struct{ ID, State string }
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		e.call("GET", "/api/sessions", nil, &sessions)
		for _, s := range sessions {
			if s.ID == id && s.State == want {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("session %s never reached state %q: %+v", id, want, sessions)
}

func (e *env) send(id, text string) {
	e.t.Helper()
	e.call("POST", "/api/sessions/"+id+"/messages", map[string]any{"text": text}, nil)
}

// AC1: message and reply flow through hub, agent and claude; SSE shows both.
func TestMessageRoundTrip(t *testing.T) {
	e := newEnv(t)
	argsFile := filepath.Join(t.TempDir(), "args")
	e.runAgent("host", fakeClaudeCmd("FAKE_CLAUDE_ARGS="+argsFile))
	id := e.startSession("host")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "hello")
	s.waitFor(`"type":"user"`, "hello")
	s.waitFor(`"type":"assistant"`, "echo: hello")
	s.waitFor(`"type":"result"`)

	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"-p", "--permission-prompt-tool\nstdio", "--model\nhaiku"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("claude args %q lack %q", args, want)
		}
	}
	// AC12: the session loads the agent's plugin, with the render-html skill.
	_, plugin, _ := strings.Cut(string(args), "--plugin-dir\n")
	plugin, _, _ = strings.Cut(plugin, "\n")
	for _, f := range []string{".claude-plugin/plugin.json", "skills/render-html/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(plugin, f)); plugin == "" || err != nil {
			t.Errorf("plugin dir %q lacks %s: %v", plugin, f, err)
		}
	}
	var sessions []struct {
		ID              string `json:"id"`
		State           string `json:"state"`
		ClaudeSessionID string `json:"claude_session_id"`
	}
	e.call("GET", "/api/sessions", nil, &sessions)
	if len(sessions) != 1 || sessions[0].ID != id || sessions[0].ClaudeSessionID != "fake-sess" || sessions[0].State != "idle" {
		t.Errorf("sessions = %+v", sessions)
	}

	// A late subscriber gets the full log replayed.
	s2 := e.events(id)
	s2.waitFor("echo: hello")
}

// AC2: permission prompts reach the API; allow and deny reach claude.
func TestPermissionAllowDeny(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)

	e.send(id, "tool:ls -l")
	s.waitFor(`"can_use_tool"`, "req-1")
	e.call("POST", "/api/sessions/"+id+"/permissions/req-1", map[string]any{"allow": true}, nil)
	if en := s.waitFor(`"control_response"`, `"allow"`); en.Src != "input" {
		t.Errorf("answer entry src = %q", en.Src)
	}
	s.waitFor("allowed: ls -l")

	e.send(id, "tool:rm -rf /")
	s.waitFor(`"can_use_tool"`, "rm -rf")
	e.call("POST", "/api/sessions/"+id+"/permissions/req-1", map[string]any{"allow": false, "message": "no way"}, nil)
	s.waitFor("denied: no way")

	// An unknown (or already answered) request is refused.
	resp := e.request("POST", "/api/sessions/"+id+"/permissions/req-1", map[string]any{"allow": true})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("answer twice: status %d, want 404", resp.StatusCode)
	}
}

// AC11: a question of claude reaches the API, and the answers reach claude.
func TestQuestion(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)

	e.send(id, "ask:Which color?")
	en := s.waitFor(`"can_use_tool"`, "AskUserQuestion")
	e.waitState(id, "question")
	var req struct {
		Request struct {
			Input map[string]any `json:"input"`
		} `json:"request"`
	}
	if err := json.Unmarshal(en.Data, &req); err != nil {
		t.Fatal(err)
	}
	req.Request.Input["answers"] = map[string]string{"Which color?": "blue"}
	e.call("POST", "/api/sessions/"+id+"/permissions/ask-1", map[string]any{"allow": true, "updated_input": req.Request.Input}, nil)
	s.waitFor("answer: blue (1 question)")
	e.waitState(id, "idle")

	e.send(id, "ask:Again?")
	s.waitFor(`"can_use_tool"`, "Again?")
	e.call("POST", "/api/sessions/"+id+"/permissions/ask-1", map[string]any{"allow": false, "message": "skip it"}, nil)
	s.waitFor("no answer: skip it")
}

// AC13: a session can use another command than the agent's default, which
// the agents list shows.
func TestClaudePerSession(t *testing.T) {
	e := newEnv(t)
	e.runAgent("box", []string{"/nonexistent/claude", "--flag"})
	var agents []struct{ Name, Claude string }
	e.call("GET", "/api/agents", nil, &agents)
	if len(agents) != 1 || agents[0].Claude != "/nonexistent/claude --flag" {
		t.Errorf("agents = %+v", agents)
	}
	claude := strings.Join(fakeClaudeCmd(), " ")
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": "box", "cwd": t.TempDir(), "claude": claude}, &r)
	s := e.events(r.ID)
	e.send(r.ID, "custom")
	s.waitFor("echo: custom")
	var sessions []struct{ ID, Claude string }
	e.call("GET", "/api/sessions", nil, &sessions)
	if len(sessions) != 1 || sessions[0].Claude != claude {
		t.Errorf("sessions = %+v", sessions)
	}
	// Without it, the default applies.
	id := e.startSession("box")
	e.events(id).waitFor(`"exit"`, "nonexistent")
}

// AC3: stop kills claude; the log ends with an exit entry.
func TestStop(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "sleep")
	s.waitFor(`"type":"user"`, "sleep")
	e.call("POST", "/api/sessions/"+id+"/stop", nil, nil)
	en := s.waitFor(`"type":"exit"`)
	if en.Src != "agent" {
		t.Errorf("exit entry src = %q", en.Src)
	}
	e.waitState(id, "exited")
	for _, action := range []string{"stop", "interrupt", "messages"} {
		resp := e.request("POST", "/api/sessions/"+id+"/"+action, map[string]any{"text": "x"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("%s on an exited session: %d, want 409", action, resp.StatusCode)
		}
	}
}

// Non-JSON output from claude is kept as an agent_text entry.
func TestNonJSONOutput(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)
	e.send(id, "garbage")
	s.waitFor(`"agent_text"`, "this is not JSON")
	s.waitFor("after garbage")
}

// AC1: a claude command that cannot start gives an exit entry with the error.
func TestClaudeMissing(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", []string{"/nonexistent/claude"})
	id := e.startSession("host")
	e.events(id).waitFor(`"type":"exit"`, "nonexistent")
}

// AC4: an agent process connects over TCP.
func TestAgentOverTCP(t *testing.T) {
	e := newEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go e.hub.ServeAgents(ln)
	e.startAgentProcess("vm", "tcp:"+ln.Addr().String())
	id := e.startSession("vm")
	s := e.events(id)
	e.send(id, "over tcp")
	s.waitFor("echo: over tcp")
}

// AC4: an agent process connects over the unix socket.
func TestAgentProcessOverUnix(t *testing.T) {
	e := newEnv(t)
	e.startAgentProcess("box", "unix:"+e.sock)
	id := e.startSession("box")
	s := e.events(id)
	e.send(id, "over unix")
	s.waitFor("echo: over unix")
}

func (e *env) startAgentProcess(name, hubAddr string) {
	e.t.Helper()
	dir, _ := stateDir(e.t, name)
	e.startAgentBinary(os.Args[0], dir, name, hubAddr, nil)
}

// startAgentBinary runs the binary (a copy of the test binary) as an agent
// with the state directory dir and the options extraArgs, and returns the
// process.
func (e *env) startAgentBinary(bin, dir, name, hubAddr string, extraArgs []string, extraEnv ...string) *exec.Cmd {
	e.t.Helper()
	args := append([]string{"agent", "--hub", hubAddr, "--name", name, "--state-dir", dir,
		"--claude", strings.Join(fakeClaudeCmd(), " ")}, extraArgs...)
	cmd := exec.Command(bin, args...)
	cmd.Env = append(append(os.Environ(), roleEnv+"=cli", "CLAUDE_HUB_TOKEN="+e.token), extraEnv...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	e.waitAgent(name)
	return cmd
}

// AC4: the hub launches an agent and talks to it over stdio.
func TestLaunchStdio(t *testing.T) {
	e := newEnv(t)
	dir, sock := stateDir(t, "launched")
	cmd := []string{"env", roleEnv + "=cli", os.Args[0], "agent", "--hub", "stdio", "--name", "launched", "--state-dir", dir,
		"--claude", strings.Join(fakeClaudeCmd(), " ")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { stopDaemon(sock) })
	go func() { defer close(done); _ = e.hub.Launch(ctx, "launched", cmd) }()
	t.Cleanup(func() { cancel(); <-done })
	e.waitAgent("launched")
	id := e.startSession("launched")
	s := e.events(id)
	e.send(id, "over stdio")
	s.waitFor("echo: over stdio")
}

// fakeVK is a `vk` that runs "exec [--user U] VM -- COMMAND..." on this
// machine. The VM "stopped" does not run. The guest's claude-hub is a copy
// of the test binary, so it needs the cli role.
const fakeVK = `#!/bin/sh
[ "$1" = exec ] || { echo "fake vk: unexpected $*" >&2; exit 2; }
shift
while [ "$1" != -- ]; do
	case "$1" in
	--user) echo "$2" >>"$FAKE_VK_USERS"; shift ;;
	stopped) echo "vk: stopped is not running" >&2; exit 1 ;;
	esac
	shift
done
shift
` + roleEnv + `=cli exec "$@"
`

// AC10: `claude-hub vk VM` makes the running hub copy the binary into the VM
// and run an agent there, over the stdio of `vk exec`.
func TestVK(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "vk"), []byte(fakeVK), 0o755); err != nil {
		t.Fatal(err)
	}
	users := filepath.Join(bin, "users")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "") // the daemons of the "guest" use HOME/.cache
	for _, name := range []string{"myvm", "second"} {
		t.Cleanup(func() { stopDaemon(filepath.Join(home, ".cache", "claude-hub", "agent-"+name+".sock")) })
	}
	t.Setenv("FAKE_VK_USERS", users)
	t.Setenv("XDG_RUNTIME_DIR", "")
	e := newEnv(t)
	t.Setenv("CLAUDE_HUB_TOKEN", e.token)
	claude := strings.Join(fakeClaudeCmd(), " ")

	if code := cli.Main([]string{"vk", "--hub", e.srv.URL, "--user", "dev", "--claude", claude, "--allow-self-upgrade", "myvm"}); code != 0 {
		t.Fatalf("claude-hub vk: exit code %d", code)
	}
	e.waitAgent("myvm")
	id := e.startSession("myvm")
	s := e.events(id)
	e.send(id, "in the vm")
	s.waitFor("echo: in the vm")

	installed, _ := filepath.Glob(filepath.Join(home, ".cache", "claude-hub", "claude-hub-*"))
	if len(installed) != 1 {
		t.Errorf("binaries in the guest: %v, want one", installed)
	}
	if got, _ := os.ReadFile(users); string(got) != "dev\ndev\n" {
		t.Errorf("--user passed to vk exec: %q", got)
	}

	// A second agent in the same VM uses the installed binary.
	var r struct{ Agent string }
	e.call("POST", "/api/vk", map[string]any{"vm": "myvm", "name": "second", "claude": claude}, &r)
	if r.Agent != "second" {
		t.Errorf("agent %q, want second", r.Agent)
	}
	e.waitAgent("second")
	if again, _ := filepath.Glob(filepath.Join(home, ".cache", "claude-hub", "claude-hub-*")); len(again) != 1 {
		t.Errorf("binaries in the guest after a second agent: %v", again)
	}
	// vk --allow-self-upgrade reaches the agent in the VM; the default is off.
	var agents []struct {
		Name       string
		Upgradable bool
	}
	e.call("GET", "/api/agents", nil, &agents)
	for _, a := range agents {
		if a.Upgradable != (a.Name == "myvm") {
			t.Errorf("agent %s: upgradable %v", a.Name, a.Upgradable)
		}
	}

	// Errors reach the caller: name in use, VM not running, bad VM name.
	for _, c := range []struct {
		vm   string
		code int
		want string
	}{
		{"myvm", 400, "already in use"},
		{"stopped", 502, "stopped is not running"},
		{"--tty", 400, "bad VM"},
		{"", 400, "bad VM"},
	} {
		resp := e.request("POST", "/api/vk", map[string]any{"vm": c.vm})
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.code || !strings.Contains(b.String(), c.want) {
			t.Errorf("vm %q: %d %q, want %d %q", c.vm, resp.StatusCode, b.String(), c.code, c.want)
		}
	}
	if code := cli.Main([]string{"vk", "--hub", e.srv.URL, "stopped"}); code != 1 {
		t.Errorf("claude-hub vk stopped: exit code %d, want 1", code)
	}
}

// AC5: wrong agent token refused; the agent does not try again.
func TestAgentBadToken(t *testing.T) {
	e := newEnv(t)
	dials := 0
	err := agent.New(agent.Config{Name: "evil", Token: "wrong", Claude: fakeClaudeCmd()}).Run(context.Background(),
		func() (*wire.Conn, error) {
			dials++
			c, err := net.Dial("unix", e.sock)
			if err != nil {
				return nil, err
			}
			return wire.NewConn(c, c, c), nil
		})
	if !errors.Is(err, agent.ErrRefused) || dials != 1 {
		t.Errorf("Run error = %v after %d dials, want one refusal", err, dials)
	}
	var agents []any
	e.call("GET", "/api/agents", nil, &agents)
	if len(agents) != 0 {
		t.Errorf("agents = %v", agents)
	}
}

// AC5: API auth and Host header checks; cookie login.
func TestHTTPAuth(t *testing.T) {
	e := newEnv(t)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, mod func(*http.Request)) *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		if mod != nil {
			mod(req)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	for _, c := range []struct {
		name string
		path string
		mod  func(*http.Request)
		want int
	}{
		{"no token", "/api/agents", nil, 401},
		{"bad bearer", "/api/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }, 401},
		{"bearer", "/api/agents", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+e.token) }, 200},
		{"cookie", "/api/agents", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "claude_hub_token", Value: e.token}) }, 200},
		{"foreign host", "/api/agents", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+e.token)
			r.Host = "evil.example.com"
		}, 403},
		{"gui without login", "/", nil, 401},
		{"login bad token", "/?token=nope", nil, 401},
	} {
		if got := get(c.path, c.mod).StatusCode; got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
	resp := get("/?token="+e.token, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: status %d", resp.StatusCode)
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "claude_hub_token" {
			ck = c
		}
	}
	if ck == nil || ck.Value != e.token || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
		t.Errorf("login cookie = %+v", ck)
	}
}

// AC8: after a hub restart the agent connects again; the new hub gets the
// session with its complete log, and the session still works.
func TestHubRestart(t *testing.T) {
	old := agent.RetryDelay
	agent.RetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { agent.RetryDelay = old })

	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`) // so that the log order is fixed: init, then the input
	e.send(id, "before restart")
	s.waitFor("echo: before restart")
	s.waitFor(`"type":"result"`)

	// "Restart": a new hub, with no state, takes over the agent socket.
	e.ln.Close()
	e.hub.Close()
	e.srv.CloseClientConnections() // the open SSE stream would block Close
	e.srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.hub = hub.New(hub.Config{Token: e.token, Context: ctx})
	e.srv = httptest.NewServer(e.hub.Handler())
	t.Cleanup(e.srv.Close)
	e.listen()
	e.waitAgent("host")
	e.waitState(id, "idle")

	s = e.events(id)
	if en := s.waitFor(`"subtype":"init"`); en.Seq != 1 {
		t.Errorf("first replayed entry has seq %d", en.Seq)
	}
	s.waitFor(`"type":"user"`, "before restart")
	s.waitFor("echo: before restart")
	e.send(id, "after restart")
	s.waitFor("echo: after restart")
}

// AC8: an agent that connects again while the hub still holds its old
// connection replaces it, and no log entry is duplicated.
func TestAgentReconnectSameHub(t *testing.T) {
	old := agent.RetryDelay
	agent.RetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { agent.RetryDelay = old })

	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`) // so that the log order is fixed: init, then the input
	e.send(id, "one")
	s.waitFor("echo: one")
	s.waitFor(`"type":"result"`)
	e.hub.Close() // drops the connection; the agent dials again
	e.waitAgent("host")
	e.send(id, "two")
	s.waitFor("echo: two")
	last := s.waitFor(`"type":"result"`)
	if last.Seq != 7 { // init, user, assistant, result, user, assistant, result
		t.Errorf("last seq = %d, want 7 (duplicated or lost entries)", last.Seq)
	}
}

// AC9 + AC3: the state follows the log; interrupt ends the turn, not the session.
func TestStatesAndInterrupt(t *testing.T) {
	e := newEnv(t)
	e.runAgent("host", fakeClaudeCmd())
	id := e.startSession("host")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.waitState(id, "idle")

	e.send(id, "wait")
	e.waitState(id, "working")
	e.call("POST", "/api/sessions/"+id+"/interrupt", nil, nil)
	if en := s.waitFor(`"subtype":"interrupt"`); en.Src != "input" {
		t.Errorf("interrupt entry src = %q", en.Src)
	}
	s.waitFor("interrupted")
	e.waitState(id, "idle")

	e.send(id, "tool:ls")
	e.waitState(id, "permission")
	e.call("POST", "/api/sessions/"+id+"/permissions/req-1", map[string]any{"allow": true}, nil)
	e.waitState(id, "idle")

	e.call("POST", "/api/sessions/"+id+"/stop", nil, nil)
	e.waitState(id, "exited")
}

// AC6: claude runs through a wrapper command (as a sandbox wrapper would).
func TestClaudeWrapper(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "wrapped")
	wrapper := filepath.Join(dir, "wrap.sh")
	script := fmt.Sprintf("#!/bin/sh\ntouch %s\nexec \"$@\"\n", marker)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.runAgent("sandboxed", append([]string{wrapper}, fakeClaudeCmd()...))
	id := e.startSession("sandboxed")
	s := e.events(id)
	e.send(id, "wrapped")
	s.waitFor("echo: wrapped")
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("wrapper not used: %v", err)
	}
}

// AC6 on a real bwrap: the hub launches the agent inside bwrap over stdio.
// Skipped where bwrap cannot create a sandbox (for example inside another sandbox).
func TestAgentInsideBwrap(t *testing.T) {
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "true").Run(); err != nil {
		t.Skipf("bwrap unusable here: %v", err)
	}
	e := newEnv(t)
	tmp := t.TempDir()
	cmd := []string{"bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--bind", tmp, tmp,
		"--unshare-net", "--unshare-pid", "--die-with-parent",
		"env", roleEnv + "=cli", os.Args[0], "agent", "--hub", "stdio", "--name", "bwrap", "--state-dir", tmp,
		"--claude", strings.Join(fakeClaudeCmd(), " ")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = e.hub.Launch(ctx, "bwrap", cmd) }()
	t.Cleanup(func() { cancel(); <-done })
	e.waitAgent("bwrap")
	var r struct{ ID string }
	e.call("POST", "/api/sessions", map[string]any{"agent": "bwrap", "cwd": tmp}, &r)
	s := e.events(r.ID)
	e.send(r.ID, "in bwrap")
	s.waitFor("echo: in bwrap")
}

// AC7: the GUI is served after login.
func TestGUIServed(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/", "/app.js", "/style.css"} {
		resp := e.request("GET", p, nil)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("GET %s: %d", p, resp.StatusCode)
		}
	}
}
