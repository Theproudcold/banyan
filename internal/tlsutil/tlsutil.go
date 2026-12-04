// Package tlsutil configures TLS for Banyan's HTTP and WebSocket clients.
package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

func ClientConfig(caPath string) (*tls.Config, error) {
	if strings.TrimSpace(caPath) == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read TLS CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("TLS CA file %q contains no valid PEM certificates", caPath)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, nil
}

func HTTPClient(timeout time.Duration, caPath string, noRedirect bool) (*http.Client, error) {
	cfg, err := ClientConfig(caPath)
	if err != nil {
		return nil, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport cannot be cloned")
	}
	transport := base.Clone()
	if cfg != nil {
		transport.TLSClientConfig = cfg
	}
	client := &http.Client{Timeout: timeout, Transport: transport}
	if noRedirect {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return client, nil
}

func ValidateServerPair(certPath, keyPath string) error {
	if (certPath == "") != (keyPath == "") {
		return errors.New("both tls_cert and tls_key must be set together")
	}
	return nil
}
