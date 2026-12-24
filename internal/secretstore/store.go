package secretstore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"banyan/internal/atomicfile"
)

var ErrNotFound = errors.New("secret not found")

type Store interface {
	Put(ref string, secret []byte) error
	Get(ref string) ([]byte, error)
	Delete(ref string) error
	Backend() string
}

var validRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func ValidateRef(ref string) error {
	if !validRef.MatchString(ref) {
		return errors.New("invalid secret reference")
	}
	return nil
}

func NewRef(prefix string) (string, error) {
	if prefix == "" {
		prefix = "secret"
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	ref := prefix + "-" + hex.EncodeToString(random[:])
	if err := ValidateRef(ref); err != nil {
		return "", err
	}
	return ref, nil
}

func Open(dataDir string) (Store, error) {
	return openPlatformStore(dataDir)
}

// Serialize read-modify-write operations, including across reopened handles.
var fileMu sync.Mutex

type fileStore struct {
	path    string
	backend string
	seal    func([]byte) ([]byte, error)
	unseal  func([]byte) ([]byte, error)
}

func newFileStore(dataDir, name, backend string, seal, unseal func([]byte) ([]byte, error)) (*fileStore, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(dataDir, name))
	if err != nil {
		return nil, err
	}
	store := &fileStore{path: path, backend: backend, seal: seal, unseal: unseal}
	unlock, err := store.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := store.read(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *fileStore) lock() (func(), error) {
	fileMu.Lock()
	unlock, err := lockFile(s.path)
	if err != nil {
		fileMu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		fileMu.Unlock()
	}, nil
}

func (s *fileStore) Backend() string { return s.backend }

func (s *fileStore) read() (map[string][]byte, error) {
	secrets := make(map[string][]byte)
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return secrets, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.unseal(data)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return nil, err
	}
	if secrets == nil {
		return nil, errors.New("invalid secret store")
	}
	return secrets, nil
}

func (s *fileStore) write(secrets map[string][]byte) error {
	plain, err := json.Marshal(secrets)
	if err != nil {
		return err
	}
	defer clear(plain)
	data, err := s.seal(plain)
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(s.path, data)
}

func (s *fileStore) Put(ref string, secret []byte) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	secrets, err := s.read()
	if err != nil {
		return err
	}
	secrets[ref] = secret
	return s.write(secrets)
}

func (s *fileStore) Get(ref string) ([]byte, error) {
	if err := ValidateRef(ref); err != nil {
		return nil, err
	}
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	secrets, err := s.read()
	if err != nil {
		return nil, err
	}
	secret, ok := secrets[ref]
	for k, v := range secrets {
		if k != ref {
			clear(v)
		}
	}
	if !ok {
		return nil, ErrNotFound
	}
	return secret, nil
}

func (s *fileStore) Delete(ref string) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	secrets, err := s.read()
	if err != nil {
		return err
	}
	if _, ok := secrets[ref]; !ok {
		return ErrNotFound
	}
	delete(secrets, ref)
	return s.write(secrets)
}
