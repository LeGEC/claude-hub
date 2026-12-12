package e2e

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AC37: a hub takes its token and options from its configuration file; an
// agent listener of the command line adds to the ones of the file, and a
// single option of the command line wins over the file.
func TestHubConfigFile(t *testing.T) {
	dir := t.TempDir()
	fromFile, fromLine := filepath.Join(dir, "file.sock"), filepath.Join(dir, "line.sock")
	conf := filepath.Join(dir, "hub.toml")
	data := `token = "from-the-file"
[hub]
agents = ["unix:` + fromFile + `"]
http = "127.0.0.1:1"
control = ""
`
	if err := os.WriteFile(conf, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	p := startHub(t, dir, "", "--config-file", conf, "--agents", "unix:"+fromLine, "--http", "127.0.0.1:0")
	l := p.waitLine("GUI at ")
	if !strings.HasSuffix(l, "?token=from-the-file") || strings.Contains(l, ":1/") {
		t.Errorf("GUI line %q: want the token of the file, and the port of the command line", l)
	}
	for _, sock := range []string{fromFile, fromLine} {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Errorf("agent listener %s: %v", sock, err)
			continue
		}
		c.Close()
	}
}
