package gitsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIncrementalBundleSync(t *testing.T) {
	source := initRepository(t)
	blob := make([]byte, 256<<10)
	_, _ = rand.Read(blob)
	write(t, source, "large.blob", blob)
	testGit(t, source, "add", "large.blob")
	testGit(t, source, "commit", "-m", "large base")
	base, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, base); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if manager.maxWorktrees != 4 {
		t.Fatalf("default extra worktrees = %d, want 4", manager.maxWorktrees)
	}
	if has, known, err := manager.ProbeHEAD(t.Context(), base.RepoID, base.HEAD); has || known != nil || err != nil {
		t.Fatalf("missing workspace probe = %t, %v, %v", has, known, err)
	}
	checkout := func(t *testing.T, manager *Manager, snapshot *SyncPayload) string {
		t.Helper()
		workspace, err := manager.Acquire(t.Context(), snapshot, TestOverlay, "incremental")
		if err != nil {
			t.Fatal(err)
		}
		defer workspace.Release()
		return workspace.Dir
	}
	checkout(t, manager, base)

	write(t, source, "tracked.txt", []byte("tiny change\n"))
	testGit(t, source, "commit", "-am", "tiny change")
	next, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	has, known, err := manager.ProbeHEAD(t.Context(), next.RepoID, next.HEAD)
	if has || !slices.Contains(known, base.HEAD) || err != nil {
		t.Fatalf("probe after new commit = %t, %v, %v; want base %s", has, known, err, base.HEAD)
	}
	full := *next
	if err := AddBundle(t.Context(), source, &full); err != nil {
		t.Fatal(err)
	}
	if err := AddIncrementalBundle(t.Context(), source, next, append(known, base.HEAD, next.HEAD, "--all")); err != nil {
		t.Fatal(err)
	}
	if len(next.Bundle)*10 >= len(full.Bundle) {
		t.Fatalf("incremental bundle is %d bytes, full bundle is %d bytes", len(next.Bundle), len(full.Bundle))
	}
	dir := checkout(t, manager, next)
	expectFile(t, dir, "tracked.txt", []byte("tiny change\n"))
	if has, known, err := manager.ProbeHEAD(t.Context(), next.RepoID, next.HEAD); !has || known != nil || err != nil {
		t.Fatalf("synced workspace probe = %t, %v, %v", has, known, err)
	}
	if _, _, err := manager.ProbeHEAD(t.Context(), next.RepoID, "HEAD"); err == nil {
		t.Fatal("probe accepted a revision in place of a commit hash")
	}

	// Excluding a descendant of HEAD makes Git refuse to create an empty bundle.
	tree := testGit(t, source, "rev-parse", "HEAD^{tree}")
	descendant := testGit(t, source, "commit-tree", tree, "-p", next.HEAD, "-m", "descendant")
	for _, test := range []struct {
		name string
		hash string
	}{
		{"unknown commit", strings.Repeat("a", len(next.HEAD))},
		{"failed incremental creation", descendant},
	} {
		t.Run(test.name, func(t *testing.T) {
			fallback := *next
			fallback.Bundle = ""
			if err := AddIncrementalBundle(t.Context(), source, &fallback, []string{test.hash}); err != nil {
				t.Fatal(err)
			}
			fresh, err := NewManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := checkout(t, fresh, &fallback)
			expectFile(t, dir, "large.blob", blob)
			expectFile(t, dir, "tracked.txt", []byte("tiny change\n"))
		})
	}
}

