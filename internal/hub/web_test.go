package hub

import (
	"os/exec"
	"strings"
	"testing"
)

// AC7: the GUI has its main parts, and app.js is valid JavaScript.
func TestWebAssets(t *testing.T) {
	index, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{`id="agents"`, `id="sessions"`, `id="new-session"`, `id="transcript"`, `id="composer"`, `id="interrupt"`, `id="stop"`, `id="resume"`} {
		if !strings.Contains(string(index), id) {
			t.Errorf("index.html lacks %s", id)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found: app.js syntax not checked")
	}
	if out, err := exec.Command(node, "--check", "web/app.js").CombinedOutput(); err != nil {
		t.Errorf("app.js: %v\n%s", err, out)
	}
}
