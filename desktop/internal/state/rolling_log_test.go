package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeRotation(t *testing.T) {
	dir := t.TempDir()
	l := rollingLog{path: filepath.Join(dir, "runtime.log"), limit: 24}
	for range 9 {
		if _, err := l.Write([]byte("PASSWORD=hidden\n")); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 4 {
		t.Fatal(len(files))
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil || strings.Contains(string(b), "hidden") || !strings.Contains(string(b), "[REDACTED]") {
			t.Fatal("rotation leaked", err)
		}
	}
}
