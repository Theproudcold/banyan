package secretstore

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"banyan/internal/atomicfile"
	"golang.org/x/crypto/scrypt"
)

const (
	secretHeader   = "BSEC1"
	secretSaltSize = 16
	scryptN        = 32768
	scryptR        = 8
	scryptP        = 1
)

type EncryptedFileStore struct{ *fileStore }

func NewRecordCipher(dataDir string) (cipher.AEAD, error) {
	return NewRecordCipherWithState(dataDir, nil)
}

func NewRecordCipherWithState(dataDir string, hasExisting func() (bool, error)) (cipher.AEAD, error) {
	if value, ok := os.LookupEnv("BANYAN_SECRET_KEY"); ok {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("BANYAN_SECRET_KEY must not be empty")
		}
		return &saltedAEAD{passphrase: []byte(value)}, nil
	}
	key, err := encryptionKey(dataDir, hasExisting)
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
	aead, err := NewRecordCipherWithState(dataDir, func() (bool, error) {
		_, err := os.Stat(filepath.Join(dataDir, "ssh_secrets.enc"))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	})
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

type saltedAEAD struct {
	passphrase []byte
}

func (a *saltedAEAD) NonceSize() int { return 0 }

func (a *saltedAEAD) Overhead() int {
	return len(secretHeader) + secretSaltSize + 12 + 16
}

func (a *saltedAEAD) Seal(dst, _ []byte, plaintext, additionalData []byte) []byte {
	salt := make([]byte, secretSaltSize)
	if _, err := rand.Read(salt); err != nil {
		panic(err)
	}
	key, err := scrypt.Key(a.passphrase, salt, scryptN, scryptR, scryptP, 32)
	if err != nil {
		panic(err)
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	out := make([]byte, 0, len(dst)+len(secretHeader)+secretSaltSize+len(plaintext)+28)
	out = append(out, dst...)
	out = append(out, secretHeader...)
	out = append(out, salt...)
	return gcm.Seal(out, nil, plaintext, additionalData)
}

func (a *saltedAEAD) Open(dst, _ []byte, ciphertext, additionalData []byte) ([]byte, error) {
	var key []byte
	var payload []byte
	if bytes.HasPrefix(ciphertext, []byte(secretHeader)) && len(ciphertext) >= len(secretHeader)+secretSaltSize {
		salt := ciphertext[len(secretHeader) : len(secretHeader)+secretSaltSize]
		payload = ciphertext[len(secretHeader)+secretSaltSize:]
		var err error
		key, err = scrypt.Key(a.passphrase, salt, scryptN, scryptR, scryptP, 32)
		if err != nil {
			return nil, err
		}
	} else {
		// Backward-compatible read for pre-KDF SHA-256 ciphertexts.
		sum := sha256.Sum256(a.passphrase)
		key = sum[:]
		payload = ciphertext
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(dst, nil, payload, additionalData)
}

func encryptionKey(dir string, hasExisting func() (bool, error)) ([]byte, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, ".ssh_secret.key")
	fileMu.Lock()
	defer fileMu.Unlock()
	unlock, err := lockFile(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	if hasExisting != nil {
		exists, err := hasExisting()
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, errors.New("secret store key is missing")
		}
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
