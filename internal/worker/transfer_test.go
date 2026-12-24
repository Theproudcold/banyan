package worker

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

func newTransferWorker(t *testing.T, roots []string) (*Worker, string) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "transfer-test", t.TempDir(), t.TempDir()
	cfg.AllowedTransferRoots = roots
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return node, cfg.WorkspaceRoot
}

func transferJob(t *testing.T, node *Worker, input protocol.TransferRequest) protocol.JobResult {
	t.Helper()
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return node.execute(t.Context(), protocol.JobRequest{Kind: protocol.TransferFilesJob, Payload: payload})
}

func sendFile(name, data string) protocol.TransferFile {
	return protocol.TransferFile{Path: name, Data: data, SHA256: transfer.Digest([]byte(data))}
}

func requireTransfer(t *testing.T, job protocol.JobResult, actions ...string) {
	t.Helper()
	if job.Status != protocol.Succeeded || job.ExitCode != 0 || job.Transfer == nil || len(job.Transfer.Files) != len(actions) {
		t.Fatalf("job = %+v, transfer = %+v, wanted %v", job, job.Transfer, actions)
	}
	for i, action := range actions {
		if job.Transfer.Files[i].Action != action {
			t.Fatalf("transfer results = %+v, wanted %v", job.Transfer.Files, actions)
		}
	}
}

func requireTransferFailure(t *testing.T, job protocol.JobResult, message string) {
	t.Helper()
	if job.Status != protocol.Failed || !strings.Contains(job.Summary, message) {
		t.Fatalf("job = %+v, wanted failure mentioning %q", job, message)
	}
}

func assertTransferContent(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil || string(got) != want {
		t.Fatalf("%q = %q, want %q (%v)", name, got, want, err)
	}
}

func assertTransferMissing(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%q should be missing: %v", name, err)
	}
}

func TestTransferRoots(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	outside := t.TempDir()
	input := protocol.TransferRequest{TargetDir: outside, Files: []protocol.TransferFile{sendFile("test.txt", "safe")}}
	rejected := transferJob(t, node, input)
	requireTransferFailure(t, rejected, "allowed_transfer_roots")
	if !strings.Contains(rejected.Summary, workspace) {
		t.Fatalf("allowed_transfer_roots error missing allowed root %q: %s", workspace, rejected.Summary)
	}
	input.TargetDir = filepath.Join(workspace, "..", filepath.Base(outside))
	requireTransferFailure(t, transferJob(t, node, input), "allowed_transfer_roots")
	input.TargetDir = "new/nested"
	requireTransfer(t, transferJob(t, node, input), "written")
	assertTransferContent(t, workspace, "new/nested/test.txt", "safe")

	explicit, otherWorkspace := newTransferWorker(t, []string{outside})
	input.TargetDir = otherWorkspace
	requireTransferFailure(t, transferJob(t, explicit, input), "allowed_transfer_roots")
	input.TargetDir = outside
	if runtime.GOOS == "windows" {
		input.TargetDir = strings.ToUpper(outside)
	}
	requireTransfer(t, transferJob(t, explicit, input), "written")
	assertTransferContent(t, outside, "test.txt", "safe")

	cfg := config.Defaults()
	cfg.Token = "transfer-test"
	cfg.AllowedTransferRoots = []string{outside, " \t"}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "allowed_transfer_roots") {
		t.Fatalf("blank allowlist entry: %v", err)
	}
}

