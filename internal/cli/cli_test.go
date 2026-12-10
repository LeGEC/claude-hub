package cli

import (
	"context"
	"strings"
	"testing"
)

func TestSplitAddr(t *testing.T) {
	for in, ok := range map[string]bool{
		"unix:/tmp/a.sock": true, "tcp:127.0.0.1:9": true,
		"udp:x": false, "unix:": false, "/tmp/a.sock": false, "": false,
	} {
		if _, _, err := splitAddr(in); (err == nil) != ok {
			t.Errorf("splitAddr(%q) error = %v", in, err)
		}
	}
}

func TestHubRejectsBadOptions(t *testing.T) {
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
