package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"claude-hub/internal/handoff"
)

// certDir is where a hub keeps the certificate that it generates:
// $XDG_CONFIG_HOME/claude-hub (default ~/.config/claude-hub), or "".
func certDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "claude-hub")
}

// certValidity is the lifetime of a generated certificate. The agents pin
// it: a new one needs a new --hub-cert on the agents of other machines. A
// var for the tests.
var certValidity = 10 * 365 * 24 * time.Hour

// hubCert returns the certificate of the hub's TLS listeners, and the path
// of its certificate file: the files of --tls-cert and --tls-key, else
// hub.crt and hub.key of certDir, generated when they are missing or the
// certificate expired. A generated certificate is for localhost, the host
// name, the loopback addresses and hosts.
func hubCert(certFile, keyFile string, hosts []string) (tls.Certificate, string, error) {
	if (certFile == "") != (keyFile == "") {
		return tls.Certificate{}, "", errors.New("--tls-cert and --tls-key go together")
	}
	if certFile != "" {
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return c, "", fmt.Errorf("--tls-cert, --tls-key: %w", err)
		}
		return c, certFile, nil
	}
	dir := certDir()
	if dir == "" {
		return tls.Certificate{}, "", errors.New("no configuration directory for the certificate: give --tls-cert and --tls-key")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, "", err
	}
	// Two hubs that start together generate one certificate.
	unlock, err := handoff.Lock(filepath.Join(dir, "hub.lock"), lockWait)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	defer unlock()
	certFile, keyFile = filepath.Join(dir, "hub.crt"), filepath.Join(dir, "hub.key")
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	switch {
	case err == nil && time.Now().Before(c.Leaf.NotAfter):
		return c, certFile, nil
	case err == nil:
		log.Printf("TLS: %s expired on %s: generating a new certificate", certFile, c.Leaf.NotAfter.Format(time.DateOnly))
	case errors.Is(err, os.ErrNotExist):
		log.Printf("TLS: generating a self-signed certificate in %s", certFile)
	default:
		return c, "", fmt.Errorf("%s, %s: %w (remove them for a new certificate)", certFile, keyFile, err)
	}
	if err := generateCert(certFile, keyFile, hosts); err != nil {
		return tls.Certificate{}, "", err
	}
	c, err = tls.LoadX509KeyPair(certFile, keyFile)
	return c, certFile, err
}

// generateCert writes a new self-signed certificate and its key (mode 0600).
func generateCert(certFile, keyFile string, hosts []string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"claude-hub"}, CommonName: "claude-hub on " + hostname},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	for _, h := range append([]string{hostname}, hosts...) {
		if ip := net.ParseIP(h); ip != nil {
			if !ip.IsUnspecified() && !ip.IsLoopback() {
				tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			}
		} else if h != "" && h != "localhost" {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return err
	}
	return writeFileAtomic(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // an older tmp file kept its mode
		return err
	}
	return os.Rename(tmp, path)
}

// fingerprint is the SHA-256 of a certificate, in hex.
func fingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

// trustedCertFile is the file of the certificates that a client of the hub
// trusts: explicit, else the certificate that a hub of this user
// generated, if it exists, else "".
func trustedCertFile(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if dir := certDir(); dir != "" {
		if p := filepath.Join(dir, "hub.crt"); fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// clientTLS is the TLS configuration of a client of the hub. The hub must
// present one of the certificates of file (pinned: its names do not
// matter), or, with a server name, a certificate for that name that one of
// them or a root of the system signed. On a unix socket (no server name),
// only a pinned certificate is accepted.
func clientTLS(serverName, file string) (*tls.Config, error) {
	var pinned []*x509.Certificate
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("hub certificate: %w", err)
		}
		for {
			var b *pem.Block
			if b, data = pem.Decode(data); b == nil {
				break
			}
			if b.Type != "CERTIFICATE" {
				continue
			}
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return nil, fmt.Errorf("hub certificate %s: %w", file, err)
			}
			pinned = append(pinned, c)
		}
		if len(pinned) == 0 {
			return nil, fmt.Errorf("hub certificate %s: no certificate in it", file)
		}
	}
	if serverName == "" && len(pinned) == 0 {
		return nil, errors.New("TLS on a unix socket needs the hub's certificate: give --hub-cert")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	for _, c := range pinned {
		roots.AddCert(c)
	}
	return &tls.Config{
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
		// VerifyConnection does the check: a pinned certificate has no
		// name to check.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the hub sent no certificate")
			}
			leaf := cs.PeerCertificates[0]
			for _, c := range pinned {
				if leaf.Equal(c) {
					return nil
				}
			}
			if serverName == "" {
				return fmt.Errorf("the hub's certificate (SHA-256 %s) is not the one of %s", fingerprint(leaf), file)
			}
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			if _, err := leaf.Verify(x509.VerifyOptions{DNSName: serverName, Roots: roots, Intermediates: inter}); err != nil {
				return fmt.Errorf("the hub's certificate (SHA-256 %s): %w (give its certificate with --hub-cert)", fingerprint(leaf), err)
			}
			return nil
		},
	}, nil
}
