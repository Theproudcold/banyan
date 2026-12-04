package secretstore

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestStores(t *testing.T) {
	t.Setenv("BANYAN_SECRET_KEY", "")
	if err := os.Unsetenv("BANYAN_SECRET_KEY"); err != nil {
		t.Fatal(err)
	}
	openEncrypted := func(dir string) (Store, error) { return NewEncryptedFileStore(dir) }
	for name, open := range map[string]func(string) (Store, error){"platform": Open, "encrypted": openEncrypted} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := open(dir)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := NewRef("ssh")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(ref); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing Get: %v", err)
			}
			if err := store.Delete(ref); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing Delete: %v", err)
			}
			initial := []byte("secret-key-never-in-file")
			updated := []byte("replacement-password-never-in-file")
			if err := store.Put(ref, initial); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Delete(ref) })
			assertSecret(t, store, ref, initial)
			assertEncrypted(t, store, dir, initial)
			if err := store.Put(ref, updated); err != nil {
				t.Fatal(err)
			}
			assertEncrypted(t, store, dir, updated)
			reopened, err := open(dir)
			if err != nil {
				t.Fatal(err)
			}
			assertSecret(t, reopened, ref, updated)

			var wg sync.WaitGroup
			for i := range 8 {
				wg.Go(func() {
					handle := store
					if i%2 == 0 {
						handle = reopened
					}
					ref := fmt.Sprintf("ssh-concurrent-%d", i)
					secret := []byte("parallel-" + ref)
					if err := handle.Put(ref, secret); err != nil {
						t.Errorf("put %s: %v", ref, err)
						return
					}
					t.Cleanup(func() {
						if err := handle.Delete(ref); err != nil && !errors.Is(err, ErrNotFound) {
							t.Errorf("clean up %s: %v", ref, err)
						}
					})
					assertSecret(t, handle, ref, secret)
				})
			}
			wg.Wait()
			for i := range 8 {
				ref := fmt.Sprintf("ssh-concurrent-%d", i)
				assertSecret(t, reopened, ref, []byte("parallel-"+ref))
			}
			if err := reopened.Delete(ref); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(ref); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after Delete: %v", err)
			}
		})
	}
}

func TestEncryptedFileEnvironmentKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BANYAN_SECRET_KEY", "first encryption password")
	store, err := NewEncryptedFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put("ssh-key", []byte("private value")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".ssh_secret.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected local key: %v", err)
	}
	t.Setenv("BANYAN_SECRET_KEY", "wrong encryption password")
	if _, err := NewEncryptedFileStore(dir); err == nil {
		t.Fatal("wrong key decrypted the store")
	}
	t.Setenv("BANYAN_SECRET_KEY", "first encryption password")
	reopened, err := NewEncryptedFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertSecret(t, reopened, "ssh-key", []byte("private value"))
}

func TestRefs(t *testing.T) {
	first, err := NewRef("ssh")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewRef("ssh")
	if err != nil || second == first || ValidateRef(second) != nil {
		t.Fatalf("invalid second reference: %q, %v", second, err)
	}
	for _, invalid := range []string{"", "../secret", "ssh path", "-x", "ssh\nsecret"} {
		if err := ValidateRef(invalid); err == nil {
			t.Errorf("accepted invalid ref %q", invalid)
		}
	}
}

func assertSecret(t *testing.T, store Store, ref string, want []byte) {
	t.Helper()
	got, err := store.Get(ref)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("Get(%s) returned the wrong secret: %v", ref, err)
	}
}

func assertEncrypted(t *testing.T, store Store, dir string, secret []byte) {
	t.Helper()
	var name string
	switch store.Backend() {
	case "windows-dpapi":
		name = "ssh_secrets.dpapi"
	case "encrypted-file":
		name = "ssh_secrets.enc"
	case "macos-keychain":
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("Keychain store wrote files in the data dir: %v, %v", entries, err)
		}
		return
	default:
		t.Fatalf("unknown backend %q", store.Backend())
	}
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, secret) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(secret))) {
		t.Fatal("persisted file contains a plaintext secret")
	}
	if runtime.GOOS != "windows" {
		for _, path := range []string{path, filepath.Join(dir, ".ssh_secret.key")} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0600 {
				t.Errorf("mode for %s: %o", path, info.Mode().Perm())
			}
		}
	}
}
