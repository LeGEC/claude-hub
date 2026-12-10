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
	"syscall"
	"time"
)

// Control is the name of the control listener in a handoff.
const Control = "control"

type message struct {
	Op    string   `json:"op,omitempty"`
	Token string   `json:"token,omitempty"`
	Names []string `json:"names,omitempty"`
	Error string   `json:"error,omitempty"`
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
	if err := json.NewEncoder(conn).Encode(message{Op: "takeover", Token: token}); err != nil {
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

// Wait waits, at most timeout, until the old hub has drained.
func (t *Takeover) Wait(timeout time.Duration) error {
	defer t.conn.Close()
	_ = t.conn.SetDeadline(time.Now().Add(timeout))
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

// Serve answers takeover requests on the control listener until it is
// closed, or until one takeover is done. For a request with the right token,
// it calls handover, which stops the other listeners and returns their
// sockets by name (see Release); Serve adds the control socket, sends them,
// calls drain, then tells the new hub that it can serve. It returns nil
// after a takeover, else the error that stopped it.
func Serve(ln *net.UnixListener, token string, handover func() (map[string]*os.File, error), drain func()) error {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return err
		}
		if done, err := serveOne(ln, conn, token, handover, drain); done {
			return err
		}
	}
}

func serveOne(ln *net.UnixListener, conn *net.UnixConn, token string, handover func() (map[string]*os.File, error), drain func()) (done bool, err error) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return false, nil
	}
	var m message
	if json.Unmarshal(line, &m) != nil || m.Op != "takeover" {
		_ = json.NewEncoder(conn).Encode(message{Error: "unknown request"})
		return false, nil
	}
	if subtle.ConstantTimeCompare([]byte(m.Token), []byte(token)) != 1 {
		_ = json.NewEncoder(conn).Encode(message{Error: "bad token"})
		return false, nil
	}

	// From here on, the listeners are gone: this hub drains and ends,
	// whether the new hub gets them or not.
	files, err := handover()
	if ctl, cerr := Release(ln); cerr == nil {
		files[Control] = ctl
	} else if err == nil {
		err = cerr
	}
	var names []string
	var fds []int
	for name, f := range files {
		names = append(names, name)
		fds = append(fds, int(f.Fd()))
	}
	if err == nil {
		data, _ := json.Marshal(message{Op: "listeners", Names: names})
		_, _, err = conn.WriteMsgUnix(append(data, '\n'), syscall.UnixRights(fds...), nil)
	}
	for _, f := range files {
		_ = f.Close()
	}
	drain()
	_ = conn.SetDeadline(time.Time{})
	if err == nil {
		err = json.NewEncoder(conn).Encode(message{Op: "done"})
	}
	return true, err
}
