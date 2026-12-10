// Package handoff passes the listening sockets of a running hub to a new hub,
// over a unix control socket. See "Hub handoff" in design/SPEC.md.
package handoff

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// Control is the name of the control listener in a handoff.
const Control = "control"

type message struct {
	Op      string   `json:"op,omitempty"`
	Token   string   `json:"token,omitempty"`
	Version int      `json:"version,omitempty"` // takeover: 2 if the new hub sends ready
	Names   []string `json:"names,omitempty"`
	Error   string   `json:"error,omitempty"`
}

var (
	// ErrNoHub means that no hub listens on the control socket.
	ErrNoHub = errors.New("no hub on the control socket")
	// ErrRefused means that the running hub refused the takeover.
	ErrRefused = errors.New("takeover refused")
)

// StaleError means that a hub holds the control socket but does not answer.
type StaleError struct {
	PID, UID int // the process that listens on the control socket; PID 0 if unknown
}

func (e *StaleError) Error() string {
	return fmt.Sprintf("the hub (pid %d) does not answer", e.PID)
}

// Takeover is an accepted takeover request.
type Takeover struct {
	Listeners map[string]net.Listener // by name; the caller closes the unused ones
	conn      *net.UnixConn
	r         *bufio.Reader
	release   sync.Once
}

// Request asks the hub on the control socket path to hand over its
// listeners. It waits for the answer at most timeout. The errors are
// ErrNoHub, *StaleError, ErrRefused (wrapped), or another error.
func Request(path, token string, timeout time.Duration) (*Takeover, error) {
	c, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		var ne net.Error
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
			return nil, ErrNoHub
		case errors.As(err, &ne) && ne.Timeout():
			return nil, &StaleError{}
		}
		return nil, err
	}
	conn := c.(*net.UnixConn)
	pid, uid := peer(conn)
	stale := func() error { _ = conn.Close(); return &StaleError{PID: pid, UID: uid} }
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err := json.NewEncoder(conn).Encode(message{Op: "takeover", Token: token, Version: 2}); err != nil {
		return nil, stale()
	}
	line, fds, rest, err := readWithFiles(conn)
	if err != nil {
		closeAll(fds)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, stale()
		}
		_ = conn.Close()
		return nil, fmt.Errorf("control socket: %w", err)
	}
	var m message
	if err := json.Unmarshal(line, &m); err != nil || m.Error != "" || m.Op != "listeners" || len(m.Names) != len(fds) {
		closeAll(fds)
		_ = conn.Close()
		if m.Error != "" {
			return nil, fmt.Errorf("%w: %s", ErrRefused, m.Error)
		}
		return nil, fmt.Errorf("control socket: unexpected answer %q with %d descriptors", line, len(fds))
	}
	t := &Takeover{Listeners: map[string]net.Listener{}, conn: conn,
		r: bufio.NewReader(io.MultiReader(bytes.NewReader(rest), conn))}
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), m.Names[i])
		ln, err := net.FileListener(f) // a duplicate
		_ = f.Close()
		if err != nil {
			t.Close()
			closeAll(fds[i+1:])
			return nil, fmt.Errorf("inherited listener %s: %w", m.Names[i], err)
		}
		t.Listeners[m.Names[i]] = ln
	}
	_ = conn.SetDeadline(time.Time{})
	return t, nil
}

// Wait waits, at most timeout, until the old hub has drained. The
// connection stays open: the old hub watches it (see Ready and Release).
func (t *Takeover) Wait(timeout time.Duration) error {
	_ = t.conn.SetDeadline(time.Now().Add(timeout))
	defer t.conn.SetDeadline(time.Time{})
	line, err := t.r.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("waiting for the old hub: %w", err)
	}
	var m message
	if json.Unmarshal(line, &m) != nil || m.Op != "done" {
		return fmt.Errorf("waiting for the old hub: unexpected %q", line)
	}
	return nil
}

