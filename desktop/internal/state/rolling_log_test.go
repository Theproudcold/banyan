package state

import (
	"errors"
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

type failingMirrorWriter struct{}

func (failingMirrorWriter) Write([]byte) (int, error) {
	return 0, errors.New("invalid handle")
}

func TestRuntimeLogWriterPersistsWhenMirrorFails(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "logs", "runtime.log")
	w := runtimeLogWriter{
		primary: &rollingLog{path: logPath, limit: 1 << 20},
		mirror:  failingMirrorWriter{},
	}
	for _, line := range []string{"first startup line\n", "second line token=supersecret123\n"} {
		n, err := w.Write([]byte(line))
		if err != nil || n != len(line) {
			t.Fatalf("Write(%q) = %d, %v", line, n, err)
		}
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "first startup line") || strings.Contains(got, "supersecret123") {
		t.Fatalf("unexpected runtime log content: %q", got)
	}
}
