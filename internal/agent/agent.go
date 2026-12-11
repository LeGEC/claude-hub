// Package agent runs Claude processes for the hub. It owns the sessions and
// their logs; the hub is a cache that the agent fills again after a reconnection.
package agent

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"claude-hub/internal/build"
	"claude-hub/internal/wire"
)

// Config configures an agent.
type Config struct {
	Name   string   // name shown in the hub
	Token  string   // hub token
	Claude []string // command that runs claude; may be a sandbox wrapper
	// PluginDir is where the agent writes its Claude Code plugin (the skills
	// for the hub GUI). Claude must see this path, also through a sandbox
	// wrapper. Default: a temporary directory, removed by Close.
	PluginDir string
	// OrphanTimeout ends the agent, and its sessions, when it has had no
	// hub connection for this long. Zero: never.
	OrphanTimeout time.Duration
	// LogDir is where the agent keeps a file per session log, and finds
	// the logs of a previous agent process. Empty: memory only.
	LogDir string
	// BinDir is where the agent keeps the binaries that the hub sends for
	// an upgrade. Empty, or not writable: a temporary directory.
	BinDir string
	// AllowSelfUpgrade lets the hub replace the agent's binary in place
	// (the upgrade frame). False: the agent refuses it.
	AllowSelfUpgrade bool
}

// pluginFS is the Claude Code plugin that each session loads.
//
//go:embed all:plugin
var pluginFS embed.FS

// writePlugin writes the plugin files and returns their directory. a.mu must be held.
func (a *Agent) writePlugin() (string, error) {
	dir := a.cfg.PluginDir
	if dir == "" {
		if a.tmpPlugin == "" {
			tmp, err := os.MkdirTemp("", "claude-hub-plugin-")
			if err != nil {
				return "", err
			}
			a.tmpPlugin = tmp
		}
		dir = a.tmpPlugin
	}
	err := fs.WalkDir(pluginFS, "plugin", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, strings.TrimPrefix(path, "plugin"))
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, err := pluginFS.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	return dir, err
}

// ErrRefused means that the hub refused the agent (bad token, name in use).
var ErrRefused = errors.New("hub refused the connection")

// errShutdown ends Serve when the hub tells the agent to exit, and
// errUpgrade when it tells the agent to become another binary.
var (
	errShutdown = errors.New("shutdown asked by the hub")
	errUpgrade  = errors.New("upgrade asked by the hub")
	// errNoSelfUpgrade answers an upgrade to an agent without --allow-self-upgrade.
	errNoSelfUpgrade = errors.New("upgrade refused: the agent was not started with --allow-self-upgrade")
)

// baseArgs puts claude in headless stream-json mode with permission prompts on stdio.
var baseArgs = []string{
	"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
	"--permission-prompt-tool", "stdio",
}

type entry struct {
	src  string
	data json.RawMessage
	ms   int64 // when it was logged, Unix milliseconds; 0 in the logs of older builds
}

type session struct {
	meta    wire.Frame  // the start frame
	log     []entry     // seq = index + 1
	proc    *os.Process // claude; nil if it did not start
	stdin   *os.File    // claude's stdin and stdout: pipes, which pass to
	stdout  *os.File    // the next process image at an upgrade in place
	partial []byte      // an incomplete line of stdout, read before an upgrade
	exited  bool
	// The exit of proc, reaped as soon as it happens: a wrapper (such as a
	// bwrap sandbox) can exit before the claude that it started, which
	// keeps stdout open. code and msg are set before waited is closed.
	waited   chan struct{}
	exitCode int
	exitMsg  string
	// killed: kill ran. Its output then gets killGrace to end, else the
	// relay stops reading (cut): a process that left the group holds it.
	killed bool
	file   *os.File // the log file, or nil
}

// Agent holds the sessions. They survive across hub connections.
type Agent struct {
	cfg Config
	wg  sync.WaitGroup

	// mu guards everything below. Log appends and their sends to the hub
	// happen under mu, so the hub receives each log in order.
	mu        sync.Mutex
	conn      *wire.Conn // current hub connection, or nil
	sessions  map[string]*session
	order     []string
	tmpPlugin string      // temporary plugin directory, if one was made
	expire    func()      // ends Run or Listen; nil before they start
	orphan    *time.Timer // runs expire; nil while a hub is connected
	upgradeTo string      // the binary of the upgrade that Serve returned for
	incoming  *incoming   // a binary that the hub is sending
	binTmp    string      // temporary binary directory, if one was made
	parking   bool        // the readers of claude's output stop for an upgrade
}

// New returns an agent with no session.
func New(cfg Config) *Agent {
	if len(cfg.Claude) == 0 {
		cfg.Claude = []string{"claude"}
	}
	a := &Agent{cfg: cfg, sessions: map[string]*session{}}
	a.loadLogs()
	return a
}

