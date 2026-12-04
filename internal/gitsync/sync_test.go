package gitsync

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOverlayTransfersLocalGitAndPreservesWorkerData(t *testing.T) {
	source := initRepository(t)
	write(t, source, "tracked.txt", []byte("source dirty\n"))
	write(t, source, "nested/overlay.txt", []byte("untracked overlay\n"))
	write(t, source, "staged.txt", []byte("staged addition\n"))
	write(t, source, "binary.dat", []byte{0, 0xff, 3, 17})
	testGit(t, source, "add", "staged.txt")
	write(t, source, "large.bin", make([]byte, maxOverlayFile+1))
	write(t, source, "node_modules/source.txt", []byte("ignored at source"))

	snapshot, err := PrepareSnapshot(source, true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Branch != "main" || len(snapshot.Untracked) != 1 ||
		snapshot.Untracked[0].Path != "nested/overlay.txt" ||
		len(snapshot.Warnings) != 1 || !strings.Contains(snapshot.Warnings[0], "large.bin") ||
		!bytes.Contains(snapshot.DiffPatch, []byte("GIT binary patch")) ||
		!bytes.Contains(snapshot.DiffPatch, []byte("staged addition")) {
		t.Fatalf("unexpected overlay snapshot: %+v", snapshot)
	}
	again, err := PrepareSnapshot(filepath.Join(source, "nested"), true)
	if err != nil || again.SnapshotHash != snapshot.SnapshotHash || again.RepoID != snapshot.RepoID {
		t.Fatalf("snapshot hash or repository identity changed: %+v %v", again, err)
	}

	workerRoot := t.TempDir()
	manager, err := NewManager(workerRoot)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(workerRoot, snapshot.RepoID)
	write(t, dir, "node_modules/keep.txt", []byte("cached package"))
	write(t, dir, ".env.worker", []byte("LOCAL_ONLY=yes"))
	if has, err := manager.HasHEAD(t.Context(), snapshot.RepoID, snapshot.HEAD); err != nil || has {
		t.Fatalf("initial Git probe: %v %v", has, err)
	}
	if err := AddBundle(t.Context(), source, snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Bundle == "" || snapshot.SnapshotHash != again.SnapshotHash {
		t.Fatal("bundle missing or affected the snapshot hash")
	}
	workspace, err := manager.Acquire(t.Context(), snapshot, TestOverlay, "")
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Unchanged || workspace.Dir != dir {
		t.Fatalf("unexpected initial workspace: %+v", workspace)
	}
	workspace.Release()
	wantFiles := map[string][]byte{
		"tracked.txt": []byte("source dirty\n"), "nested/overlay.txt": []byte("untracked overlay\n"),
		"binary.dat": {0, 0xff, 3, 17}, "staged.txt": []byte("staged addition\n"),
		"node_modules/keep.txt": []byte("cached package"), ".env.worker": []byte("LOCAL_ONLY=yes"),
	}
	for name, expected := range wantFiles {
		expectFile(t, dir, name, expected)
	}
	if has, err := manager.HasHEAD(t.Context(), snapshot.RepoID, snapshot.HEAD); err != nil || !has {
		t.Fatalf("post-sync Git probe: %v %v", has, err)
	}
	// The fast path also works after a worker restart and without a bundle.
	manager, err = NewManager(workerRoot)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err = manager.Acquire(t.Context(), again, TestOverlay, "")
	if err != nil || !workspace.Unchanged {
		t.Fatalf("workspace was not reused: %+v %v", workspace, err)
	}
	workspace.Release()

	write(t, dir, "tracked.txt", []byte("changed by test"))
	write(t, dir, "nested/overlay.txt", []byte("changed by test"))
	workspace, err = manager.Acquire(t.Context(), again, TestOverlay, "")
	if err != nil || workspace.Unchanged {
		t.Fatalf("changed workspace should have been restored: %+v %v", workspace, err)
	}
	workspace.Release()
	for name, expected := range wantFiles {
		expectFile(t, dir, name, expected)
	}

	if err := os.Remove(filepath.Join(source, "nested", "overlay.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "local-worker-file.txt", []byte("preserve unmanaged file"))
	next, err := PrepareSnapshot(source, true)
	if err != nil || next.SnapshotHash == snapshot.SnapshotHash {
		t.Fatalf("new snapshot should have a new hash: %+v %v", next, err)
	}
	workspace, err = manager.Acquire(t.Context(), next, TestOverlay, "")
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Release()
	if _, err := os.Stat(filepath.Join(dir, "nested", "overlay.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale overlay file remains: %v", err)
	}
	expectFile(t, dir, "node_modules/keep.txt", []byte("cached package"))
	expectFile(t, dir, "local-worker-file.txt", []byte("preserve unmanaged file"))
}

func TestWriteLeaseIsolatesBranchesAndCollectsAllChanges(t *testing.T) {
	source := initRepository(t)
	write(t, source, "tracked.txt", []byte("source overlay\n"))
	write(t, source, "source-only.txt", []byte("source overlay"))
	dirty, err := PrepareSnapshot(source, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, dirty); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := manager.Acquire(t.Context(), dirty, TestOverlay, "")
	if err != nil {
		t.Fatal(err)
	}
	overlay.Release()
	clean, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	first, err := manager.Acquire(t.Context(), clean, WriteBranch, "job-1")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if first.Branch != "lanmesh/job-1" || testGit(t, first.Dir, "branch", "--show-current") != first.Branch ||
		testGit(t, first.Dir, "status", "--porcelain") != "" {
		t.Fatal("expected a clean isolated branch")
	}
	expectFile(t, first.Dir, "tracked.txt", []byte("base\n"))
	if _, err := manager.Acquire(t.Context(), clean, WriteBranch, "job-2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second writer should be busy, got %v", err)
	}
	otherManager, err := NewManager(manager.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherManager.Acquire(t.Context(), clean, WriteBranch, "job-2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second manager must share the filesystem lease, got %v", err)
	}
	if _, err := manager.Acquire(t.Context(), dirty, TestOverlay, ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("overlay must not reset an active write branch, got %v", err)
	}
	write(t, first.Dir, "tracked.txt", []byte("committed change\n"))
	testGit(t, first.Dir, "commit", "-am", "write job change")
	committed := testGit(t, first.Dir, "rev-parse", "HEAD")
	write(t, first.Dir, "binary.dat", []byte{0, 42})
	write(t, first.Dir, "new.txt", []byte("untracked worker change\n"))
	write(t, first.Dir, ".env.worker", []byte("private value"))
	write(t, first.Dir, "node_modules/keep.txt", []byte("cache"))
	patch, changed, err := first.CollectBranchDiff(t.Context(), clean.HEAD)
	if err != nil || !slices.Equal(changed, []string{"binary.dat", "new.txt", "tracked.txt"}) ||
		!strings.Contains(patch, "+committed change") || !strings.Contains(patch, "+untracked worker change") ||
		!strings.Contains(patch, "GIT binary patch") || strings.Contains(patch, "private value") {
		t.Fatalf("incorrect branch changes: %v, %v\n%s", changed, err, patch)
	}
	if status := testGit(t, first.Dir, "status", "--porcelain"); !strings.Contains(status, "?? new.txt") {
		t.Fatalf("collecting diff changed the live Git index: %s", status)
	}
	first.Release()
	second, err := manager.Acquire(t.Context(), clean, WriteBranch, "job-2")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if second.Branch != "lanmesh/job-2" || testGit(t, second.Dir, "rev-parse", first.Branch) != committed ||
		testGit(t, second.Dir, "rev-parse", "HEAD") != clean.HEAD ||
		testGit(t, second.Dir, "status", "--porcelain") != "" {
		t.Fatal("reset did not preserve the first branch or start the second cleanly")
	}
	expectFile(t, second.Dir, ".env.worker", []byte("private value"))
	expectFile(t, second.Dir, "node_modules/keep.txt", []byte("cache"))
}

func TestResetRefusesToReplaceIgnoredCache(t *testing.T) {
	source := initRepository(t)
	first, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, first); err != nil {
		t.Fatal(err)
	}
	workspace, err := manager.Acquire(t.Context(), first, TestOverlay, "")
	if err != nil {
		t.Fatal(err)
	}
	workspace.Release()
	write(t, workspace.Dir, "node_modules/keep.txt", []byte("original worker cache"))
	write(t, source, "node_modules/keep.txt", []byte("now tracked upstream"))
	testGit(t, source, "add", "-f", "node_modules/keep.txt")
	testGit(t, source, "commit", "-m", "track a formerly ignored file")
	next, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, next); err != nil {
		t.Fatal(err)
	}
	if other, err := manager.Acquire(t.Context(), next, TestOverlay, ""); err == nil || !strings.Contains(err.Error(), "overwrite a local path") {
		if other != nil {
			other.Release()
		}
		t.Fatalf("expected safe collision rejection, got %v", err)
	}
	expectFile(t, workspace.Dir, "node_modules/keep.txt", []byte("original worker cache"))
}

func initRepository(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	testGit(t, dir, "init", "-b", "main")
	testGit(t, dir, "config", "core.autocrlf", "false")
	write(t, dir, ".gitignore", []byte("node_modules/\n.env.worker\n"))
	write(t, dir, "tracked.txt", []byte("base\n"))
	write(t, dir, "binary.dat", []byte{0, 1, 2})
	testGit(t, dir, "add", ".")
	testGit(t, dir, "commit", "-m", "base fixture")
	return dir
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=LanMesh Test", "-c", "user.email=lanmesh@example.invalid", "-c", "commit.gpgsign=false"}, args...)
	data, err := git(t.Context(), dir, nil, "", full...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(data))
}

func write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	dest := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func expectFile(t *testing.T, dir, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, wanted %q (%v)", name, got, want, err)
	}
}
