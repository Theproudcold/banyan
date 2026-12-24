package transfer

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"banyan/internal/protocol"
)

func TestValidatePathAndLocation(t *testing.T) {
	for _, ok := range []string{"a.txt", "sub/dir/file.go", "docs/readme.md"} {
		if err := ValidatePath(ok); err != nil {
			t.Errorf("ValidatePath(%q) unexpected error: %v", ok, err)
		}
	}
	invalid := []string{
		"", ".", "../escape", "sub/../escape", ".git/config", "a/.GIT/index",
		".env.worker", "a/.ENV.WORKER", `a\b`, "a:b", "a\x00b",
	}
	if runtime.GOOS == "windows" {
		invalid = append(invalid, "PROGRA~1/a", "trail.", "trail ", "bad<name")
	}
	for _, bad := range invalid {
		if err := ValidatePath(bad); err == nil {
			t.Errorf("ValidatePath(%q) expected error", bad)
		}
	}

	if err := ValidateLocation(filepath.Join(t.TempDir(), ".git", "hooks")); err == nil {
		t.Fatal("expected .git location rejection")
	}
	if err := ValidateLocation(filepath.Join(t.TempDir(), "project")); err != nil {
		t.Fatalf("valid location rejected: %v", err)
	}
}

func TestValidatePathsConflictsAndDuplicates(t *testing.T) {
	if err := ValidatePaths([]string{"a/b.txt", "a/c.txt", "d.txt"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidatePaths([]string{"dup.txt", "dup.txt"}); err == nil {
		t.Fatal("expected duplicate path error")
	}
	if runtime.GOOS == "windows" {
		if err := ValidatePaths([]string{"File.txt", "file.txt"}); err == nil {
			t.Fatal("expected case-insensitive duplicate error on Windows")
		}
	}
	if err := ValidatePaths([]string{"dir", "dir/child.txt"}); err == nil {
		t.Fatal("expected parent/child conflict error")
	}
}

func TestDecodeValidation(t *testing.T) {
	payload := []byte("hello transfer")
	sum := Digest(payload)
	if raw, gotSum, err := Decode(string(payload), "utf8", sum, 64, true); err != nil || !bytes.Equal(raw, payload) || gotSum != sum {
		t.Fatalf("utf8 decode failed: %q %q %v", raw, gotSum, err)
	}
	b64 := base64.StdEncoding.EncodeToString(payload)
	if raw, _, err := Decode(b64, "base64", strings.ToUpper(sum), 64, true); err != nil || !bytes.Equal(raw, payload) {
		t.Fatalf("base64 decode failed: %q %v", raw, err)
	}
	if _, _, err := Decode(b64, "base64", strings.Repeat("0", 64), 64, true); err == nil {
		t.Fatal("expected SHA mismatch error")
	}
	if _, _, err := Decode(string(payload), "utf8", "", 4, false); err == nil {
		t.Fatal("expected size limit error")
	}
	if _, _, err := Decode(string(payload), "hex", "", 64, false); err == nil {
		t.Fatal("expected unsupported encoding error")
	}
	if _, _, err := Decode(string([]byte{0xff, 0xfe}), "utf8", "", 64, false); err == nil {
		t.Fatal("expected invalid UTF-8 error")
	}
}

func TestValidateFetchRequest(t *testing.T) {
	valid := []protocol.FetchFilesRequest{
		{Mode: "list", SourceDir: ".", MaxDepth: 2, Limit: 50, Glob: "*.go"},
		{Mode: "read", SourceDir: ".", Path: "a/b.txt", Offset: 1, Limit: 10, Grep: "foo"},
		{Mode: "read", SourceDir: ".", Path: "a/b.txt", Tail: true, Limit: 10},
		{Mode: "read", SourceDir: ".", Path: "a/b.png", Raw: true},
		{Mode: "pull", SourceDir: ".", Paths: []string{"a.txt", "b/c.txt"}, DryRun: true},
	}
	for _, req := range valid {
		if err := ValidateFetchRequest(req); err != nil {
			t.Errorf("ValidateFetchRequest(%+v) unexpected error: %v", req, err)
		}
	}
	invalid := []protocol.FetchFilesRequest{
		{Mode: "unknown", SourceDir: "."},
		{Mode: "list", SourceDir: ""},
		{Mode: "list", SourceDir: ".", Path: "a.txt"},
		{Mode: "list", SourceDir: ".", MaxDepth: 6},
		{Mode: "read", SourceDir: ".", Path: "a.txt", Offset: 2, Tail: true},
		{Mode: "read", SourceDir: ".", Path: "a.txt", Raw: true, Limit: 5},
		{Mode: "pull", SourceDir: ".", Paths: nil},
		{Mode: "pull", SourceDir: ".", Paths: []string{".git/config"}},
	}
	for _, req := range invalid {
		if err := ValidateFetchRequest(req); err == nil {
			t.Errorf("ValidateFetchRequest(%+v) expected error", req)
		}
	}
}

func TestOpenDirectoryWriteAndLstatRejectSymlink(t *testing.T) {
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := WriteFile(root, "nested/dir/hello.txt", strings.NewReader("world"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	info, err := LstatFile(root, "nested/dir/hello.txt")
	if err != nil {
		t.Fatalf("LstatFile failed: %v", err)
	}
	f, err := OpenFile(root, "nested/dir/hello.txt", info)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	_ = f.Close()

	child, err := OpenDirectory(root, "nested/dir", false)
	if err != nil {
		t.Fatalf("OpenDirectory failed: %v", err)
	}
	child.Close()

	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "link.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LstatFile(root, "link.txt"); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("expected ErrNotRegular for symlink, got %v", err)
	}
}
