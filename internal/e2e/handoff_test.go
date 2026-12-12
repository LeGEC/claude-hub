package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hubProc is a hub command run as a process, with XDG_RUNTIME_DIR=dir, so
// that it has a control socket and a hub file there.
type hubProc struct {
	t       *testing.T
	cmd     *exec.Cmd
	url     string // the GUI URL, without the token
	lines   chan string
	exited  chan struct{}
	exitErr error
}

// startHub starts a hub. An empty token leaves CLAUDE_HUB_TOKEN empty.
func startHub(t *testing.T, dir, token string, args ...string) *hubProc {
	t.Helper()
	p := &hubProc{t: t, lines: make(chan string, 1000), exited: make(chan struct{})}
	// A short probation: the hub that hands over exits soon. A test can
	// give another one, the last option wins.
	p.cmd = exec.Command(os.Args[0], append([]string{"hub", "--probation", "200ms"}, args...)...)
	// XDG_CONFIG_HOME: the certificate that the hub generates is the test's.
	p.cmd.Env = append(os.Environ(), roleEnv+"=cli", "XDG_RUNTIME_DIR="+dir, "XDG_CONFIG_HOME="+dir, "CLAUDE_HUB_TOKEN="+token)
	stderr, err := p.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("hub[%d]", p.cmd.Process.Pid)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			fmt.Fprintf(os.Stderr, "%s: %s\n", name, sc.Text())
			select {
			case p.lines <- sc.Text():
			default:
			}
		}
		p.exitErr = p.cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = p.cmd.Process.Signal(syscall.SIGCONT)
		_ = p.cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// waitLine waits for a line of the hub's stderr that contains sub.
func (p *hubProc) waitLine(sub string) string {
	p.t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case l := <-p.lines:
			if strings.Contains(l, sub) {
				return l
			}
		case <-timeout:
			p.t.Fatalf("hub never printed %q", sub)
		}
	}
}

// waitServing waits for the GUI URL and records it.
func (p *hubProc) waitServing() string {
	p.t.Helper()
	l := p.waitLine("GUI at ")
	u := l[strings.Index(l, "GUI at ")+len("GUI at "):]
	p.url, _, _ = strings.Cut(u, "/?token=")
	return p.url
}

func (p *hubProc) waitExit() error {
	p.t.Helper()
	select {
	case <-p.exited:
		return p.exitErr
	case <-time.After(15 * time.Second):
		p.t.Fatal("hub did not exit")
		return nil
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// AC14: a second hub takes over the listeners of a running hub. A request
// in progress completes on the first hub, which exits with status 0; the
// agent connects to the second hub and the session continues on the same
// URL. The second hub has no CLAUDE_HUB_TOKEN: it takes the hub file's.
func TestHubHandoff(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "agents.sock")
	// Port 0: the same option names the same, inherited, listener.
	args := []string{"--http", "127.0.0.1:0", "--agents", "unix:" + sock}
	a := startHub(t, dir, "tok", args...)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.startAgentProcess("box", "unix:"+sock)
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")

	// A request in progress: the hub has the headers, not the whole body.
	body := `{"text":"during handoff"}`
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", e.base+"/api/sessions/"+id+"/messages", pr)
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", "Bearer tok")
	result := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("status %d", resp.StatusCode)
			}
		}
		result <- err
	}()
	if _, err := pw.Write([]byte(body[:5])); err != nil {
		t.Fatal(err)
	}

	b := startHub(t, dir, "", args...)
	a.waitLine("handing over")
	if _, err := pw.Write([]byte(body[5:])); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if err := <-result; err != nil {
		t.Fatalf("request in progress during the handoff: %v", err)
	}
	if err := a.waitExit(); err != nil {
		t.Fatalf("first hub: %v", err)
	}
	if url := b.waitServing(); url != e.base {
		t.Fatalf("second hub serves %s, want %s", url, e.base)
	}

	e.waitAgent("box")
	s = e.events(id)
	s.waitFor("echo: during handoff")
	e.send(id, "after")
	s.waitFor("echo: after")

	// AC15: another token is refused; the running hub continues.
	c := startHub(t, dir, "other", args...)
	if err := c.waitExit(); err == nil {
		t.Fatal("a hub with another token took over")
	}
	c.waitLine("refused")
	e.send(id, "still there")
	s.waitFor("echo: still there")
}

