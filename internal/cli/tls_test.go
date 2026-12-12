package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AC38: the hub generates its certificate once, and uses it again.
func TestHubCertGenerated(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c1, file, err := hubCert("", "", []string{"hub.example.com", "192.0.2.7", "0.0.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if file != filepath.Join(certDir(), "hub.crt") {
		t.Errorf("certificate file %s", file)
	}
	leaf := c1.Leaf
	if err := leaf.VerifyHostname("hub.example.com"); err != nil {
		t.Error(err)
	}
	for _, h := range []string{"localhost", "127.0.0.1", "192.0.2.7"} {
		if err := leaf.VerifyHostname(h); err != nil {
			t.Error(err)
		}
	}
	if st, err := os.Stat(filepath.Join(certDir(), "hub.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v, %v", st, err)
	}
	c2, _, err := hubCert("", "", nil)
	if err != nil || !c2.Leaf.Equal(leaf) {
		t.Errorf("second start: %v; same certificate: %v", err, err == nil && c2.Leaf.Equal(leaf))
	}

	// An expired certificate is replaced.
	defer func(v time.Duration) { certValidity = v }(certValidity)
	certValidity = -time.Minute
	if err := generateCert(filepath.Join(certDir(), "hub.crt"), filepath.Join(certDir(), "hub.key"), nil); err != nil {
		t.Fatal(err)
	}
	certValidity = time.Hour
	c3, _, err := hubCert("", "", nil)
	if err != nil || !time.Now().Before(c3.Leaf.NotAfter) {
		t.Errorf("after expiry: %v, %v", c3.Leaf, err)
	}

	// Files that do not load are an error: the hub does not replace them.
	if err := os.WriteFile(filepath.Join(certDir(), "hub.key"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hubCert("", "", nil); err == nil || !strings.Contains(err.Error(), "remove them") {
		t.Errorf("bad key file: %v", err)
	}
}

func TestHubCertFiles(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	if err := generateCert(certFile, keyFile, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, file, err := hubCert(certFile, keyFile, nil); err != nil || file != certFile {
		t.Errorf("given files: %s, %v", file, err)
	}
	if fileExists(filepath.Join(certDir(), "hub.crt")) {
		t.Error("a certificate was generated")
	}
	if _, _, err := hubCert(certFile, "", nil); err == nil {
		t.Error("--tls-cert without --tls-key: no error")
	}
}

// tlsServer serves TLS with cert on ln, and answers each connection "ok".
func tlsServer(t *testing.T, ln net.Listener, cert tls.Certificate) {
	t.Helper()
	tl := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	t.Cleanup(func() { tl.Close() })
	go func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("ok"))
			c.Close()
		}
	}()
}

func dialTLS(network, addr, serverName, trust string) error {
	conf, err := clientTLS(serverName, trust)
	if err != nil {
		return err
	}
	c, err := tls.Dial(network, addr, conf)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = io.ReadAll(c)
	return err
}

func newCert(t *testing.T, name string) (tls.Certificate, string) {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	if err := generateCert(certFile, keyFile, nil); err != nil {
		t.Fatal(err)
	}
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return c, certFile
}

// A client of the hub accepts the pinned certificate, whatever its names,
// on TCP and on a unix socket, and refuses another one.
func TestClientTLSPinned(t *testing.T) {
	cert, certFile := newCert(t, "hub")
	_, otherFile := newCert(t, "other")
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsServer(t, tcp, cert)
	sock := filepath.Join(t.TempDir(), "s")
	unix, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	tlsServer(t, unix, cert)

	if err := dialTLS("tcp", tcp.Addr().String(), "not-in-the-cert.example", certFile); err != nil {
		t.Errorf("pinned over TCP: %v", err)
	}
	if err := dialTLS("unix", sock, "", certFile); err != nil {
		t.Errorf("pinned over unix: %v", err)
	}
	if err := dialTLS("tcp", tcp.Addr().String(), "localhost", otherFile); err == nil {
		t.Error("another certificate over TCP: accepted")
	}
	if err := dialTLS("unix", sock, "", otherFile); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("another certificate over unix: %v", err)
	}
	if _, err := clientTLS("", ""); err == nil || !strings.Contains(err.Error(), "--hub-cert") {
		t.Errorf("unix with nothing to trust: %v", err)
	}
}

// With a CA in the file, the hub's certificate must be signed by it and
// name the host; on a unix socket, where there is no name, a CA is not
// enough.
func TestClientTLSCA(t *testing.T) {
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, _ := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	ca, _ = x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"hub.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsServer(t, ln, cert)
	if err := dialTLS("tcp", ln.Addr().String(), "hub.test", caFile); err != nil {
		t.Errorf("signed by the CA, right name: %v", err)
	}
	if err := dialTLS("tcp", ln.Addr().String(), "other.test", caFile); err == nil {
		t.Error("signed by the CA, wrong name: accepted")
	}
	sock := filepath.Join(t.TempDir(), "s")
	unix, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	tlsServer(t, unix, cert)
	if err := dialTLS("unix", sock, "", caFile); err == nil {
		t.Error("CA only, over unix: accepted")
	}
}

// A command of the host calls a hub that serves only HTTPS: it trusts the
// certificate that the hub file names.
func TestCallHTTPS(t *testing.T) {
	cert, certFile := newCert(t, "hub")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get("Authorization")))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	got, err := hubInfo{URL: srv.URL, Token: "tok", Cert: certFile}.call(t.Context(), "GET", "/", nil)
	if err != nil || string(got) != "Bearer tok" {
		t.Errorf("call: %q, %v", got, err)
	}
	if _, err := (hubInfo{URL: srv.URL, Token: "tok"}).call(t.Context(), "GET", "/", nil); err == nil {
		t.Error("call with no certificate to trust: no error")
	}
}

func TestSetLog(t *testing.T) {
	defer log.SetOutput(os.Stderr)
	file := filepath.Join(t.TempDir(), "hub.log")
	for _, to := range []string{file, file} { // appended
		if err := setLog(to); err != nil {
			t.Fatal(err)
		}
		log.Print("line")
	}
	if data, _ := os.ReadFile(file); strings.Count(string(data), "line") != 2 {
		t.Errorf("log file: %q", data)
	}
	if setLog("stdout"); log.Writer() != os.Stdout {
		t.Error("stdout")
	}
	if setLog("stderr"); log.Writer() != os.Stderr {
		t.Error("stderr")
	}
	if err := setLog(filepath.Join(t.TempDir(), "no", "dir", "x.log")); err == nil {
		t.Error("log in a missing directory: no error")
	}
}

func TestHubTLSOptions(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	_, certFile := newCert(t, "hub")
	for _, c := range []struct {
		args []string
		want string // "" for ok
	}{
		{[]string{"--http", ""}, "no GUI listener"},
		{[]string{"--tls-cert", certFile, "--tls-key", certFile}, "are for --https"},
		{[]string{"--https", "127.0.0.1:0", "--tls-cert", certFile}, "go together"},
		{[]string{"--agents", "tls+unix:/tmp/x", "--tls-cert", certFile, "--tls-key", strings.TrimSuffix(certFile, ".crt") + ".none"}, "--tls-cert"},
		{[]string{"--http", "", "--https", "127.0.0.1:0", "--agents", "tls:127.0.0.1:0"}, ""},
	} {
		err := runHub(t.Context(), append(c.args, "--no-config", "--check"))
		if (c.want == "" && err != nil) || (c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want))) {
			t.Errorf("hub %q: %v, want %q", c.args, err, c.want)
		}
	}
}
