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
	for _, id := range []string{`id="groups"`, `id="upgrade-agents"`, `id="new-session"`, `<dialog id="new-session-dialog"`, `id="new-session-agent"`, `name="claude"`, `id="transcript"`, `id="composer"`, `id="interrupt"`, `id="stop"`, `id="resume"`, `id="requests"`, `id="upgrade"`, `<dialog id="agent-dialog"`, `id="agent-details"`, `id="agent-sessions"`, `id="agent-upgrade"`, `id="agent-stop"`, `src="markdown.js"`} {
		if !strings.Contains(string(index), id) {
			t.Errorf("index.html lacks %s", id)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found: app.js syntax not checked")
	}
	for _, f := range []string{"web/app.js", "web/markdown.js"} {
		if out, err := exec.Command(node, "--check", f).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", f, err, out)
		}
	}
	// The Markdown renderer builds the expected DOM, and never HTML from the text.
	if out, err := exec.Command(node, "testdata/markdown_test.js", "web/markdown.js").CombinedOutput(); err != nil {
		t.Errorf("markdown.js: %v\n%s", err, out)
	}
	js, _ := webFS.ReadFile("web/markdown.js")
	if strings.Contains(string(js), "innerHTML") || strings.Contains(string(js), "insertAdjacentHTML") {
		t.Error("markdown.js inserts HTML")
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

// The icons come from Font Awesome, downloaded by `task fontawesome` and
// embedded: the GUI links its style sheets, and their fonts are there.
func TestFontAwesomeEmbedded(t *testing.T) {
	index, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, css := range []string{"fontawesome.min.css", "solid.min.css", "regular.min.css"} {
		if !strings.Contains(string(index), `href="fontawesome/css/`+css+`"`) {
			t.Errorf("index.html does not link %s", css)
		}
	}
	for _, f := range []string{"VERSION", "LICENSE.txt", "css/fontawesome.min.css", "css/solid.min.css", "css/regular.min.css",
		"webfonts/fa-solid-900.woff2", "webfonts/fa-regular-400.woff2"} {
		if _, err := webFS.ReadFile("web/fontawesome/" + f); err != nil {
			t.Errorf("%v: run `task fontawesome` before the build", err)
		}
	}
}
