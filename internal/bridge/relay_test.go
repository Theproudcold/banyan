package bridge

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/tlsutil"
)

func TestRelayLimitsAndIdentityPersistence(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadIdentity(dir)
	if err != nil || again.Pin != first.Pin {
		t.Fatal("identity changed after reopening")
	}
	if _, err := NewRelay([]string{"bad"}, 4, 2, 1); err == nil {
		t.Fatal("invalid allowlist accepted")
	}
	r, err := NewRelay([]string{first.Pin}, 3, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !r.reserve("a") || !r.reserve("a") || r.reserve("a") || !r.reserve("b") || r.reserve("c") {
		t.Fatal("limits were not enforced")
	}
	r.release("a")
	if !r.reserve("c") {
		t.Fatal("capacity not returned")
	}
}

func TestRelayRejectsWrongHostKey(t *testing.T) {
	id, err := LoadIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRelay([]string{id.Pin}, 4, 4, 2)
	if err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	pair := fixture.TLS.Certificates[0]
	fixture.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "bridge.pem")
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- r.Serve(ctx, ln, &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	// Even a valid signature for the claim must belong to the allowlisted key.
	other, err := LoadIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := dialRelay(ctx, ln.Addr().String(), ca, other, "", nil, true); err == nil {
		c.Close()
		t.Fatal("unlisted identity accepted")
	}
	if ctx.Err() != nil {
		t.Fatal("unlisted host appeared to be registered")
	}
	client, err := tlsutil.ClientConfig(ca)
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&tls.Dialer{Config: client}).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	data, _ := proof(c.(*tls.Conn).ConnectionState())
	pub := id.cert.PrivateKey.(ed25519.PrivateKey).Public().(ed25519.PublicKey)
	sig := ed25519.Sign(other.cert.PrivateKey.(ed25519.PrivateKey), data)
	if _, err = c.Write(append(append([]byte{hostMode}, pub...), sig...)); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatal("wrong host key received a waiting slot")
	}
}

func TestInvitationInputLimits(t *testing.T) {
	for _, raw := range []string{"", Prefix + "abc", Prefix + strings.Repeat("A", 4097)} {
		if _, err := ParseInvite(raw); err == nil {
			t.Fatalf("invalid invitation accepted (%d bytes)", len(raw))
		}
	}
}
