package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"claude-hub/internal/handoff"
)

// defaultOrphanTimeout is the orphan delay of a detached agent: long enough
// to repair a hub by hand.
const defaultOrphanTimeout = 30 * time.Minute

// daemonStart is how long an attach process waits for the daemon's socket.
const daemonStart = 10 * time.Second

// detached is a detached agent: the daemon that owns the sessions, and the
// files that it and its attach processes share. See "Detached agent" in
// design/SPEC.md.
type detached struct {
	sock, lock, log string
}

func newDetached(dir, name string) (*detached, error) {
	if name == "" || strings.ContainsAny(name, "/\x00") {
		return nil, fmt.Errorf("bad agent name %q for --hub stdio: it names the daemon's files", name)
	}
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("no state directory (%v): use --state-dir", err)
		}
		dir = filepath.Join(cache, "claude-hub")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	base := filepath.Join(dir, "agent-"+name)
	return &detached{sock: base + ".sock", lock: base + ".lock", log: base + ".log"}, nil
}

// listen creates the daemon's socket.
func (d *detached) listen() (net.Listener, error) {
	_ = os.Remove(d.sock)
	ln, err := net.Listen("unix", d.sock)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(d.sock, 0o600)
	return ln, nil
}

// attach connects stdin and stdout to the daemon, which it starts with
// args plus --daemon if none answers. It returns when one side ends; the
// daemon stays.
func (d *detached) attach(ctx context.Context, args []string) error {
	c, err := net.Dial("unix", d.sock)
	if err != nil {
		if c, err = d.start(args); err != nil {
			return err
		}
	}
	defer c.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(c, os.Stdin); done <- struct{}{} }()
	go func() { _, _ = io.Copy(os.Stdout, c); done <- struct{}{} }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return nil
}

// start starts the daemon, unless another attach process did in the
// meantime, and returns a connection to it.
func (d *detached) start(args []string) (net.Conn, error) {
	unlock, err := handoff.Lock(d.lock, 2*daemonStart)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if c, err := net.Dial("unix", d.sock); err == nil {
		return c, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(d.log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	// Its own session: it does not get the signals of the attach process's
	// group, and it has no terminal. stdin and stdout are /dev/null.
	cmd := exec.Command(exe, append(append([]string{"agent"}, args...), "--daemon")...)
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for deadline := time.Now().Add(daemonStart); time.Now().Before(deadline); {
		if c, err := net.Dial("unix", d.sock); err == nil {
			return c, nil
		}
		select {
		case err := <-exited:
			return nil, fmt.Errorf("the agent daemon ended at once (%v): see %s", err, d.log)
		case <-time.After(20 * time.Millisecond):
		}
	}
	_ = cmd.Process.Kill()
	return nil, errors.New("the agent daemon did not listen on " + d.sock)
}
