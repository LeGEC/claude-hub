package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"claude-hub/internal/wire"
)

// hubSide runs an agent against a scripted hub, and returns the hub's end
// of the connection after hello and welcome.
func hubSide(t *testing.T, cfg Config) *wire.Conn {
	t.Helper()
	dir, err := os.MkdirTemp("", "a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = New(cfg).Run(ctx, func() (*wire.Conn, error) {
			c, err := net.Dial("unix", ln.Addr().String())
			if err != nil {
				return nil, err
			}
			return wire.NewConn(c, c, c), nil
		})
	}()
	t.Cleanup(func() { cancel(); ln.Close(); <-done })
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	conn := wire.NewConn(c, c, c)
	hello, err := conn.Recv()
	if err != nil || hello.Type != wire.Hello || hello.OS != runtime.GOOS || hello.Arch != runtime.GOARCH ||
		hello.Upgradable != cfg.AllowSelfUpgrade {
		t.Fatalf("hello: %+v, %v", hello, err)
	}
	if err := conn.Send(wire.Frame{Type: wire.Welcome}); err != nil {
		t.Fatal(err)
	}
	return conn
}

// An agent without --allow-self-upgrade says so in hello, refuses every
// upgrade, and never asks for a binary.
func TestUpgradeNeedsFlag(t *testing.T) {
	bin := t.TempDir()
	conn := hubSide(t, Config{Name: "a", BinDir: bin}) // checks Upgradable: false in hello
	sum := strings.Repeat("ab", 32)
	for _, f := range []wire.Frame{
		{Type: wire.Upgrade, Build: sum},
		{Type: wire.Blob, Build: sum, Bytes: []byte("#!/bin/sh\nexit 0\n"), Last: true},
	} {
		if err := conn.Send(f); err != nil {
			t.Fatal(err)
		}
	}
	if f, err := conn.Recv(); err != nil || f.Type != wire.Error || !strings.Contains(f.Error, "--allow-self-upgrade") {
		t.Fatalf("answer to upgrade: %+v, %v; want an error that names --allow-self-upgrade", f, err)
	}
	if f, err := conn.Recv(); err != nil || f.Type != wire.Error || !strings.Contains(f.Error, "not asked for") {
		t.Fatalf("answer to blob: %+v, %v; want an error", f, err)
	}
	if left, _ := os.ReadDir(bin); len(left) != 0 {
		t.Errorf("files in the binary directory: %v", left)
	}
}

// AC28: the agent asks for a binary that it does not have, and refuses
// one whose hash is wrong, a part that it did not ask for, and a hash
// that is not one. It keeps nothing of a refused binary, and continues.
func TestRefusedBinary(t *testing.T) {
	bin := t.TempDir()
	conn := hubSide(t, Config{Name: "a", BinDir: bin, AllowSelfUpgrade: true})
	sum := strings.Repeat("ab", 32)
	expect := func(typ, sub string) {
		t.Helper()
		f, err := conn.Recv()
		if err != nil || f.Type != typ || !strings.Contains(f.Error+f.Build, sub) {
			t.Fatalf("got %+v, %v; want a %s frame with %q", f, err, typ, sub)
		}
	}
	send := func(f wire.Frame) {
		t.Helper()
		if err := conn.Send(f); err != nil {
			t.Fatal(err)
		}
	}

	send(wire.Frame{Type: wire.Upgrade, Build: "../../etc/passwd"})
	expect(wire.Error, "not a SHA-256")
	send(wire.Frame{Type: wire.Upgrade})
	expect(wire.Error, "not a SHA-256")
	send(wire.Frame{Type: wire.Blob, Build: sum, Bytes: []byte("x"), Last: true})
	expect(wire.Error, "not asked for")

	send(wire.Frame{Type: wire.Upgrade, Build: sum})
	expect(wire.Need, sum)
	send(wire.Frame{Type: wire.Blob, Build: sum, Bytes: []byte("#!/bin/sh\n")})
	send(wire.Frame{Type: wire.Blob, Build: sum, Bytes: []byte("exit 0\n"), Last: true})
	expect(wire.Error, "has hash")
	if left, _ := os.ReadDir(bin); len(left) != 0 {
		t.Errorf("files left of a refused binary: %v", left)
	}

	// The agent still serves: a session starts.
	send(wire.Frame{Type: wire.Start, Session: "s", Cwd: t.TempDir(), Claude: "/nonexistent/claude"})
	if f, err := conn.Recv(); err != nil || f.Type != wire.Event || f.Session != "s" {
		t.Fatalf("after the refusals: %+v, %v", f, err)
	}
}

// After an upgrade, the binary directory keeps the newest other binary
// (the previous build) and no part of a transfer.
func TestPruneBinaries(t *testing.T) {
	dir := t.TempDir()
	for i, name := range []string{"claude-hub-oldest", "claude-hub-older", "claude-hub-previous", ".part-123"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name), 0o755); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(time.Duration(i-10) * time.Hour)
		_ = os.Chtimes(path, when, when)
	}
	(&Agent{cfg: Config{BinDir: dir}}).pruneBinaries()
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "claude-hub-previous" {
		t.Errorf("left in the binary directory: %v", left)
	}
}