// Ready tells the old hub that this hub serves. From then on, the old hub
// takes the listeners back if the connection closes without Release.
func (t *Takeover) Ready() error {
	return json.NewEncoder(t.conn).Encode(message{Op: "ready"})
}

// Release tells the old hub that this hub ends in order, and closes the
// connection. It does nothing the second time.
func (t *Takeover) Release() {
	t.release.Do(func() {
		_ = t.conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = json.NewEncoder(t.conn).Encode(message{Op: "release"})
		_ = t.conn.Close()
	})
}

// Close closes the connection and all the inherited listeners.
func (t *Takeover) Close() {
	_ = t.conn.Close()
	for _, ln := range t.Listeners {
		_ = ln.Close()
	}
}

// readWithFiles reads one line and the descriptors sent with it. rest is
// what was read after the line.
func readWithFiles(conn *net.UnixConn) (line []byte, fds []int, rest []byte, err error) {
	buf := make([]byte, 4096)
	oob := make([]byte, syscall.CmsgSpace(64*4))
	var data []byte
	for bytes.IndexByte(data, '\n') < 0 {
		n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
		if oobn > 0 {
			msgs, perr := syscall.ParseSocketControlMessage(oob[:oobn])
			if perr != nil {
				return nil, fds, nil, perr
			}
			for _, msg := range msgs {
				got, perr := syscall.ParseUnixRights(&msg)
				if perr != nil {
					return nil, fds, nil, perr
				}
				fds = append(fds, got...)
			}
		}
		if n > 0 { // -1 on a timeout
			data = append(data, buf[:n]...)
		}
		if err != nil {
			return nil, fds, nil, err
		}
	}
	i := bytes.IndexByte(data, '\n')
	return data[:i], fds, data[i+1:], nil
}

func closeAll(fds []int) {
	for _, fd := range fds {
		_ = syscall.Close(fd)
	}
}

// Release stops ln from accepting and returns a duplicate of its socket.
// The connections that arrive later wait in the socket's backlog. A unix
// socket file stays in place.
func Release(ln net.Listener) (*os.File, error) {
	var f *os.File
	var err error
	switch l := ln.(type) {
	case *net.TCPListener:
		f, err = l.File()
	case *net.UnixListener:
		l.SetUnlinkOnClose(false)
		f, err = l.File()
	default:
		err = fmt.Errorf("cannot hand over a %T", ln)
	}
	_ = ln.Close()
	return f, err
}

// Successor is the new hub, after it got the listeners: the old hub
// watches it, and can take the listeners back. See "Rollback" in
// design/SPEC.md.
type Successor struct {
	conn     *net.UnixConn
	r        *bufio.Reader
	files    map[string]*os.File // duplicates of the listeners, by name
	pid, uid int                 // the new hub's process
	watched  bool                // the new hub sends ready
	failed   error               // the listeners or done did not reach it
}

// ErrSuccessorFailed means that the new hub did not serve, or ended
// without a release message.
var ErrSuccessorFailed = errors.New("the new hub failed")

// read reads the next message of the new hub, at most timeout.
func (s *Successor) read(timeout time.Duration) (string, error) {
	_ = s.conn.SetReadDeadline(time.Now().Add(timeout))
	line, err := s.r.ReadBytes('\n')
	if err != nil {
		return "", err
	}
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		return "", err
	}
	return m.Op, nil
}