// AC16: a control socket with no listener is replaced.
func TestHubStaleControlSocket(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, "claude-hub.ctl"))
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()

	h := startHub(t, dir, "tok", "--http", "127.0.0.1:0")
	e := &env{t: t, token: "tok", base: h.waitServing()}
	e.call("GET", "/api/agents", nil, nil)
	if _, err := net.Dial("unix", filepath.Join(dir, "claude-hub.ctl")); err != nil {
		t.Fatalf("control socket: %v", err)
	}
}

// AC16: a hub that does not answer is killed, and the new hub takes its port.
func TestHubForcedTakeover(t *testing.T) {
	dir := t.TempDir()
	addr := freePort(t)
	a := startHub(t, dir, "tok", "--http", addr)
	url := a.waitServing()
	if err := a.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	b := startHub(t, dir, "tok", "--http", addr)
	b.waitLine("does not answer")
	if err := a.waitExit(); err == nil {
		t.Fatal("the stale hub exited with status 0")
	}
	if got := b.waitServing(); got != url {
		t.Fatalf("new hub serves %s, want %s", got, url)
	}
	e := &env{t: t, token: "tok", base: url}
	e.call("GET", "/api/agents", nil, nil)
}

// Two hubs that start at the same time do not destroy each other's
// sockets: one takes over from the other, and the survivor answers on the
// control socket and on the agent socket.
func TestHubsStartTogether(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "agents.sock")
	args := []string{"--http", "127.0.0.1:0", "--agents", "unix:" + sock}
	hubs := []*hubProc{startHub(t, dir, "tok", args...), startHub(t, dir, "tok", args...)}

	var survivor *hubProc
	select {
	case <-hubs[0].exited:
		survivor = hubs[1]
	case <-hubs[1].exited:
		survivor = hubs[0]
	case <-time.After(15 * time.Second):
		t.Fatal("both hubs still run: no takeover")
	}
	for _, h := range hubs {
		if h != survivor && h.exitErr != nil {
			t.Fatalf("the replaced hub: %v", h.exitErr)
		}
	}
	e := &env{t: t, token: "tok", base: survivor.waitServing()}
	e.startAgentProcess("box", "unix:"+sock)
	if c, err := net.Dial("unix", filepath.Join(dir, "claude-hub.ctl")); err != nil {
		t.Fatalf("control socket: %v", err)
	} else {
		c.Close()
	}
}

// A third hub that starts while a handoff drains waits for the startup
// lock, then takes over from the second hub, which is not killed.
func TestHubStartsDuringHandoff(t *testing.T) {
	dir := t.TempDir()
	args := []string{"--http", "127.0.0.1:0"}
	a := startHub(t, dir, "tok", args...)
	e := &env{t: t, token: "tok", base: a.waitServing()}

	// A request in progress holds A's drain, so B waits for done.
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("POST", e.base+"/api/sessions", pr)
	req.ContentLength = 2
	req.Header.Set("Authorization", "Bearer tok")
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	if _, err := pw.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	b := startHub(t, dir, "tok", args...)
	a.waitLine("handing over")
	c := startHub(t, dir, "tok", args...)
	time.Sleep(3 * time.Second) // longer than the 2 s answer timeout
	_, _ = pw.Write([]byte("}"))
	pw.Close()

	if err := a.waitExit(); err != nil {
		t.Fatalf("first hub: %v", err)
	}
	if err := b.waitExit(); err != nil {
		t.Fatalf("second hub (killed as stale?): %v", err)
	}
	if url := c.waitServing(); url != e.base {
		t.Fatalf("third hub serves %s, want %s", url, e.base)
	}
	e.call("GET", "/api/agents", nil, nil)
}
