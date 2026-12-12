package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestSplitAddr(t *testing.T) {
	for in, want := range map[string]string{
		"unix:/tmp/a.sock": "unix /tmp/a.sock false", "tcp:127.0.0.1:9": "tcp 127.0.0.1:9 false",
		"tls:h:9": "tcp h:9 true", "tls+unix:/tmp/a.sock": "unix /tmp/a.sock true",
		"udp:x": "", "unix:": "", "tls:": "", "tls+tcp:h:9": "", "/tmp/a.sock": "", "": "",
	} {
		network, addr, useTLS, err := splitAddr(in)
		got := ""
		if err == nil {
			got = fmt.Sprint(network, " ", addr, " ", useTLS)
		}
		if got != want {
			t.Errorf("splitAddr(%q) = %q (%v), want %q", in, got, err, want)
		}
	}
}

func TestHubRejectsBadOptions(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir()) // the options are checked before the control socket is used
	for _, args := range [][]string{
		{"--launch", "noequals", "--http", "127.0.0.1:0"},
		{"--launch", "name=", "--http", "127.0.0.1:0"},
		{"--agents", "bogus", "--http", "127.0.0.1:0"},
	} {
		if err := runHub(context.Background(), args); err == nil || !strings.Contains(err.Error(), "bad") {
			t.Errorf("runHub(%q) error = %v", args, err)
		}
	}
}

func TestUsage(t *testing.T) {
	if Main(nil) != 2 || Main([]string{"nope"}) != 2 {
		t.Error("usage errors must exit 2")
	}
}

// The hub file lets `claude-hub vk` find the hub; a hub does not remove the
// file of a newer hub.
func TestHubFile(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	remove1 := writeHubFile(hubInfo{URL: "http://localhost:1", Token: "one"})
	st, err := os.Stat(hubFilePath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("hub file: %v, %v", st, err)
	}
	remove2 := writeHubFile(hubInfo{URL: "http://localhost:2", Token: "two"})
	remove1()
	if data, _ := os.ReadFile(hubFilePath()); !strings.Contains(string(data), "two") {
		t.Errorf("hub file after the first hub ended: %q", data)
	}
	remove2()
	if _, err := os.Stat(hubFilePath()); err == nil {
		t.Error("hub file not removed")
	}
	if code := Main([]string{"vk", "myvm"}); code != 1 {
		t.Errorf("vk with no hub: exit code %d, want 1", code)
	}
}