func TestPruneBranches(t *testing.T) {
	source := initRepository(t)
	snapshot, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, snapshot); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := manager.Acquire(t.Context(), snapshot, WriteBranch, "current")
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Release()
	linked, err := manager.Acquire(t.Context(), snapshot, WriteBranch, "linked")
	if err != nil {
		t.Fatal(err)
	}
	defer linked.Release()
	dir := workspace.Dir
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	tree := testGit(t, dir, "rev-parse", "HEAD^{tree}")
	commitAt := func(stamp time.Time) string {
		t.Helper()
		data, err := gitWithEnv(t.Context(), dir, nil, "", []string{"GIT_COMMITTER_DATE=" + stamp.Format(time.RFC3339)},
			"-c", "user.name=Banyan Test", "-c", "user.email=banyan@example.invalid", "-c", "commit.gpgsign=false",
			"commit-tree", tree, "-m", stamp.String())
		if err != nil {
			t.Fatalf("git commit-tree: %v", err)
		}
		return strings.TrimSpace(string(data))
	}
	stale := commitAt(now.Add(-30 * 24 * time.Hour))
	recent := commitAt(now.Add(-time.Hour))
	latest := commitAt(now.Add(-time.Minute))
	testGit(t, dir, "update-ref", "refs/heads/banyan/current", stale)
	testGit(t, dir, "update-ref", "refs/heads/banyan/linked", stale)
	testGit(t, dir, "branch", "banyan/active", stale)
	testGit(t, dir, "branch", "banyan/expired", stale)
	testGit(t, dir, "branch", "banyan/excess", recent)
	testGit(t, dir, "branch", "banyan/latest", latest)
	testGit(t, dir, "branch", "unmanaged", stale)
	testGit(t, dir, "tag", "banyan/excess", stale)

	protected := map[string]struct{}{"active": {}}
	prune := func(age time.Duration, keep, want int) {
		t.Helper()
		if got, err := manager.PruneBranches(t.Context(), now, age, keep, protected); got != want || err != nil {
			t.Fatalf("PruneBranches(%s, %d) = %d, %v, want %d", age, keep, got, err, want)
		}
	}
	metadataLease, err := manager.lockWorkspace(snapshot.RepoID + ".git")
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer releaseLease(metadataLease)
		prune(14*24*time.Hour, 1, 0)
	}()
	prune(14*24*time.Hour, 0, 1)
	prune(0, 1, 1)
	prune(14*24*time.Hour, 1, 0)
	refs := strings.Fields(testGit(t, dir, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/"))
	if want := []string{"banyan/active", "banyan/current", "banyan/latest", "banyan/linked", "unmanaged"}; !slices.Equal(refs, want) {
		t.Fatalf("remaining branches = %v, want %v", refs, want)
	}
	if got := testGit(t, dir, "branch", "--show-current"); got != "banyan/current" {
		t.Fatalf("checked-out branch changed to %s", got)
	}
	if got := testGit(t, linked.Dir, "branch", "--show-current"); got != "banyan/linked" {
		t.Fatalf("checked-out worktree branch changed to %s", got)
	}
}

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
	// The manager resolves its root. t.TempDir may contain /var or an 8.3 alias.
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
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
	if workspace.Unchanged || workspace.Dir != resolvedDir {
		t.Fatalf("unexpected initial workspace: %+v, want directory %q", workspace, resolvedDir)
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
	if first.Branch != "banyan/job-1" || testGit(t, first.Dir, "branch", "--show-current") != first.Branch ||
		testGit(t, first.Dir, "status", "--porcelain") != "" {
		t.Fatal("expected a clean isolated branch")
	}
	expectFile(t, first.Dir, "tracked.txt", []byte("base\n"))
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
	if second.Branch != "banyan/job-2" || testGit(t, second.Dir, "rev-parse", first.Branch) != committed ||
		testGit(t, second.Dir, "rev-parse", "HEAD") != clean.HEAD ||
		testGit(t, second.Dir, "status", "--porcelain") != "" {
		t.Fatal("reset did not preserve the first branch or start the second cleanly")
	}
	expectFile(t, second.Dir, ".env.worker", []byte("private value"))
	expectFile(t, second.Dir, "node_modules/keep.txt", []byte("cache"))
}

func TestConcurrentWorktreeLeases(t *testing.T) {
	source := initRepository(t)
	clean, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, clean); err != nil {
		t.Fatal(err)
	}
	write(t, source, "tracked.txt", []byte("overlay value\n"))
	write(t, source, "overlay.txt", []byte("overlay only"))
	dirty, err := PrepareSnapshot(source, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{WriteBranch, TestOverlay} {
		t.Run(mode, func(t *testing.T) {
			manager, err := NewManagerWithWorktrees(t.TempDir(), 1)
			if err != nil {
				t.Fatal(err)
			}
			other, err := NewManagerWithWorktrees(manager.root, 1)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			acquire := func(m *Manager, snapshot *SyncPayload, mode, id string) *Workspace {
				t.Helper()
				ws, err := m.Acquire(ctx, snapshot, mode, id)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(ws.Release)
				return ws
			}
			primary := acquire(manager, clean, WriteBranch, "first")
			write(t, primary.Dir, "tracked.txt", []byte("first value\n"))
			primaryOnly := &Manager{root: manager.root}
			if _, err := primaryOnly.Acquire(ctx, clean, WriteBranch, "blocked"); !errors.Is(err, ErrBusy) {
				t.Fatalf("primary-only lease = %v, want ErrBusy", err)
			}
			input := clean
			if mode == TestOverlay {
				input = dirty
			}
			linked := acquire(other, input, mode, "second")
			if want := filepath.Join(manager.root, ".banyan", "worktrees", clean.RepoID, "slot-1"); linked.Dir != want || linked.gitDir == primary.gitDir {
				t.Fatalf("unexpected worktree directories %q and %q", linked.Dir, linked.gitDir)
			}
			if _, err := manager.Acquire(ctx, clean, WriteBranch, "overflow"); !errors.Is(err, ErrBusy) {
				t.Fatalf("third lease across managers = %v, want ErrBusy", err)
			}
			if mode == WriteBranch {
				if linked.Branch != "banyan/second" || testGit(t, linked.Dir, "status", "--porcelain") != "" {
					t.Fatal("linked write job did not start on a clean branch")
				}
				write(t, linked.Dir, "second.txt", []byte("second value\n"))
				patch, files, err := linked.CollectBranchDiff(ctx, clean.HEAD)
				if err != nil || !slices.Equal(files, []string{"second.txt"}) || !strings.Contains(patch, "+second value") ||
					testGit(t, linked.Dir, "status", "--porcelain") != "?? second.txt" {
					t.Fatalf("linked diff = %v, %v\n%s", files, err, patch)
				}
			} else {
				expectFile(t, linked.Dir, "tracked.txt", []byte("overlay value\n"))
				expectFile(t, linked.Dir, "overlay.txt", []byte("overlay only"))
			}
			patch, files, err := primary.CollectBranchDiff(ctx, clean.HEAD)
			if err != nil || !slices.Equal(files, []string{"tracked.txt"}) || !strings.Contains(patch, "+first value") ||
				testGit(t, primary.Dir, "branch", "--show-current") != "banyan/first" {
				t.Fatalf("primary diff = %v, %v\n%s", files, err, patch)
			}
			linked.Release()
			reused := acquire(manager, clean, WriteBranch, "reused")
			if reused.Dir != linked.Dir || reused.gitDir != linked.gitDir || testGit(t, reused.Dir, "status", "--porcelain") != "" {
				t.Fatal("released linked checkout did not reset independently")
			}
			expectFile(t, primary.Dir, "tracked.txt", []byte("first value\n"))
			if mode == WriteBranch {
				reused.Release()
				moved := reused.Dir + "-moved"
				if err := os.Rename(reused.Dir, moved); err != nil {
					t.Fatal(err)
				}
				write(t, reused.Dir, "local-data.txt", []byte("preserve local data"))
				if workspace, err := manager.Acquire(ctx, clean, WriteBranch, "invalid-slot"); err == nil {
					workspace.Release()
					t.Fatal("replaced a nonempty unregistered checkout")
				}
				expectFile(t, reused.Dir, "local-data.txt", []byte("preserve local data"))
				if err := os.Remove(filepath.Join(reused.Dir, "local-data.txt")); err != nil {
					t.Fatal(err)
				}
				recreated := acquire(other, clean, WriteBranch, "recreated")
				if recreated.Dir != reused.Dir || testGit(t, recreated.Dir, "branch", "--show-current") != "banyan/recreated" {
					t.Fatal("stale worktree registration was not recreated safely")
				}
			}
		})
	}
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

func TestAcquireWriteBranchOverlayAndContinuation(t *testing.T) {
	source := initRepository(t)
	write(t, source, "tracked.txt", []byte("dirty source\n"))
	write(t, source, "nested/source-only.txt", []byte("new source file\n"))
	dirty, err := PrepareSnapshot(source, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), source, dirty); err != nil {
		t.Fatal(err)
	}
	clean, err := PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	if ws, err := manager.AcquireWriteBranch(t.Context(), dirty, id, WriteBranchOptions{}); err == nil {
		ws.Release()
		t.Fatal("write branch accepted a dirty snapshot without opt-in")
	}
	if ws, err := manager.AcquireWriteBranch(t.Context(), dirty, "invalid-id", WriteBranchOptions{AllowOverlay: true}); err == nil {
		ws.Release()
		t.Fatal("write branch accepted an invalid job ID")
	}
	first, err := manager.AcquireWriteBranch(t.Context(), dirty, id, WriteBranchOptions{AllowOverlay: true})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if first.BaseCommit != dirty.HEAD {
		t.Fatalf("base commit = %s, want %s", first.BaseCommit, dirty.HEAD)
	}
	expectFile(t, first.Dir, "tracked.txt", []byte("dirty source\n"))
	expectFile(t, first.Dir, "nested/source-only.txt", []byte("new source file\n"))
	if state, err := loadState(first.Dir); err != nil || !slices.Equal(state.ManagedPaths, []string{"nested/source-only.txt"}) {
		t.Fatalf("managed overlay files = %+v (%v)", state, err)
	}
	write(t, first.Dir, "tracked.txt", []byte("first agent edit\n"))
	write(t, first.Dir, "agent-file.txt", []byte("first agent file\n"))
	write(t, first.Dir, ".env.worker", []byte("private worker data\n"))
	commit, err := first.CommitBranchSnapshot(t.Context())
	if err != nil || commit == dirty.HEAD {
		t.Fatalf("snapshot commit = %q (%v)", commit, err)
	}
	if got := testGit(t, first.Dir, "log", "-1", "--format=%P%n%an <%ae>%n%cn <%ce>", commit); got != dirty.HEAD+"\nBanyan <banyan@local>\nBanyan <banyan@local>" {
		t.Fatalf("snapshot parent or identity = %q", got)
	}
	if got := testGit(t, first.Dir, "ls-tree", "-r", "--name-only", commit); strings.Contains(got, ".env.worker") {
		t.Fatalf("snapshot saved a worker-only file: %s", got)
	}
	if again, err := first.CommitBranchSnapshot(t.Context()); err != nil || again != commit {
		t.Fatalf("unchanged snapshot revision = %q (%v), want %s", again, err, commit)
	}
	first.Release()

	secondID := strings.Repeat("b", 32)
	testGit(t, first.Dir, "tag", "refs/heads/tag-only", commit)
	for _, branch := range []string{"-bad", "some..branch", "bad\nbranch", "banyan/job-1", "@{1}", "unknown", "tag-only"} {
		ws, err := manager.AcquireWriteBranch(t.Context(), clean, secondID, WriteBranchOptions{BaseBranch: branch})
		if err == nil {
			ws.Release()
			t.Fatalf("accepted invalid or missing base branch %q", branch)
		}
		if !strings.Contains(err.Error(), "base branch") {
			t.Fatalf("base branch %q returned %v", branch, err)
		}
	}
	testGit(t, first.Dir, "branch", "local/agent-base", commit)
	second, err := manager.AcquireWriteBranch(t.Context(), clean, secondID, WriteBranchOptions{BaseBranch: "local/agent-base"})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if second.BaseCommit != commit || second.Branch == first.Branch {
		t.Fatalf("continuation branch %q starts from %q, want %s", second.Branch, second.BaseCommit, commit)
	}
	expectFile(t, second.Dir, "tracked.txt", []byte("first agent edit\n"))
	expectFile(t, second.Dir, "agent-file.txt", []byte("first agent file\n"))
	expectFile(t, second.Dir, "nested/source-only.txt", []byte("new source file\n"))
	expectFile(t, second.Dir, ".env.worker", []byte("private worker data\n"))
	write(t, second.Dir, "tracked.txt", []byte("second agent edit\n"))
	diff, files, err := second.CollectBranchDiff(t.Context(), second.BaseCommit)
	if err != nil || !slices.Equal(files, []string{"tracked.txt"}) ||
		!strings.Contains(diff, "-first agent edit\n+second agent edit") || strings.Contains(diff, "+first agent file") {
		t.Fatalf("continuation diff = %v (%v)\n%s", files, err, diff)
	}
}

func TestEnsureWorktreeRecoversFromOrphanSlotDir(t *testing.T) {
	repo := initRepository(t)
	payload, err := PrepareSnapshotContext(t.Context(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := AddBundle(t.Context(), repo, payload); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	manager, err := NewManagerWithWorktrees(root, 2)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := manager.Acquire(t.Context(), payload, WriteBranch, "primary")
	if err != nil {
		t.Fatal(err)
	}
	// Plant an empty orphaned worktree directory without a valid .git file.
	slotDir := filepath.Join(root, ".banyan", "worktrees", payload.RepoID, "slot-1")
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	second, err := manager.Acquire(t.Context(), payload, WriteBranch, "second")
	if err != nil {
		primary.Release()
		t.Fatalf("failed to recover orphaned worktree slot: %v", err)
	}
	second.Release()
	primary.Release()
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
	full := append([]string{"-c", "user.name=Banyan Test", "-c", "user.email=banyan@example.invalid", "-c", "commit.gpgsign=false"}, args...)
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

func TestGitWithEnvStripsInheritedGitVars(t *testing.T) {
	dir := initRepository(t)
	// Invalid GIT_CONFIG_PARAMETERS and GIT_CONFIG_COUNT would cause git to fail if inherited.
	t.Setenv("GIT_CONFIG_PARAMETERS", "'bad syntax")
	t.Setenv("GIT_CONFIG_COUNT", "not-a-number")
	t.Setenv("GIT_SSH_COMMAND", "false")
	out, err := gitWithEnv(t.Context(), dir, nil, "", nil, "rev-parse", "--short", "HEAD")
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		t.Fatalf("gitWithEnv failed with poisoned GIT_* env vars: out=%q err=%v", out, err)
	}
}
