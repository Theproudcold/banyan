package secretstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"

	"banyan/internal/atomicfile"
)

type EncryptedFileStore struct{ *fileStore }

func NewRecordCipher(dataDir string) (cipher.AEAD, error) {
	key, err := encryptionKey(dataDir)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func NewEncryptedFileStore(dataDir string) (*EncryptedFileStore, error) {
	aead, err := NewRecordCipher(dataDir)
	if err != nil {
		return nil, err
	}
	store, err := newFileStore(dataDir, "ssh_secrets.enc", "encrypted-file",
		func(data []byte) ([]byte, error) { return aead.Seal(nil, nil, data, nil), nil },
		func(data []byte) ([]byte, error) { return aead.Open(nil, nil, data, nil) })
	if err != nil {
		return nil, err
	}
	return &EncryptedFileStore{store}, nil
}

func encryptionKey(dir string) ([]byte, error) {
	if value, ok := os.LookupEnv("BANYAN_SECRET_KEY"); ok {
		key := sha256.Sum256([]byte(value))
		return key[:], nil
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	path := filepath.Join(dir, ".ssh_secret.key")
	key, err := os.ReadFile(path)
	if err == nil {
		if len(key) != 32 {
			return nil, errors.New("invalid secret store key length")
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh_secrets.enc")); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return nil, errors.New("secret store key is missing")
		}
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	key = make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := atomicfile.WritePrivate(path, key); err != nil {
		return nil, err
	}
	return key, nil
}
