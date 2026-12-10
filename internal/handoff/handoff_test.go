package handoff

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func listenUnix(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.(*net.UnixListener)
}

// The watch of the tests: short, and the listeners that a failed watch
// took back go to takenBack.
var (
	watchReady     = 300 * time.Millisecond
	watchProbation = 300 * time.Millisecond
	takenBack      = make(chan map[string]net.Listener, 16) // room for a test that fails
)

// serve runs Serve on a control socket, handing over the given listeners.
// drained receives a value when drain runs; Serve's result goes to the
// returned channel.
func serve(t *testing.T, ctl *net.UnixListener, own map[string]net.Listener, drained chan<- struct{}) <-chan error {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		s, err := Serve(ctl, "tok", func() (map[string]*os.File, error) {
			files := map[string]*os.File{}
			for name, ln := range own {
				f, err := Release(ln)
				if err != nil {
					return files, err
				}
				files[name] = f
			}
			return files, nil
		}, func() { drained <- struct{}{} })
		if s != nil {
			if err = s.Watch(watchReady, watchProbation); err == nil {
				s.Close()
			} else if back, berr := s.TakeBack(time.Second); berr == nil {
				takenBack <- back
			}
		}
		res <- err
	}()
	return res
}

// The listeners pass to the new owner with the connections that wait in
// their backlog; the unix socket file stays; drain runs before done.
func TestHandoff(t *testing.T) {
	dir := t.TempDir()
	ctlPath := filepath.Join(dir, "ctl")
	ctl := listenUnix(t, ctlPath)
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "agents")
	unix := listenUnix(t, sockPath)
	drained := make(chan struct{}, 1)
	res := serve(t, ctl, map[string]net.Listener{"http": tcp, "agents": unix}, drained)

	tk, err := Request(ctlPath, "tok", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer tk.Close()
	// A client that connects after the release waits in the backlog.
	client, err := net.Dial("tcp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("drain not called")
	}
	if err := tk.Wait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := tk.Ready(); err != nil {
		t.Fatal(err)
	}
	tk.Release()
	if err := <-res; err != nil {
		t.Fatalf("Serve: %v", err)
	}

	for _, name := range []string{"http", "agents", Control} {
		if tk.Listeners[name] == nil {
			t.Fatalf("listener %q not handed over: %v", name, tk.Listeners)
		}
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("unix socket file: %v", err)
	}
	if _, err := os.Stat(ctlPath); err != nil {
		t.Fatalf("control socket file: %v", err)
	}
	got, err := tk.Listeners["http"].Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	_, _ = client.Write([]byte("x"))
	b := make([]byte, 1)
	if _, err := io.ReadFull(got, b); err != nil || b[0] != 'x' {
		t.Fatalf("waiting connection: %q, %v", b, err)
	}
	c, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("inherited unix socket: %v", err)
	}
	c.Close()
}

