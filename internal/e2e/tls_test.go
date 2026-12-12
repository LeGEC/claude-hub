package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"claude-hub/internal/cli"
)

// AC38: a hub serves the GUI over HTTPS, and the agents over tls: and
// tls+unix:, with a self-signed certificate that it generates in
// $XDG_CONFIG_HOME/claude-hub; agents that trust it run sessions; the log
// goes to the file of --log.
func TestHubTLS(t *testing.T) {
	dir := t.TempDir()
	tlsAddr, sock, logFile := freePort(t), filepath.Join(dir, "agents.sock"), filepath.Join(dir, "hub.log")
	p := startHub(t, dir, "tok", "--http", "", "--https", "127.0.0.1:0",
		"--agents", "tls:"+tlsAddr, "--agents", "tls+unix:"+sock, "--log", logFile)
	base := p.waitServing()
	if !strings.HasPrefix(base, "https://") {
		t.Fatalf("GUI URL %q, want https", base)
	}
	certFile := filepath.Join(dir, "claude-hub", "hub.crt")
	pem, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatalf("generated certificate: %v", err)
	}
	if st, err := os.Stat(filepath.Join(dir, "claude-hub", "hub.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("generated key: %v, %v", st, err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	e := &env{t: t, token: "tok", base: base,
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}}

	// tls: with --hub-cert; tls+unix: with the certificate of
	// $XDG_CONFIG_HOME/claude-hub, as an agent of the hub's user.
	e.startAgentBinary(os.Args[0], t.TempDir(), "overtls", "tls:"+tlsAddr, []string{"--hub-cert", certFile})
	e.startAgentBinary(os.Args[0], t.TempDir(), "overunix", "tls+unix:"+sock, nil, "XDG_CONFIG_HOME="+dir)
	for _, name := range []string{"overtls", "overunix"} {
		id := e.startSession(name)
		s := e.events(id)
		e.send(id, "hello "+name)
		s.waitFor("echo: hello " + name)
	}

	// The commands of the host find the hub, and trust it, by the hub file.
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // the hub file names the certificate
	t.Setenv("CLAUDE_HUB_TOKEN", "")
	info, err := os.ReadFile(filepath.Join(dir, "claude-hub.json"))
	if err != nil || !strings.Contains(string(info), `"cert":"`+certFile+`"`) {
		t.Fatalf("hub file %s, %v: want the certificate", info, err)
	}
	if code := cli.Main([]string{"vk", "--stop", "--name", "overtls", "vm"}); code != 0 {
		t.Errorf("vk --stop through the hub file over HTTPS: exit code %d", code)
	}

	log, _ := os.ReadFile(logFile)
	for _, want := range []string{"agents: listening on tls:" + tlsAddr, "agents: listening on tls+unix:" + sock,
		"TLS: generating a self-signed certificate", "GUI at https://", `agent "overtls" connected`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("hub log has no %q:\n%s", want, log)
		}
	}
}

// Over TLS, the Host check against DNS rebinding is off (the browser checks
// the certificate), and the login cookie is Secure.
func TestHTTPSAuth(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewTLSServer(e.hub.Handler())
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, _ := http.NewRequest("GET", srv.URL+"/api/agents", nil)
	req.Host = "hub.example.com"
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("foreign host over TLS: %d, want 200", resp.StatusCode)
	}
	resp, err = client.Get(srv.URL + "/?token=" + e.token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var secure bool
	for _, c := range resp.Cookies() {
		secure = secure || (c.Name == "claude_hub_token" && c.Secure)
	}
	if resp.StatusCode != http.StatusSeeOther || !secure {
		t.Errorf("login over TLS: %d, secure cookie %v", resp.StatusCode, secure)
	}
}