// Watch waits for the new hub's ready message, at most ready, then watches
// it for the probation. It returns nil when the old hub can exit: the
// probation ended, the new hub sent release, or the new hub is of a build
// that sends no ready. It returns ErrSuccessorFailed (wrapped) when the
// old hub must take the listeners back.
func (s *Successor) Watch(ready, probation time.Duration) error {
	if s.failed != nil {
		return fmt.Errorf("%w: %v", ErrSuccessorFailed, s.failed)
	}
	if !s.watched {
		return nil
	}
	switch op, err := s.read(ready); {
	case err != nil:
		return fmt.Errorf("%w: no ready message: %v", ErrSuccessorFailed, err)
	case op == "release":
		return nil
	case op != "ready":
		return fmt.Errorf("%w: unexpected message %q", ErrSuccessorFailed, op)
	}
	if probation <= 0 {
		return nil
	}
	op, err := s.read(probation)
	var ne net.Error
	switch {
	case err == nil && op == "release", errors.As(err, &ne) && ne.Timeout():
		return nil
	case err != nil:
		return fmt.Errorf("%w: it ended during the probation: %v", ErrSuccessorFailed, err)
	}
	return fmt.Errorf("%w: unexpected message %q", ErrSuccessorFailed, op)
}

// TakeBack ends the new hub if it still runs (SIGTERM, then SIGKILL after
// grace), and returns the listeners, made again from the duplicates.
func (s *Successor) TakeBack(grace time.Duration) (map[string]net.Listener, error) {
	defer s.Close()
	kill(s.pid, s.uid, grace)
	back := map[string]net.Listener{}
	for name, f := range s.files {
		ln, err := net.FileListener(f) // a duplicate
		if err != nil {
			for _, l := range back {
				_ = l.Close()
			}
			return nil, fmt.Errorf("listener %s: %w", name, err)
		}
		back[name] = ln
	}
	return back, nil
}

// Close closes the connection and the duplicates of the listeners.
func (s *Successor) Close() {
	_ = s.conn.Close()
	for _, f := range s.files {
		_ = f.Close()
	}
}

// Serve answers takeover requests on the control listener until it is
// closed, or until one takeover is done. For a request with the right token,
// it calls handover, which stops the other listeners and returns their
// sockets by name (see Release); Serve adds the control socket, sends them,
// calls drain, then tells the new hub that it can serve. It returns the
// successor after a takeover (the caller watches it, then closes it), else
// the error that stopped it.
func Serve(ln *net.UnixListener, token string, handover func() (map[string]*os.File, error), drain func()) (*Successor, error) {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if s, err := serveOne(ln, conn, token, handover, drain); s != nil || err != nil {
			return s, err
		}
	}
}

// serveOne serves one request. It returns nil, nil for a request that it
// refused: the hub continues.
func serveOne(ln *net.UnixListener, conn *net.UnixConn, token string, handover func() (map[string]*os.File, error), drain func()) (*Successor, error) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil
	}
	var m message
	if json.Unmarshal(line, &m) != nil || m.Op != "takeover" {
		_ = json.NewEncoder(conn).Encode(message{Error: "unknown request"})
		_ = conn.Close()
		return nil, nil
	}
	if subtle.ConstantTimeCompare([]byte(m.Token), []byte(token)) != 1 {
		_ = json.NewEncoder(conn).Encode(message{Error: "bad token"})
		_ = conn.Close()
		return nil, nil
	}

	// From here on, the listeners are released: this hub drains, then
	// exits or takes them back from the duplicates.
	files, err := handover()
	if ctl, cerr := Release(ln); cerr == nil {
		files[Control] = ctl
	} else if err == nil {
		err = cerr
	}
	if err != nil { // a listener has no duplicate: nothing to take back
		for _, f := range files {
			_ = f.Close()
		}
		_ = conn.Close()
		drain()
		return nil, err
	}
	s := &Successor{conn: conn, r: r, files: files, watched: m.Version >= 2}
	s.pid, s.uid = peer(conn)
	var names []string
	var fds []int
	for name, f := range files {
		names = append(names, name)
		fds = append(fds, int(f.Fd()))
	}
	data, _ := json.Marshal(message{Op: "listeners", Names: names})
	_, _, s.failed = conn.WriteMsgUnix(append(data, '\n'), syscall.UnixRights(fds...), nil)
	drain()
	_ = conn.SetDeadline(time.Time{})
	if s.failed == nil {
		s.failed = json.NewEncoder(conn).Encode(message{Op: "done"})
	}
	return s, nil
}