// Run connects with dial and serves the hub. When the connection fails or
// closes, it connects again; the sessions continue. It returns when ctx ends
// or the hub refuses the agent, and then kills the Claude processes.
func (a *Agent) Run(ctx context.Context, dial func() (*wire.Conn, error)) error {
	ctx, cancel := a.begin(ctx)
	defer cancel()
	defer a.Close()
	for {
		conn, err := dial()
		if err == nil {
			err = a.Serve(ctx, conn)
		}
		if errors.Is(err, errShutdown) {
			return nil
		}
		if errors.Is(err, errUpgrade) {
			err = a.reexec(nil) // returns only if it fails
		}
		if errors.Is(err, ErrRefused) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if err != nil {
			log.Printf("hub connection: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(RetryDelay):
		}
	}
}

// RetryDelay is the pause before the agent connects again.
var RetryDelay = time.Second

// Listen serves the hub connections that arrive on ln, one at a time: a new
// connection replaces the current one, whose hub is stale or draining. The
// sessions continue between connections. It returns when ctx ends, when ln
// fails or when the hub asks for a shutdown, and then kills the Claude
// processes.
func (a *Agent) Listen(ctx context.Context, ln net.Listener) error {
	ctx, cancel := a.begin(ctx)
	defer cancel()
	defer a.Close()
	conns := make(chan net.Conn)
	failed := make(chan error, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				failed <- err
				return
			}
			select {
			case conns <- c:
			case <-ctx.Done():
				_ = c.Close()
				return
			}
		}
	}()
	var cur *wire.Conn
	served := make(chan error)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return err
		case c := <-conns:
			if cur != nil {
				_ = cur.Close()
			}
			conn := wire.NewConn(c, c, c)
			cur = conn
			go func() {
				select {
				case served <- a.Serve(ctx, conn):
				case <-ctx.Done():
				}
			}()
		case err := <-served:
			if errors.Is(err, errShutdown) {
				return nil
			}
			if errors.Is(err, errUpgrade) {
				err = a.reexec(ln) // returns only if it fails
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("hub connection: %v", err)
			}
		}
	}
}

// begin makes the context of Run or Listen, which the orphan delay ends,
// and starts the delay: no hub is connected yet.
func (a *Agent) begin(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.expire = cancel
	a.armLocked()
	a.mu.Unlock()
	return ctx, cancel
}

// armLocked starts the orphan delay. a.mu must be held.
func (a *Agent) armLocked() {
	if a.cfg.OrphanTimeout <= 0 || a.expire == nil || a.orphan != nil {
		return
	}
	expire, d := a.expire, a.cfg.OrphanTimeout
	a.orphan = time.AfterFunc(d, func() {
		log.Printf("no hub connection for %s: the agent ends its sessions and exits", d)
		expire()
	})
}

// Serve serves one hub connection until it closes or ctx ends.
func (a *Agent) Serve(ctx context.Context, conn *wire.Conn) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	host, _ := os.Hostname()
	hash, _ := build.Hash()
	if err := conn.Send(wire.Frame{Type: wire.Hello, Agent: a.cfg.Name, Token: a.cfg.Token, Host: host,
		Claude: strings.Join(a.cfg.Claude, " "), Version: wire.Version, Build: hash,
		OS: runtime.GOOS, Arch: runtime.GOARCH, Upgradable: a.cfg.AllowSelfUpgrade}); err != nil {
		return err
	}
	f, err := conn.Recv()
	if err != nil {
		return fmt.Errorf("no welcome from the hub: %w", err)
	}
	if f.Type != wire.Welcome {
		return fmt.Errorf("%w: %s", ErrRefused, f.Error)
	}

	// Announce the sessions and replay their logs; the hub skips what it has.
	a.mu.Lock()
	a.conn = conn
	if a.orphan != nil {
		a.orphan.Stop()
		a.orphan = nil
	}
	for _, id := range a.order {
		s := a.sessions[id]
		announce := s.meta
		announce.Type = wire.Session
		_ = conn.Send(announce)
		for i, e := range s.log {
			_ = conn.Send(wire.Frame{Type: wire.Event, Session: id, Seq: i + 1, Src: e.src, Data: e.data, Time: e.ms})
		}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.conn == conn {
			a.conn = nil
			a.armLocked()
		}
		a.dropIncomingLocked() // a transfer ends with its connection
		a.mu.Unlock()
	}()

	for {
		f, err := conn.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		switch f.Type {
		case wire.Start:
			a.start(f)
		case wire.Input:
			a.input(f.Session, f.Data)
		case wire.Stop:
			a.mu.Lock()
			if s := a.sessions[f.Session]; s != nil {
				s.kill()
			}
			a.mu.Unlock()
		case wire.Upgrade:
			if !a.cfg.AllowSelfUpgrade {
				refuse(conn, errNoSelfUpgrade)
				continue
			}
			// The hub names the build. A local file with that hash needs
			// no transfer; else the hub sends the binary.
			if !sumRE.MatchString(f.Build) {
				refuse(conn, fmt.Errorf("upgrade refused: %q is not a SHA-256", f.Build))
				continue
			}
			if path := a.findBinary(f.Build); path != "" {
				if a.upgradeWith(conn, path) {
					return errUpgrade
				}
				continue
			}
			if err := a.beginReceive(f.Build); err != nil {
				refuse(conn, fmt.Errorf("upgrade refused: %w", err))
				continue
			}
			_ = conn.Send(wire.Frame{Type: wire.Need, Build: f.Build})
		case wire.Blob:
			path, err := a.receive(f)
			if err != nil {
				refuse(conn, err)
				continue
			}
			if path != "" && a.upgradeWith(conn, path) {
				return errUpgrade
			}
		case wire.List:
			go answerList(conn, f.Request) // it reads files: not in the frame loop
		case wire.Shutdown:
			a.Close() // while connected: the hub gets the exit entries
			return errShutdown
		}
	}
}

