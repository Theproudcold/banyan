package secretstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type keychainStore struct{ service string }

var keychainMu sync.Mutex

func openPlatformStore(dataDir string) (Store, error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	service := fmt.Sprintf("banyan.ssh.%x", sha256.Sum256([]byte(dir)))
	if _, err := security("", "show-keychain-info"); err != nil {
		if _, set := os.LookupEnv("BANYAN_SECRET_KEY"); set {
			return NewEncryptedFileStore(dataDir)
		}
		if _, statErr := os.Stat(filepath.Join(dataDir, "ssh_secrets.enc")); statErr == nil {
			return NewEncryptedFileStore(dataDir)
		}
		return nil, fmt.Errorf("macOS Keychain unavailable (unlock login keychain or set BANYAN_SECRET_KEY): %w", err)
	}
	return &keychainStore{service: service}, nil
}

func security(input string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

func (s *keychainStore) Backend() string { return "macos-keychain" }

func (s *keychainStore) Put(ref string, secret []byte) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	keychainMu.Lock()
	defer keychainMu.Unlock()
	// Send the password on stdin so it never appears in the process arguments.
	password := "." + base64.StdEncoding.EncodeToString(secret)
	command := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", s.service, ref, password)
	if _, err := security(command, "-i"); err != nil {
		return fmt.Errorf("write SSH Keychain item: %w", err)
	}
	stored, err := s.getLocked(ref)
	if err != nil || !bytes.Equal(stored, secret) {
		return errors.New("could not verify SSH Keychain write")
	}
	return nil
}

func (s *keychainStore) Get(ref string) ([]byte, error) {
	if err := ValidateRef(ref); err != nil {
		return nil, err
	}
	keychainMu.Lock()
	defer keychainMu.Unlock()
	return s.getLocked(ref)
}

func (s *keychainStore) getLocked(ref string) ([]byte, error) {
	output, err := security("", "find-generic-password", "-s", s.service, "-a", ref, "-w")
	if err != nil {
		return nil, keychainError(err)
	}
	password, ok := strings.CutPrefix(strings.TrimSpace(string(output)), ".")
	if !ok {
		return nil, errors.New("invalid SSH Keychain item")
	}
	return base64.StdEncoding.DecodeString(password)
}

func (s *keychainStore) Delete(ref string) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	keychainMu.Lock()
	defer keychainMu.Unlock()
	_, err := security("", "delete-generic-password", "-s", s.service, "-a", ref)
	return keychainError(err)
}

func keychainError(err error) error {
	var exitErr *exec.ExitError
	// security returns 44 for errSecItemNotFound.
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
		return ErrNotFound
	}
	return err
}
