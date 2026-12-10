// Package agent runs Claude processes for the hub. It owns the sessions and
// their logs; the hub is a cache that the agent fills again after a reconnection.
package agent

import (
	"bufio"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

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

// baseArgs puts claude in headless stream-json mode with permission prompts on stdio.
var baseArgs = []string{
	"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
	"--permission-prompt-tool", "stdio",
}

type entry struct {
	src  string
	data json.RawMessage
}

type session struct {
	meta   wire.Frame // the start frame
	log    []entry    // seq = index + 1
	cmd    *exec.Cmd  // nil if claude did not start
	stdin  io.Writer
	exited bool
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
	tmpPlugin string // temporary plugin directory, if one was made
}

// New returns an agent with no session.
func New(cfg Config) *Agent {
	if len(cfg.Claude) == 0 {
		cfg.Claude = []string{"claude"}
	}
	return &Agent{cfg: cfg, sessions: map[string]*session{}}
}

// Run connects with dial and serves the hub. When the connection fails or
// closes, it connects again; the sessions continue. It returns when ctx ends
// or the hub refuses the agent, and then kills the Claude processes.
func (a *Agent) Run(ctx context.Context, dial func() (*wire.Conn, error)) error {
	defer a.Close()
	for {
		conn, err := dial()
		if err == nil {
			err = a.Serve(ctx, conn)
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

// Serve serves one hub connection until it closes or ctx ends.
func (a *Agent) Serve(ctx context.Context, conn *wire.Conn) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	host, _ := os.Hostname()
	if err := conn.Send(wire.Frame{Type: wire.Hello, Agent: a.cfg.Name, Token: a.cfg.Token, Host: host,
		Claude: strings.Join(a.cfg.Claude, " ")}); err != nil {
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
	for _, id := range a.order {
		s := a.sessions[id]
		announce := s.meta
		announce.Type = wire.Session
		_ = conn.Send(announce)
		for i, e := range s.log {
			_ = conn.Send(wire.Frame{Type: wire.Event, Session: id, Seq: i + 1, Src: e.src, Data: e.data})
		}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.conn == conn {
			a.conn = nil
		}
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
			if s := a.sessions[f.Session]; s != nil && s.cmd != nil {
				_ = s.cmd.Process.Kill()
			}
			a.mu.Unlock()
		}
	}
}

// Close kills the Claude processes and waits for them.
func (a *Agent) Close() {
	a.mu.Lock()
	for _, s := range a.sessions {
		if s.cmd != nil {
			_ = s.cmd.Process.Kill()
		}
	}
	tmp := a.tmpPlugin
	a.tmpPlugin = ""
	a.mu.Unlock()
	a.wg.Wait()
	if tmp != "" {
		_ = os.RemoveAll(tmp)
	}
}

// appendLocked adds a log entry and sends it to the hub, if connected. a.mu must be held.
func (a *Agent) appendLocked(id string, s *session, src string, data json.RawMessage) {
	s.log = append(s.log, entry{src, data})
	if a.conn != nil {
		_ = a.conn.Send(wire.Frame{Type: wire.Event, Session: id, Seq: len(s.log), Src: src, Data: data})
	}
}

func (a *Agent) exitLocked(id string, s *session, code int, errMsg string) {
	data, _ := json.Marshal(map[string]any{"type": "exit", "code": code, "error": errMsg})
	s.exited = true
	a.appendLocked(id, s, wire.SrcAgent, data)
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
	stdin, err := cmd.StdinPipe()
	var stdout io.Reader
	if err == nil {
		stdout, err = cmd.StdoutPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		a.exitLocked(f.Session, s, -1, err.Error())
		return
	}
	s.cmd, s.stdin = cmd, stdin
	a.wg.Add(1)
	go a.relay(f.Session, s, stdout)
}

// input logs one stream-json line, then writes it to claude's stdin.
func (a *Agent) input(id string, data json.RawMessage) {
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil || s.exited || s.cmd == nil {
		a.mu.Unlock()
		return
	}
	a.appendLocked(id, s, wire.SrcInput, data)
	stdin := s.stdin
	a.mu.Unlock()
	_, _ = stdin.Write(append(append([]byte{}, data...), '\n'))
}

// relay logs claude's stdout lines, then the exit.
func (a *Agent) relay(id string, s *session, stdout io.Reader) {
	defer a.wg.Done()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), wire.MaxLine)
	for sc.Scan() {
		line := append([]byte{}, sc.Bytes()...)
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			line, _ = json.Marshal(map[string]string{"type": "agent_text", "text": string(line)})
		}
		a.mu.Lock()
		a.appendLocked(id, s, wire.SrcClaude, line)
		a.mu.Unlock()
	}
	if sc.Err() != nil { // a line over the limit: the stream is unusable
		_ = s.cmd.Process.Kill()
	}
	err := s.cmd.Wait()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	a.mu.Lock()
	a.exitLocked(id, s, s.cmd.ProcessState.ExitCode(), msg)
	a.mu.Unlock()
}
