package hub

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

func TestPrepareInlineTransfer(t *testing.T) {
	binary := []byte{0, 0xff}
	digest := transfer.Digest(binary)
	input := protocol.TransferRequest{
		TargetDir: ".",
		Files: []protocol.TransferFile{
			{Path: "binary", Data: base64.StdEncoding.EncodeToString(binary), Encoding: "base64", SHA256: strings.ToUpper(digest)},
			{Path: "empty"},
		},
	}
	got, err := prepareTransfer(t.Context(), input)
	if err != nil || len(got.Files) != 2 || got.Files[0].SHA256 != digest ||
		got.Files[1].SHA256 != transfer.Digest(nil) || got.Files[1].Encoding != "base64" {
		t.Fatalf("prepared transfer = %+v (%v)", got, err)
	}
	for _, tc := range []struct {
		files []protocol.TransferFile
		want  string
	}{
		{[]protocol.TransferFile{{Path: "bad", Data: "!", Encoding: "base64"}}, "invalid base64"},
		{[]protocol.TransferFile{{Path: "gone", Delete: true, SHA256: digest}}, "delete cannot include"},
		{[]protocol.TransferFile{{Path: "same"}, {Path: "same"}}, "duplicate"},
		{[]protocol.TransferFile{{Path: "child/leaf"}, {Path: "child"}}, "conflicting"},
		{[]protocol.TransferFile{{Path: "large", Data: strings.Repeat("x", transfer.MaxFileBytes+1)}}, "exceeds"},
	} {
		input.Files = tc.files
		if _, err := prepareTransfer(t.Context(), input); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("invalid inline transfer: %v, wanted %q", err, tc.want)
		}
	}
}

func TestPrepareSourceSymlink(t *testing.T) {
	source, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(source, "link")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	input := protocol.TransferRequest{TargetDir: ".", SourceDir: source, Paths: []string{"link/secret"}}
	if _, err := prepareTransfer(t.Context(), input); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("explicit symlink ancestor: %v", err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	if _, err := transfer.Git(t.Context(), source, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	input.Paths, input.GitDirty = nil, true
	got, err := prepareTransfer(t.Context(), input)
	if err != nil || len(got.Files) != 0 || len(got.Warnings) != 1 ||
		!strings.Contains(got.Warnings[0], "link") || got.SourceDir != "" || got.GitDirty || len(got.Paths) != 0 {
		t.Fatalf("Git symlink collection: %+v (%v)", got, err)
	}
}

func TestArtifactTailQueryValidation(t *testing.T) {
	for _, tc := range []struct{ query, want string }{
		{"tail=bogus", "tail must be a boolean"},
		{"tail=true&offset=1", "offset and tail cannot be combined"},
		{"tail=true&offset=", "offset and tail cannot be combined"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/artifacts/node/example?"+tc.query, nil)
		req.SetPathValue("artifactID", "example")
		rec := httptest.NewRecorder()
		new(Hub).serveArtifact(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("query %q returned HTTP %d (%s)", tc.query, rec.Code, rec.Body)
		}
	}
}
