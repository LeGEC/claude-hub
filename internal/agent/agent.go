// Package agent runs Claude processes for the hub and relays their stream-json I/O.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"

	"claude-hub/internal/wire"
)

// Config configures an agent.
type Config struct {
	Name   string   // name shown in the hub
	Token  string   // hub token
	Claude []string // command that runs claude; may be a sandbox wrapper
}

// baseArgs puts claude in headless stream-json mode with permission prompts on stdio.
var baseArgs = []string{
	"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
	"--permission-prompt-tool", "stdio", "--replay-user-messages",
}

type session struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
}

// Run serves the hub on conn until the connection closes or ctx ends.
// All Claude processes are killed when it returns.
func Run(ctx context.Context, conn *wire.Conn, cfg Config) error {
	if len(cfg.Claude) == 0 {
		cfg.Claude = []string{"claude"}
	}
	host, _ := os.Hostname()
	if err := conn.Send(wire.Frame{Type: wire.Hello, Agent: cfg.Name, Token: cfg.Token, Host: host}); err != nil {
		return err
	}
	f, err := conn.Recv()
	if err != nil {
		return fmt.Errorf("hub refused the connection (no welcome: %v)", err)
	}
	if f.Type != wire.Welcome {
		return fmt.Errorf("hub refused the connection: %s", f.Error)
	}

	var (
		mu       sync.Mutex
		sessions = map[string]*session{}
		wg       sync.WaitGroup
	)
	defer func() {
		mu.Lock()
		for _, s := range sessions {
			_ = s.cmd.Process.Kill()
		}
		mu.Unlock()
		wg.Wait()
	}()
	go func() { <-ctx.Done(); _ = conn.Close() }()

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
			s, err := start(cfg.Claude, f)
			if err != nil {
				_ = conn.Send(wire.Frame{Type: wire.Exit, Session: f.Session, Code: -1, Error: err.Error()})
				continue
			}
			mu.Lock()
			sessions[f.Session] = s
			mu.Unlock()
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				relay(conn, id, s)
				mu.Lock()
				delete(sessions, id)
				mu.Unlock()
			}(f.Session)
		case wire.Input:
			mu.Lock()
			s := sessions[f.Session]
			mu.Unlock()
			if s != nil {
				_, _ = s.stdin.Write(append(append([]byte{}, f.Data...), '\n'))
			}
		case wire.Stop:
			mu.Lock()
			s := sessions[f.Session]
			mu.Unlock()
			if s != nil {
				_ = s.cmd.Process.Kill()
			}
		}
	}
}

func start(claude []string, f wire.Frame) (*session, error) {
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
	cmd := exec.Command(claude[0], args...)
	cmd.Dir = f.Cwd
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &session{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

// relay forwards claude's stdout lines as event frames, then reports the exit.
func relay(conn *wire.Conn, id string, s *session) {
	sc := bufio.NewScanner(s.stdout)
	sc.Buffer(make([]byte, 64<<10), wire.MaxLine)
	for sc.Scan() {
		line := append([]byte{}, sc.Bytes()...)
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			line, _ = json.Marshal(map[string]string{"type": "agent_text", "text": string(line)})
		}
		_ = conn.Send(wire.Frame{Type: wire.Event, Session: id, Data: line})
	}
	err := s.cmd.Wait()
	exit := wire.Frame{Type: wire.Exit, Session: id, Code: s.cmd.ProcessState.ExitCode()}
	if err != nil {
		exit.Error = err.Error()
	}
	_ = conn.Send(exit)
}
