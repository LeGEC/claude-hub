package hub

import (
	"net/http/httptest"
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
	for _, id := range []string{`id="agents"`, `id="sessions"`, `id="new-session"`, `id="new-session-open"`, `<dialog id="new-session-dialog"`, `name="claude"`, `id="transcript"`, `id="composer"`, `id="interrupt"`, `id="stop"`, `id="resume"`} {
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

// AC12: views from Claude are sandboxed, and no frame of the GUI loads a URL.
func TestViewContainment(t *testing.T) {
	js, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`setAttribute("sandbox", "allow-scripts")`, `default-src 'none'`, "frame.srcdoc"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js lacks %s", want)
		}
	}
	if strings.Contains(string(js), `allow-scripts allow-`) {
		t.Error("the view sandbox allows more than scripts")
	}
	rec := httptest.NewRecorder()
	New(Config{Token: "tok"}).Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://localhost/", nil))
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-src 'none'" {
		t.Errorf("Content-Security-Policy = %q", got)
	}
}
