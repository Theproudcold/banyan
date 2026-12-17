// Package bridge connects Banyan endpoints through a direct upgrade or an
// outbound rendezvous. Both routes carry the same pinned TLS session.
package bridge

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

type Identity struct {
	cert tls.Certificate
	Pin  string
}

func fingerprint(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func ValidPin(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

func LoadIdentity(dir string) (*Identity, error) {
	if dir == "" {
		return nil, errors.New("device identity requires data_dir")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "device.ed25519")
	seed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		seed = make([]byte, ed25519.SeedSize)
		rand.Read(seed)
		f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, e
		}
		_, err = f.Write(seed)
		err = errors.Join(err, f.Sync(), f.Close())
	}
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid device identity, restore device.ed25519 from backup")
	}
	key := ed25519.NewKeyFromSeed(seed)
	clear(seed)
	pub := key.Public().(ed25519.PublicKey)
	now := time.Now()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(10, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, key)
	if err != nil {
		return nil, err
	}
	return &Identity{cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, Pin: fingerprint(pub)}, nil
}

func PeerPin(state *tls.ConnectionState) string {
	if state == nil || len(state.PeerCertificates) != 1 {
		return ""
	}
	pub, ok := state.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return ""
	}
	return fingerprint(pub)
}

func (id *Identity) clientTLS(pin string) *tls.Config {
	// Direct trust in the invited public key replaces Web PKI for this inner
	// stream only. TLS 1.3 still requires proof of possession on both ends.
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{id.cert}, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if !ValidPin(pin) || PeerPin(&state) != pin {
				return errors.New("Hub identity mismatch")
			}
			return nil
		}}
}
