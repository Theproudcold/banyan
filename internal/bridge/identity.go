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
	"sync"
	"time"
)

type Identity struct {
	cert tls.Certificate
	Pin  string
}

type cachedIdentity struct {
	modTime  time.Time
	size     int64
	identity *Identity
}

var (
	identityMu    sync.Mutex
	identityCache = make(map[string]cachedIdentity)
)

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
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(absDir, "device.ed25519")
	identityMu.Lock()
	defer identityMu.Unlock()
	if info, err := os.Stat(path); err == nil {
		if entry, ok := identityCache[absDir]; ok && entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
			return entry.identity, nil
		}
	}
	seed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		seed = make([]byte, ed25519.SeedSize)
		if _, err = rand.Read(seed); err != nil {
			return nil, err
		}
		tmp, e := os.CreateTemp(absDir, ".device.ed25519-*")
		if e != nil {
			clear(seed)
			return nil, e
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		_, err = tmp.Write(seed)
		err = errors.Join(err, tmp.Sync(), tmp.Close())
		if err != nil {
			clear(seed)
			return nil, err
		}
		if linkErr := os.Link(tmpName, path); linkErr != nil {
			if errors.Is(linkErr, os.ErrExist) {
				clear(seed)
				seed, err = os.ReadFile(path)
			} else if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
				if renameErr := os.Rename(tmpName, path); renameErr != nil {
					clear(seed)
					return nil, renameErr
				}
			} else {
				clear(seed)
				seed, err = os.ReadFile(path)
			}
		}
	}
	if err != nil {
		clear(seed)
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		clear(seed)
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
	id := &Identity{cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, Pin: fingerprint(pub)}
	if info, err := os.Stat(path); err == nil {
		identityCache[absDir] = cachedIdentity{modTime: info.ModTime(), size: info.Size(), identity: id}
	}
	return id, nil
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