// refuse tells the hub that the upgrade is not done.
func refuse(conn *wire.Conn, err error) {
	log.Print(err)
	_ = conn.Send(wire.Frame{Type: wire.Error, Error: err.Error()})
}

// upgradeWith checks the binary at path and makes it the target of the
// upgrade. It reports whether Serve must return for the upgrade.
func (a *Agent) upgradeWith(conn *wire.Conn, path string) bool {
	if err := checkBinary(path); err != nil {
		refuse(conn, err)
		return false
	}
	a.mu.Lock()
	a.upgradeTo = path
	a.mu.Unlock()
	return true
}

// Close kills the Claude processes and waits for them.
func (a *Agent) Close() {
	a.mu.Lock()
	for _, s := range a.sessions {
		s.kill() // the relays end within killGrace, whatever holds the output
	}
	tmp, bin := a.tmpPlugin, a.binTmp
	a.tmpPlugin, a.binTmp = "", ""
	a.mu.Unlock()
	a.wg.Wait()
	for _, dir := range []string{tmp, bin} {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
}

// appendLocked adds a log entry and sends it to the hub, if connected. a.mu must be held.
func (a *Agent) appendLocked(id string, s *session, src string, data json.RawMessage) {
	e := entry{src, data, time.Now().UnixMilli()}
	s.log = append(s.log, e)
	writeLog(s, e)
	if a.conn != nil {
		_ = a.conn.Send(wire.Frame{Type: wire.Event, Session: id, Seq: len(s.log), Src: src, Data: data, Time: e.ms})
	}
}

func (a *Agent) exitLocked(id string, s *session, code int, errMsg string) {
	data, _ := json.Marshal(map[string]any{"type": "exit", "code": code, "error": errMsg})
	s.exited = true
	a.appendLocked(id, s, wire.SrcAgent, data)
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (a *Agent) start(f wire.Frame) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, dup := a.sessions[f.Session]; dup {
		return
	}
	s := &session{meta: f}
	a.sessions[f.Session] = s
	a.order = append(a.order, f.Session)
	a.openLog(f.Session, s)

	claude := a.cfg.Claude
	if c := strings.Fields(f.Claude); len(c) > 0 {
		claude = c
	}
	args := append(append([]string{}, claude[1:]...), baseArgs...)
	if f.Model != "" {
		args = append(args, "--model", f.Model)
	}
	if f.PermissionMode != "" {
		args = append(args, "--permission-mode", f.PermissionMode)
	}
	if f.Resume != "" {
		args = append(args, "--resume", f.Resume)
	}
	// Written again for each session: a cleaner can empty a temporary directory.
	if dir, err := a.writePlugin(); err != nil {
		log.Printf("plugin not written, the session has no hub skill: %v", err)
	} else {
		args = append(args, "--plugin-dir", dir)
	}
	cmd := exec.Command(claude[0], args...)
	cmd.Dir = f.Cwd
	cmd.Stderr = os.Stderr
	// A process group of its own: a stop kills claude even when a wrapper
	// started it and exited (see kill).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Pipes of our own, not the ones of exec.Cmd: their descriptors pass to
	// the next process image at an upgrade in place.
	inR, inW, err := os.Pipe()
	if err != nil {
		a.exitLocked(f.Session, s, -1, err.Error())
		return
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_, _ = inR.Close(), inW.Close()
		a.exitLocked(f.Session, s, -1, err.Error())
		return
	}
	cmd.Stdin, cmd.Stdout = inR, outW
	err = cmd.Start()
	_, _ = inR.Close(), outW.Close()
	if err != nil {
		_, _ = inW.Close(), outR.Close()
		a.exitLocked(f.Session, s, -1, err.Error())
		return
	}
	s.proc, s.stdin, s.stdout = cmd.Process, inW, outR
	s.reap()
	a.wg.Add(1)
	go a.relay(f.Session, s)
}

// killGrace is how long the output of a killed claude has to end before
// the agent stops reading it. A var for the tests.
var killGrace = 2 * time.Second

// reap waits for proc in the background, so that it does not stay a zombie
// while the session runs on (its stdout open in a process that it started).
func (s *session) reap() {
	s.waited = make(chan struct{})
	go func() {
		st, err := s.proc.Wait()
		s.exitCode, s.exitMsg = -1, ""
		if st != nil {
			s.exitCode = st.ExitCode()
			if !st.Success() {
				s.exitMsg = st.String()
			}
		} else if err != nil {
			s.exitMsg = err.Error()
		}
		close(s.waited)
	}()
}

// kill kills claude: its process group, which holds the processes that a
// wrapper started (a bwrap sandbox forks claude, then can exit first), and
// proc itself, in case it left the group.
func (s *session) kill() {
	if s.proc == nil || s.exited {
		return
	}
	if !s.killed {
		s.killed = true
		out := s.stdout
		time.AfterFunc(killGrace, func() { _ = out.SetReadDeadline(time.Now()) })
	}
	// The group id stays reserved while the group has a process, even with
	// proc reaped; once all are gone, stdout ends and the session exits.
	_ = syscall.Kill(-s.proc.Pid, syscall.SIGKILL)
	_ = s.proc.Kill()
}

// input logs one stream-json line, then writes it to claude's stdin.
func (a *Agent) input(id string, data json.RawMessage) {
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil || s.exited || s.proc == nil {
		a.mu.Unlock()
		return
	}
	a.appendLocked(id, s, wire.SrcInput, data)
	stdin := s.stdin
	a.mu.Unlock()
	_, _ = stdin.Write(append(append([]byte{}, data...), '\n'))
}

// line logs one line of claude's stdout.
func (a *Agent) line(id string, s *session, line []byte) {
	if len(line) == 0 {
		return
	}
	line = append([]byte{}, line...)
	if !json.Valid(line) {
		line, _ = json.Marshal(map[string]string{"type": "agent_text", "text": string(line)})
	}
	a.mu.Lock()
	a.appendLocked(id, s, wire.SrcClaude, line)
	a.mu.Unlock()
}

// relay logs claude's stdout lines, then the exit. For an upgrade in place
// (a.parking), it stops at its next read instead, and leaves the bytes of
// an incomplete line in s.partial.
func (a *Agent) relay(id string, s *session) {
	defer a.wg.Done()
	a.mu.Lock()
	buf := s.partial
	s.partial = nil
	a.mu.Unlock()
	chunk := make([]byte, 64<<10)
	scanned := 0 // buf[:scanned] holds no newline
	tooLong := false
	cut := false // see session.killed
	for !tooLong {
		n, err := s.stdout.Read(chunk)
		buf = append(buf, chunk[:n]...)
		head := 0
		for {
			i := bytes.IndexByte(buf[scanned:], '\n')
			if i < 0 {
				break
			}
			a.line(id, s, buf[head:scanned+i])
			head, scanned = scanned+i+1, scanned+i+1
		}
		buf = append(buf[:0], buf[head:]...)
		scanned = len(buf)
		tooLong = len(buf) > wire.MaxLine // the stream is unusable
		if err != nil {
			a.mu.Lock()
			parked := a.parking && errors.Is(err, os.ErrDeadlineExceeded)
			if parked {
				s.partial = buf
			}
			cut = !parked && s.killed && errors.Is(err, os.ErrDeadlineExceeded)
			a.mu.Unlock()
			if parked {
				return
			}
			break
		}
	}
	if tooLong {
		a.mu.Lock()
		s.kill()
		a.mu.Unlock()
	} else {
		a.line(id, s, buf) // a last line with no newline
	}
	<-s.waited
	msg := s.exitMsg
	if cut {
		msg = strings.TrimPrefix(msg+"; ", "; ") + "killed, but its output stayed open: a process that it started, outside its process group, may still run"
		log.Printf("session %s: %s", id, msg)
	}
	a.mu.Lock()
	a.exitLocked(id, s, s.exitCode, msg)
	_, _ = s.stdin.Close(), s.stdout.Close()
	a.mu.Unlock()
}