func TestTransferFilePreflightAndIdempotence(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	writeFixture(t, workspace, "regular", "existing")
	writeFixture(t, workspace, "dir/child", "existing")
	rejected := []struct {
		file protocol.TransferFile
		want string
	}{
		{sendFile("../escape", "no"), "invalid transfer path"},
		{sendFile("dir/.GIT/config", "no"), ".GIT"},
		{sendFile(".env.worker", "no"), ".env.worker"},
		{sendFile(`dir\outside`, "no"), "invalid transfer path"},
		{sendFile("file:stream", "no"), "invalid transfer path"},
		{sendFile("dir", "no"), "not a regular file"},
		{sendFile("regular/child", "no"), "not a regular file"},
		{protocol.TransferFile{Path: "bad", Data: "wrong", SHA256: strings.Repeat("0", 64)}, "SHA-256"},
		{protocol.TransferFile{Path: "bad", Data: "wrong"}, "SHA-256"},
		{protocol.TransferFile{Path: "bad", Delete: true, Data: "wrong"}, "delete cannot include"},
		{sendFile("first.txt", "duplicate"), "duplicate"},
		{sendFile("first.txt/child", "overlap"), "conflicting"},
	}
	if runtime.GOOS == "windows" {
		rejected = append(rejected, struct {
			file protocol.TransferFile
			want string
		}{sendFile("FIRST.TXT", "duplicate"), "duplicate"})
	}
	for _, tc := range rejected {
		input := protocol.TransferRequest{TargetDir: ".", Files: []protocol.TransferFile{sendFile("first.txt", "valid"), tc.file}}
		requireTransferFailure(t, transferJob(t, node, input), tc.want)
		assertTransferMissing(t, filepath.Join(workspace, "first.txt"))
	}
	input := protocol.TransferRequest{TargetDir: "missing", DryRun: true, Files: []protocol.TransferFile{sendFile("new.txt", "new")}}
	dryMissing := transferJob(t, node, input)
	requireTransfer(t, dryMissing, "would_write")
	if !dryMissing.Transfer.DryRun || dryMissing.Transfer.TotalBytes != 3 {
		t.Fatalf("dry run missing dir = %+v", dryMissing.Transfer)
	}
	assertTransferMissing(t, filepath.Join(workspace, "missing"))
	input.DryRun = false
	requireTransfer(t, transferJob(t, node, input), "written")
	assertTransferContent(t, workspace, "missing/new.txt", "new")
	requireTransferFailure(t, transferJob(t, node, protocol.TransferRequest{
		TargetDir: "missing-patch",
		DryRun:    true,
		Patch:     "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n",
	}), "target_dir")
	assertTransferMissing(t, filepath.Join(workspace, "missing-patch"))

	input.DryRun = true
	input.TargetDir = "."
	input.Files = append(input.Files, protocol.TransferFile{Path: "regular", Delete: true}, sendFile("dir/child", "existing"))
	job := transferJob(t, node, input)
	requireTransfer(t, job, "would_write", "would_delete", "unchanged")
	if !job.Transfer.DryRun || job.Transfer.TotalBytes != 11 {
		t.Fatalf("dry run = %+v", job.Transfer)
	}
	assertTransferMissing(t, filepath.Join(workspace, "new.txt"))
	assertTransferContent(t, workspace, "regular", "existing")
	input.DryRun = false
	job = transferJob(t, node, input)
	requireTransfer(t, job, "written", "deleted", "unchanged")
	if got := job.Transfer.Files[0]; got.SHA256 != input.Files[0].SHA256 || got.SizeBytes != 3 {
		t.Fatalf("new file result = %+v", got)
	}
	assertTransferMissing(t, filepath.Join(workspace, "regular"))
	assertTransferContent(t, workspace, "new.txt", "new")
	requireTransfer(t, transferJob(t, node, input), "unchanged", "unchanged", "unchanged")
	if runtime.GOOS != "windows" {
		input.Files[0].Executable = true
		requireTransfer(t, transferJob(t, node, input), "written", "unchanged", "unchanged")
		info, err := os.Stat(filepath.Join(workspace, "new.txt"))
		if err != nil || info.Mode()&0o111 == 0 {
			t.Fatalf("executable bit not set: %v (%v)", info, err)
		}
	}
}

func TestTransferSymlinkEscape(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	outside := t.TempDir()
	writeFixture(t, outside, "victim", "keep")
	for name, target := range map[string]string{"escape": outside, "link": filepath.Join(outside, "victim")} {
		if err := os.Symlink(target, filepath.Join(workspace, name)); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
	}
	input := protocol.TransferRequest{TargetDir: "escape/sub", Files: []protocol.TransferFile{sendFile("new.txt", "new")}}
	requireTransferFailure(t, transferJob(t, node, input), "target_dir")
	input.TargetDir = "."
	input.Files = []protocol.TransferFile{sendFile("escape/victim", "new")}
	requireTransferFailure(t, transferJob(t, node, input), "not a regular file")
	input.Files = []protocol.TransferFile{{Path: "link", Delete: true}}
	requireTransferFailure(t, transferJob(t, node, input), "not a regular file")
	assertTransferMissing(t, filepath.Join(outside, "sub"))
	assertTransferContent(t, outside, "victim", "keep")
}

func patchInput(target, patch string) protocol.TransferRequest {
	return protocol.TransferRequest{TargetDir: target, Patch: patch, PatchSHA256: transfer.Digest([]byte(patch))}
}

func TestTransferPatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	for _, mode := range []string{"plain", "repo", "repo subdirectory"} {
		t.Run(mode, func(t *testing.T) {
			node, workspace := newTransferWorker(t, nil)
			if mode != "plain" {
				if out, err := exec.Command("git", "init", "-q", workspace).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v (%s)", err, out)
				}
			}
			target := workspace
			if mode == "repo subdirectory" {
				target = filepath.Join(workspace, "subdir")
			}
			writeFixture(t, target, "a.txt", "before\n")
			writeFixture(t, target, "gone.txt", "remove\n")
			writeFixture(t, target, "old.txt", "move\n")
			t.Setenv("GIT_DIR", filepath.Join(workspace, "wrong"))
			t.Setenv("GIT_CONFIG_COUNT", "bad")
			patch := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-before\n+after\n" +
				"diff --git a/gone.txt b/gone.txt\ndeleted file mode 100644\n--- a/gone.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-remove\n" +
				"diff --git a/old.txt b/new.txt\nsimilarity index 100%\nrename from old.txt\nrename to new.txt\n"
			input := patchInput(target, patch)
			input.DryRun = true
			job := transferJob(t, node, input)
			requireTransfer(t, job, "would_patch", "would_patch", "would_patch", "would_patch")
			if job.Transfer.PatchApplied || !job.Transfer.DryRun || job.Transfer.PatchSHA256 != input.PatchSHA256 {
				t.Fatalf("patch dry run = %+v", job.Transfer)
			}
			assertTransferContent(t, target, "a.txt", "before\n")
			assertTransferMissing(t, filepath.Join(target, "new.txt"))
			input.DryRun = false
			job = transferJob(t, node, input)
			requireTransfer(t, job, "patched", "deleted", "patched", "deleted")
			if !job.Transfer.PatchApplied || job.Transfer.TotalBytes != 11 ||
				job.Transfer.Files[0].SHA256 != transfer.Digest([]byte("after\n")) {
				t.Fatalf("applied patch = %+v", job.Transfer)
			}
			assertTransferContent(t, target, "a.txt", "after\n")
			assertTransferContent(t, target, "new.txt", "move\n")
			assertTransferMissing(t, filepath.Join(target, "gone.txt"))
			assertTransferMissing(t, filepath.Join(target, "old.txt"))
		})
	}
}

func TestTransferRejectsUnsafePatches(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	node, workspace := newTransferWorker(t, nil)
	writeFixture(t, workspace, "a.txt", "before\n")
	change := "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-before\n+after\n"
	for _, tc := range []struct{ patch, reason string }{
		{"--- a/../escape\n+++ b/../escape\n@@ -1 +1 @@\n-first\n+second\n", "invalid transfer path"},
		{"--- a/.env.worker\n+++ b/.env.worker\n@@ -1 +1 @@\n-first\n+second\n", ".env.worker"},
		{"diff --git a/.git/config b/new.txt\nsimilarity index 100%\nrename from .git/config\nrename to new.txt\n", ".git"},
		{"diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+outside\n", "symlink mode"},
		{"diff --git a/link b/link\nnew file mode 0120000\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+outside\n", "symlink mode"},
		{change + "--- a/missing\n+++ b/missing\n@@ -1 +1 @@\n-no match\n+new\n", "git apply"},
	} {
		requireTransferFailure(t, transferJob(t, node, patchInput(".", tc.patch)), tc.reason)
		assertTransferContent(t, workspace, "a.txt", "before\n")
	}
	input := patchInput(".", change)
	input.PatchSHA256 = strings.Repeat("0", 64)
	requireTransferFailure(t, transferJob(t, node, input), "SHA-256")
	input = patchInput("missing", change)
	requireTransferFailure(t, transferJob(t, node, input), "target_dir")
	assertTransferMissing(t, filepath.Join(workspace, "missing"))
	outside := t.TempDir()
	writeFixture(t, outside, "victim", "before\n")
	if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
		t.Logf("cannot create symlink: %v", err)
	} else {
		requireTransferFailure(t, transferJob(t, node, patchInput(".", strings.ReplaceAll(change, "a.txt", "link/victim"))), "not a regular file")
		assertTransferContent(t, outside, "victim", "before\n")
	}
}

func TestConfigureTransferRootsResolvesSymlinkedMissingPath(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	target := filepath.Join(link, "future", "drop")
	_, roots, err := configureTransferRoots(base, []string{target})
	if err != nil {
		t.Fatal(err)
	}
	resolvedReal, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolvedReal, "future", "drop")
	if roots[0].resolved != want {
		t.Fatalf("resolved = %q, want %q", roots[0].resolved, want)
	}
}
