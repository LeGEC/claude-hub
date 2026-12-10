package handoff

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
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

// serve runs Serve on a control socket, handing over the given listeners.
// drained receives a value when drain runs; Serve's result goes to the
// returned channel.
func serve(t *testing.T, ctl *net.UnixListener, own map[string]net.Listener, drained chan<- struct{}) <-chan error {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		res <- Serve(ctl, "tok", func() (map[string]*os.File, error) {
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
