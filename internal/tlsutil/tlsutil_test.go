package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientConfig(t *testing.T) {
	if cfg, err := ClientConfig(" \t"); cfg != nil || err != nil {
		t.Fatalf("blank path: config %v, error %v", cfg, err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Banyan Test CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ClientConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS12 || cfg.RootCAs == nil || cfg.InsecureSkipVerify {
		t.Fatalf("unexpected client TLS settings")
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: cfg.RootCAs}); err != nil {
		t.Fatalf("configured roots do not trust the test CA: %v", err)
	}
	client, err := HTTPClient(time.Second, path, true)
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == http.DefaultTransport || !transport.TLSClientConfig.RootCAs.Equal(cfg.RootCAs) || client.Timeout != time.Second {
		t.Fatalf("unexpected HTTP client configuration")
	}
	if client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("HTTP client followed redirects when disabled")
	}
	if client, err := HTTPClient(time.Second, "", false); err != nil || client.CheckRedirect != nil {
		t.Fatalf("unexpected default redirect policy: %v", err)
	}

	if err := os.WriteFile(path, []byte("invalid PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ClientConfig(path); err == nil || !strings.Contains(err.Error(), "no valid PEM certificates") {
		t.Fatalf("invalid CA file: %v", err)
	}
	if _, err := HTTPClient(time.Second, path+".missing", false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing CA file: %v", err)
	}
}

func TestValidateServerPair(t *testing.T) {
	for _, pair := range [][2]string{{"", ""}, {"cert.pem", "key.pem"}} {
		if err := ValidateServerPair(pair[0], pair[1]); err != nil {
			t.Errorf("ValidateServerPair(%q, %q): %v", pair[0], pair[1], err)
		}
	}
	for _, pair := range [][2]string{{"cert.pem", ""}, {"", "key.pem"}} {
		if err := ValidateServerPair(pair[0], pair[1]); err == nil || err.Error() != "both tls_cert and tls_key must be set together" {
			t.Errorf("ValidateServerPair(%q, %q): %v", pair[0], pair[1], err)
		}
	}
}
