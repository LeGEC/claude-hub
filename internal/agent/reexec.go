package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"claude-hub/internal/wire"
)

// StateEnv names the environment variable that gives the state file to the
// process image of an upgrade in place. See "Agent upgrade" in design/SPEC.md.
const StateEnv = "CLAUDE_HUB_AGENT_STATE"

// state is the content of the state file.
type state struct {
	Sessions []savedSession `json:"sessions"`
	Plugin   string         `json:"plugin,omitempty"`  // the temporary plugin directory
	BinTmp   string         `json:"bin_tmp,omitempty"` // the temporary binary directory
	Listener int            `json:"listener"`          // descriptor of the daemon's socket, or -1
}

type savedSession struct {
	ID      string       `json:"id"`
	Start   wire.Frame   `json:"start"`
	Log     []savedEntry `json:"log"`
	Exited  bool         `json:"exited"`
	PID     int          `json:"pid,omitempty"` // claude, if it runs
	Stdin   int          `json:"stdin"`         // descriptors of its pipes, or -1
	Stdout  int          `json:"stdout"`
	Partial []byte       `json:"partial,omitempty"` // an incomplete line of its stdout
	// The exit of PID, if it was already reaped (claude runs on in a process
	// that PID started, such as a bwrap sandbox).
	Reaped   bool   `json:"reaped,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	ExitMsg  string `json:"exit_msg,omitempty"`
}

type savedEntry struct {
	Src  string          `json:"src"`
	Data json.RawMessage `json:"data"`
	MS   int64           `json:"ms,omitempty"`
}

// checkBinary checks the binary of an upgrade: it must run "version".
func checkBinary(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, path, "version").CombinedOutput(); err != nil {
		return fmt.Errorf("upgrade refused: `%s version` failed (%v): %.200s", path, err, out)
	}
	return nil
}

// dupFD returns a duplicate of f's descriptor that stays open across exec.
func dupFD(f interface {
	SyscallConn() (syscall.RawConn, error)
}) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	dup := -1
	if cerr := rc.Control(func(fd uintptr) { dup, err = syscall.Dup(int(fd)) }); cerr != nil {
		return -1, cerr
	}
	return dup, err
}

// reexec executes the binary of the upgrade in place of this process, with
// the sessions: the Claude processes stay the children of the same process
// id. ln is the daemon's listener, or nil. It returns only if it fails;
// then the agent continues as before.
func (a *Agent) reexec(ln net.Listener) error {
	a.park()
	a.mu.Lock()
	defer a.mu.Unlock()
	path := a.upgradeTo
	st := state{Plugin: a.tmpPlugin, BinTmp: a.binTmp, Listener: -1}
	var dups []int
	dup := func(f interface {
		SyscallConn() (syscall.RawConn, error)
	}) (int, error) {
		fd, err := dupFD(f)
		if err == nil {
			dups = append(dups, fd)
		}
		return fd, err
	}
	var err error
	for _, id := range a.order {
		s := a.sessions[id]
		ss := savedSession{ID: id, Start: s.meta, Exited: s.exited, Stdin: -1, Stdout: -1}
		for _, e := range s.log {
			ss.Log = append(ss.Log, savedEntry{e.src, e.data, e.ms})
		}
		if !s.exited && s.proc != nil && err == nil {
			ss.PID, ss.Partial = s.proc.Pid, s.partial
			select {
			case <-s.waited:
				ss.Reaped, ss.ExitCode, ss.ExitMsg = true, s.exitCode, s.exitMsg
			default:
			}
			if ss.Stdin, err = dup(s.stdin); err == nil {
				ss.Stdout, err = dup(s.stdout)
			}
		}
		st.Sessions = append(st.Sessions, ss)
	}
	if ul, ok := ln.(*net.UnixListener); ok && err == nil {
		st.Listener, err = dup(ul)
	}
	var file string
	if err == nil {
		file, err = writeState(st)
	}
	if err == nil {
		log.Printf("upgrade: executing %s in place (pid %d)", path, os.Getpid())
		err = syscall.Exec(path, os.Args, append(os.Environ(), StateEnv+"="+file))
	}

	// Not executed: read claude's output again.
	for _, fd := range dups {
		_ = syscall.Close(fd)
	}
	if file != "" {
		_ = os.Remove(file)
	}
	a.unparkLocked()
	return fmt.Errorf("upgrade to %s failed, the agent continues: %w", path, err)
}

// park stops the readers of claude's output, and returns when they have:
// each one ends at its next read, with an incomplete line in s.partial. A
// reader whose claude ended meanwhile logs the exit, and that session is
// exited.
func (a *Agent) park() {
	a.mu.Lock()
	a.parking = true
	for _, s := range a.sessions {
		if s.stdout != nil && !s.exited {
			_ = s.stdout.SetReadDeadline(time.Now())
		}
	}
	a.mu.Unlock()
	a.wg.Wait()
}

// unparkLocked starts the readers again, after park. a.mu must be held.
func (a *Agent) unparkLocked() {
	a.parking = false
	for id, s := range a.sessions {
		if s.stdout != nil && !s.exited {
			_ = s.stdout.SetReadDeadline(time.Time{})
			a.wg.Add(1)
			go a.relay(id, s)
		}
	}
}

func writeState(st state) (string, error) {
	f, err := os.CreateTemp("", "claude-hub-agent-state-")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(st); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// Restore returns the agent that a previous process image left in the
// state file (see reexec), and the daemon's listener if it had one. It
// removes the file.
func Restore(cfg Config, file string) (*Agent, net.Listener, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	_ = os.Remove(file)
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, nil, fmt.Errorf("state file %s: %w", file, err)
	}
	if len(cfg.Claude) == 0 {
		cfg.Claude = []string{"claude"}
	}
	a := &Agent{cfg: cfg, sessions: map[string]*session{}, tmpPlugin: st.Plugin, binTmp: st.BinTmp}
	a.pruneBinaries()
	if cfg.LogDir != "" {
		if err := os.MkdirAll(cfg.LogDir, 0o700); err != nil {
			a.cfg.LogDir = ""
		}
	}
	live := 0
	for _, ss := range st.Sessions {
		s := &session{meta: ss.Start, exited: ss.Exited, partial: ss.Partial}
		for _, e := range ss.Log {
			s.log = append(s.log, entry{e.Src, e.Data, e.MS})
		}
		a.sessions[ss.ID] = s
		a.order = append(a.order, ss.ID)
		if ss.PID <= 0 || ss.Exited {
			continue
		}
		if a.cfg.LogDir != "" { // the file has the log so far
			if f, err := os.OpenFile(a.logPath(ss.ID), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
				s.file = f
			}
		}
		// Non-blocking, so that the file takes a read deadline at the
		// next upgrade.
		_ = syscall.SetNonblock(ss.Stdout, true)
		s.stdin = os.NewFile(uintptr(ss.Stdin), "claude-stdin")
		s.stdout = os.NewFile(uintptr(ss.Stdout), "claude-stdout")
		syscall.CloseOnExec(ss.Stdin)
		syscall.CloseOnExec(ss.Stdout)
		if s.proc, err = os.FindProcess(ss.PID); err != nil || s.stdin == nil || s.stdout == nil {
			a.exitLocked(ss.ID, s, -1, "claude was lost in the upgrade of the agent")
			continue
		}
		if ss.Reaped {
			s.waited, s.exitCode, s.exitMsg = make(chan struct{}), ss.ExitCode, ss.ExitMsg
			close(s.waited)
		} else {
			s.reap()
		}
		live++
		a.wg.Add(1)
		go a.relay(ss.ID, s)
	}
	var ln net.Listener
	if st.Listener >= 0 {
		syscall.CloseOnExec(st.Listener)
		f := os.NewFile(uintptr(st.Listener), "agent-socket")
		ln, err = net.FileListener(f) // a duplicate
		_ = f.Close()
		if err != nil {
			return nil, nil, errors.Join(errors.New("the daemon's socket was lost in the upgrade"), err)
		}
		if ul, ok := ln.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(true) // as the listener that the daemon made
		}
	}
	log.Printf("upgrade: this process (pid %d) continues %d session(s), %d with a running claude", os.Getpid(), len(st.Sessions), live)
	return a, ln, nil
}