// A bad token is refused, and the hub still answers the next request.
func TestBadToken(t *testing.T) {
	ctlPath := filepath.Join(t.TempDir(), "ctl")
	ctl := listenUnix(t, ctlPath)
	drained := make(chan struct{}, 1)
	res := serve(t, ctl, nil, drained)

	if _, err := Request(ctlPath, "wrong", time.Second); !errors.Is(err, ErrRefused) {
		t.Fatalf("bad token: %v, want ErrRefused", err)
	}
	tk, err := Request(ctlPath, "tok", time.Second)
	if err != nil {
		t.Fatalf("after a refusal: %v", err)
	}
	defer tk.Close()
	if err := tk.Wait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := tk.Ready(); err != nil {
		t.Fatal(err)
	}
	tk.Release()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

func TestNoHub(t *testing.T) {
	dir := t.TempDir()
	if _, err := Request(filepath.Join(dir, "missing"), "tok", time.Second); !errors.Is(err, ErrNoHub) {
		t.Fatalf("missing socket: %v", err)
	}
	path := filepath.Join(dir, "stale")
	ln := listenUnix(t, path)
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if _, err := Request(path, "tok", time.Second); !errors.Is(err, ErrNoHub) {
		t.Fatalf("socket file with no listener: %v", err)
	}
}

// A listener that never answers is stale; its process is this one, so
// Kill must not signal it.
func TestStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctl")
	listenUnix(t, path) // never accepts
	start := time.Now()
	_, err := Request(path, "tok", 200*time.Millisecond)
	var stale *StaleError
	if !errors.As(err, &stale) {
		t.Fatalf("got %v, want *StaleError", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Request took %v", d)
	}
	if stale.PID != os.Getpid() || stale.UID != os.Getuid() {
		t.Fatalf("peer = pid %d uid %d, want this process", stale.PID, stale.UID)
	}
	stale.Kill(time.Millisecond) // must return without signalling us
}

// rawTakeover plays a new hub on the control socket: it sends the request
// line, and reads the listeners and done.
func rawTakeover(t *testing.T, path, request string) *net.UnixConn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn := c.(*net.UnixConn)
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Write([]byte(request + "\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, fds, rest, err := readWithFiles(conn)
	closeAll(fds)
	if err != nil || !strings.Contains(string(line), "listeners") {
		t.Fatalf("answer %q, %v", line, err)
	}
	if !strings.Contains(string(rest), "done") {
		buf := make([]byte, 100)
		n, _ := conn.Read(buf)
		if !strings.Contains(string(buf[:n]), "done") {
			t.Fatalf("no done: %q", buf[:n])
		}
	}
	return conn
}

// AC24, AC25: the old hub takes the listeners back from a new hub that
// sends no ready, or that ends without release; it exits after release, at
// the end of the probation, and (AC26) for a request with no version.
func TestWatch(t *testing.T) {
	for _, c := range []struct {
		name     string
		request  string
		act      func(conn *net.UnixConn)
		takeBack bool
	}{
		{"no version", `{"op":"takeover","token":"tok"}`, func(conn *net.UnixConn) { conn.Close() }, false},
		{"closed before ready", `{"op":"takeover","token":"tok","version":2}`, func(conn *net.UnixConn) { conn.Close() }, true},
		{"silent", `{"op":"takeover","token":"tok","version":2}`, func(conn *net.UnixConn) {}, true},
		{"closed in the probation", `{"op":"takeover","token":"tok","version":2}`, func(conn *net.UnixConn) {
			_, _ = conn.Write([]byte(`{"op":"ready"}` + "\n"))
			conn.Close()
		}, true},
		{"release", `{"op":"takeover","token":"tok","version":2}`, func(conn *net.UnixConn) {
			_, _ = conn.Write([]byte(`{"op":"ready"}` + "\n" + `{"op":"release"}` + "\n"))
			conn.Close()
		}, false},
		{"probation over", `{"op":"takeover","token":"tok","version":2}`, func(conn *net.UnixConn) {
			_, _ = conn.Write([]byte(`{"op":"ready"}` + "\n"))
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			ctlPath := filepath.Join(dir, "ctl")
			tcp, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := tcp.Addr().String()
			res := serve(t, listenUnix(t, ctlPath), map[string]net.Listener{"http": tcp}, make(chan struct{}, 1))
			c.act(rawTakeover(t, ctlPath, c.request))
			err = <-res
			if !c.takeBack {
				if err != nil {
					t.Fatalf("watch: %v", err)
				}
				if conn, err := net.Dial("tcp", addr); err == nil {
					conn.Close()
					t.Error("the old hub still holds the listener")
				}
				return
			}
			if !errors.Is(err, ErrSuccessorFailed) {
				t.Fatalf("watch: %v, want ErrSuccessorFailed", err)
			}
			back := <-takenBack
			defer func() {
				for _, ln := range back {
					ln.Close()
				}
			}()
			if back["http"] == nil || back[Control] == nil {
				t.Fatalf("listeners taken back: %v", back)
			}
			// The same sockets: a client of the old address is accepted.
			client, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			got, err := back["http"].Accept()
			if err != nil {
				t.Fatal(err)
			}
			got.Close()
			if c, err := net.Dial("unix", ctlPath); err != nil {
				t.Errorf("control socket after the take back: %v", err)
			} else {
				c.Close()
			}
		})
	}
}
