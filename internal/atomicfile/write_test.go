package atomicfile

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWritePrivateCreateOverwriteAndCleanup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")

	first := []byte("{\"v\":1}\n")
	if err := WritePrivate(target, first); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("unexpected content after create: %q (%v)", got, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("mode = %o, want 0600", mode)
		}
	}

	second := []byte("{\"v\":2,\"ok\":true}\n")
	if err := WritePrivate(target, second); err != nil {
		t.Fatalf("overwrite failed: %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil || !bytes.Equal(got, second) {
		t.Fatalf("unexpected content after overwrite: %q (%v)", got, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".banyan-") {
			t.Fatalf("stray temp file left behind: %s", entry.Name())
		}
	}
}
