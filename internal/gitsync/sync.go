// Package gitsync transfers Git snapshots and manages persistent worker checkouts.
package gitsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

const (
	TestOverlay = "test_overlay"
	WriteBranch = "write_branch"

	maxOverlayFile = 5 << 20
)

type SyncPayload = protocol.SyncPayload

var (
	ErrBusy      = errors.New("repository workspace is busy")
	safeName     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
	repoIDFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}-[0-9a-f]{12}$`)
	commitFormat = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

func PrepareSnapshot(repoPath string, includeOverlay bool) (*SyncPayload, error) {
	return PrepareSnapshotContext(context.Background(), repoPath, includeOverlay)
}

func PrepareSnapshotContext(ctx context.Context, repoPath string, includeOverlay bool) (*SyncPayload, error) {
	dir, err := repositoryRoot(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	head, err := git(ctx, dir, nil, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	branch, err := git(ctx, dir, nil, "", "branch", "--show-current")
	if err != nil {
		return nil, err
	}
	payload := &SyncPayload{
		RepoID: repoID(dir), HEAD: strings.TrimSpace(string(head)), Branch: strings.TrimSpace(string(branch)),
	}
	if includeOverlay {
		if err := captureOverlay(ctx, dir, payload); err != nil {
			return nil, err
		}
	}
	payload.SnapshotHash, err = snapshotHash(payload)
	return payload, err
}

// WithDiffOverlay returns a snapshot with a patch against its original HEAD.
func WithDiffOverlay(base *SyncPayload, patch []byte) (*SyncPayload, error) {
	snapshot := *base
	snapshot.DiffPatch, snapshot.Untracked = patch, nil
	var err error
	snapshot.SnapshotHash, err = snapshotHash(&snapshot)
	return &snapshot, err
}

// CombineDiffs folds consecutive branch diffs into one patch against head.
// Both the index and newly written Git objects live outside the source repo.
func CombineDiffs(ctx context.Context, repoPath, head string, patches [][]byte) ([]byte, error) {
	dir, err := repositoryRoot(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	objects, err := git(ctx, dir, nil, "", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp("", "banyan-relay-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	objectDir := filepath.Join(temp, "objects")
	if err := os.Mkdir(objectDir, 0o700); err != nil {
		return nil, err
	}
	index := filepath.Join(temp, "index")
	env := []string{
		"GIT_OBJECT_DIRECTORY=" + objectDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(filepath.ToSlash(strings.TrimRight(string(objects), "\r\n"))),
	}
	if _, err := gitWithEnv(ctx, dir, nil, index, env, "read-tree", head); err != nil {
		return nil, err
	}
	for _, patch := range patches {
		if _, err := gitWithEnv(ctx, dir, patch, index, env, "apply", "--cached", "--allow-empty", "--whitespace=nowarn"); err != nil {
			return nil, err
		}
	}
	return gitWithEnv(ctx, dir, nil, index, env, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", head, "--")
}

// AddBundle includes a compressed local history only when the worker needs it.
func AddBundle(ctx context.Context, repoPath string, payload *SyncPayload) error {
	return AddIncrementalBundle(ctx, repoPath, payload, nil)
}

func AddIncrementalBundle(ctx context.Context, repoPath string, payload *SyncPayload, knownCommits []string) error {
	dir, err := repositoryRoot(ctx, repoPath)
	if err != nil {
		return err
	}
	if repoID(dir) != payload.RepoID {
		return errors.New("repository path changed while preparing the snapshot")
	}
	args := []string{"bundle", "create", "-", "HEAD"}
	var bundle []byte
	if candidates := validCommits(slices.Values(knownCommits)); len(candidates) > 0 {
		input := []byte(strings.Join(candidates, "\n") + "\n")
		objects, checkErr := git(ctx, dir, input, "", "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if checkErr == nil {
			bases := slices.Clone(args)
			for line := range strings.SplitSeq(string(objects), "\n") {
				hash, kind, _ := strings.Cut(strings.TrimSpace(line), " ")
				if kind == "commit" && hash != payload.HEAD && slices.Contains(candidates, hash) {
					bases = append(bases, "^"+hash)
				}
			}
			if len(bases) > len(args) {
				bundle, err = git(ctx, dir, nil, "", bases...)
			}
		}
	}
	if len(bundle) == 0 || err != nil {
		bundle, err = git(ctx, dir, nil, "", args...)
	}
	if err != nil {
		return err
	}
	head, err := git(ctx, dir, nil, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(head)) != payload.HEAD {
		return errors.New("repository HEAD changed while preparing the bundle")
	}
	payload.Bundle = base64.StdEncoding.EncodeToString(bundle)
	return nil
}

func captureOverlay(ctx context.Context, dir string, payload *SyncPayload) error {
	diff, err := trackedDiff(ctx, dir, payload.HEAD)
	if err != nil {
		return err
	}
	payload.DiffPatch = diff
	files, err := untrackedPaths(ctx, dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		local, err := overlayPath(name)
		if err != nil {
			payload.Warnings = append(payload.Warnings, fmt.Sprintf("skipped %q (%s)", name, err))
			continue
		}
		data, info, err := readOverlay(root, local)
		if err != nil {
			payload.Warnings = append(payload.Warnings, fmt.Sprintf("skipped %q (%s)", name, err))
			continue
		}
		payload.Untracked = append(payload.Untracked, protocol.OverlayFile{Path: name, Data: data, Executable: info.Mode()&0o111 != 0})
	}
	return nil
}

func repositoryRoot(ctx context.Context, repoPath string) (string, error) {
	if strings.TrimSpace(repoPath) == "" {
		return "", errors.New("repo_path is required")
	}
	top, err := git(ctx, repoPath, nil, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Clean(strings.TrimRight(string(top), "\r\n")))
}

func repoID(dir string) string {
	canonical := filepath.ToSlash(dir)
	if runtime.GOOS == "windows" {
		canonical = strings.ToLower(canonical)
	}
	hash := sha256.Sum256([]byte(canonical))
	var name strings.Builder
	for _, r := range strings.ToLower(filepath.Base(dir)) {
		if name.Len() == 48 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || (r == '-' || r == '_') && name.Len() > 0 {
			name.WriteRune(r)
		} else if name.Len() > 0 {
			name.WriteByte('-')
		}
	}
	if name.Len() == 0 {
		name.WriteString("repo")
	}
	return name.String() + "-" + hex.EncodeToString(hash[:6])
}

func snapshotHash(payload *SyncPayload) (string, error) {
	content := *payload
	content.Bundle, content.SnapshotHash, content.Warnings = "", "", nil
	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

type Manager struct {
	root         string
	maxWorktrees int
}

func NewManager(workspaceRoot string) (*Manager, error) {
	return NewManagerWithWorktrees(workspaceRoot, 0)
}

// NewManagerWithWorktrees uses four extra slots when maxWorktrees is zero.
func NewManagerWithWorktrees(workspaceRoot string, maxWorktrees int) (*Manager, error) {
	if maxWorktrees < 0 {
		return nil, errors.New("max_worktrees_per_repo must be non-negative")
	}
	if maxWorktrees == 0 {
		maxWorktrees = 4
	}
	root, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return &Manager{root: root, maxWorktrees: maxWorktrees}, nil
}

type Workspace struct {
	Dir        string
	Branch     string
	BaseCommit string
	Unchanged  bool
	gitDir     string
	lease      *os.File
	once       sync.Once
}

func (workspace *Workspace) Release() {
	workspace.once.Do(func() { releaseLease(workspace.lease) })
}

type workspaceState struct {
	SnapshotHash string   `json:"snapshot_hash,omitempty"`
	Fingerprint  string   `json:"fingerprint,omitempty"`
	ManagedPaths []string `json:"managed_paths,omitempty"`
}

func (manager *Manager) HasHEAD(ctx context.Context, id, head string) (bool, error) {
	if !repoIDFormat.MatchString(id) || !commitFormat.MatchString(head) {
		return false, errors.New("invalid repository ID or commit")
	}
	dir := filepath.Join(manager.root, id)
	ready, err := repoExists(dir)
	if err != nil || !ready {
		return false, err
	}
	return hasCommit(ctx, dir, head), ctx.Err()
}

func (manager *Manager) ProbeHEAD(ctx context.Context, id, head string) (bool, []string, error) {
	if !repoIDFormat.MatchString(id) || !commitFormat.MatchString(head) {
		return false, nil, errors.New("invalid repository ID or commit")
	}
	dir := filepath.Join(manager.root, id)
	ready, err := repoExists(dir)
	if err != nil || !ready {
		return false, nil, err
	}
	if hasCommit(ctx, dir, head) {
		return true, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	raw, err := git(ctx, dir, nil, "", "rev-list", "--all", "--max-count=32")
	if err != nil {
		return false, nil, err
	}
	return false, validCommits(strings.FieldsSeq(string(raw))), nil
}

func validCommits(hashes iter.Seq[string]) []string {
	var commits []string
	for hash := range hashes {
		if commitFormat.MatchString(hash) && !slices.Contains(commits, hash) {
			commits = append(commits, hash)
			if len(commits) == 32 {
				break
			}
		}
	}
	return commits
}

// Acquire holds the workspace until Release, including while a job runs in it.
func (manager *Manager) Acquire(ctx context.Context, payload *SyncPayload, mode, jobID string) (*Workspace, error) {
	if payload == nil || !repoIDFormat.MatchString(payload.RepoID) || !commitFormat.MatchString(payload.HEAD) {
		return nil, errors.New("invalid repository ID or commit")
	}
	if mode != TestOverlay && mode != WriteBranch {
		return nil, fmt.Errorf("invalid sync mode %q", mode)
	}
	if mode == WriteBranch && (!safeName.MatchString(jobID) || len(payload.DiffPatch) != 0 || len(payload.Untracked) != 0) {
		return nil, errors.New("write branch requires a valid job ID and a clean snapshot")
	}
	return manager.acquire(ctx, payload, func(workspace *Workspace) error {
		return workspace.prepare(ctx, payload, mode, jobID)
	})
}

type WriteBranchOptions struct {
	BaseBranch   string
	AllowOverlay bool
}

// AcquireWriteBranch creates a job branch from the snapshot or from a local branch.
func (manager *Manager) AcquireWriteBranch(ctx context.Context, payload *SyncPayload, jobID string, opts WriteBranchOptions) (*Workspace, error) {
	if payload == nil || !repoIDFormat.MatchString(payload.RepoID) || !commitFormat.MatchString(payload.HEAD) {
		return nil, errors.New("invalid repository ID or commit")
	}
	if !protocol.ValidJobID(jobID) {
		return nil, errors.New("write branch requires a valid job ID")
	}
	if !opts.AllowOverlay && (len(payload.DiffPatch) != 0 || len(payload.Untracked) != 0) {
		return nil, errors.New("write branch requires a clean snapshot unless overlays are enabled")
	}
	return manager.acquire(ctx, payload, func(workspace *Workspace) error {
		return workspace.prepareWriteBranch(ctx, payload, jobID, opts)
	})
}

func (manager *Manager) acquire(ctx context.Context, payload *SyncPayload, prepare func(*Workspace) error) (*Workspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hash, err := snapshotHash(payload)
	if err != nil {
		return nil, err
	}
	if hash != payload.SnapshotHash {
		return nil, errors.New("snapshot hash does not match its contents")
	}
	primary := filepath.Join(manager.root, payload.RepoID)
	dir := primary
	lease, err := manager.lockWorkspace(payload.RepoID)
	for slot := 1; errors.Is(err, ErrBusy) && slot > 0 && slot <= manager.maxWorktrees; slot++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lease, err = manager.lockWorkspace(fmt.Sprintf("%s-wt-%d", payload.RepoID, slot))
		dir = filepath.Join(manager.root, ".banyan", "worktrees", payload.RepoID, fmt.Sprintf("slot-%d", slot))
	}
	if err != nil {
		return nil, fmt.Errorf("lease for %s (%w)", payload.RepoID, err)
	}
	workspace := &Workspace{Dir: dir, BaseCommit: payload.HEAD, lease: lease}
	workspace.gitDir, err = manager.prepareCheckout(ctx, primary, dir, payload)
	if err == nil {
		err = prepare(workspace)
	}
	if err != nil {
		workspace.Release()
		return nil, err
	}
	return workspace, nil
}

func (manager *Manager) prepareCheckout(ctx context.Context, primary, dir string, payload *SyncPayload) (string, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		lease, err := manager.lockWorkspace(payload.RepoID + ".git")
		if errors.Is(err, ErrBusy) {
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
			continue
		}
		if err != nil {
			return "", err
		}
		defer releaseLease(lease)
		if err := ensureCommit(ctx, primary, payload); err != nil {
			return "", err
		}
		if dir == primary {
			return filepath.Join(primary, ".git"), nil
		}
		return manager.ensureWorktree(ctx, primary, dir, payload.HEAD)
	}
	return "", ctx.Err()
}

func (manager *Manager) ensureWorktree(ctx context.Context, primary, dir, head string) (string, error) {
	parent := filepath.Dir(dir)
	for _, path := range []string{filepath.Join(manager.root, ".banyan"), filepath.Dir(parent), parent} {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if err := realDirectory(path); err != nil {
			return "", err
		}
	}
	if err := realDirectory(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	worktrees := filepath.Join(primary, ".git", "worktrees")
	if err := realDirectory(worktrees); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	gitFile := filepath.Join(dir, ".git")
	if gitDir, err := resolveLinkedGitDir(gitFile, worktrees); err == nil {
		return gitDir, nil
	}
	if _, statErr := os.Lstat(dir); statErr == nil {
		worktreesRoot := filepath.Join(manager.root, ".banyan", "worktrees")
		if rel, relErr := filepath.Rel(worktreesRoot, dir); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			// Only remove an empty orphaned slot; never destroy local data in a nonempty checkout.
			_ = os.Remove(dir)
		}
	}
	if _, err := git(ctx, primary, nil, "", "worktree", "prune", "--expire", "now"); err != nil {
		return "", err
	}
	if _, err := git(ctx, primary, nil, "", "worktree", "add", "--detach", "--", dir, head); err != nil {
		return "", err
	}
	return resolveLinkedGitDir(gitFile, worktrees)
}

func (manager *Manager) lockWorkspace(id string) (*os.File, error) {
	root, err := os.OpenRoot(manager.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join(".banyan", "workspace-locks")
	for _, name := range []string{".banyan", dir} {
		if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := realDirectory(filepath.Join(manager.root, name)); err != nil {
			return nil, err
		}
	}
	name := filepath.Join(dir, id+".lock")
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("workspace lease is not a regular file")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	file, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// The OS releases the lock when the file closes, including after a worker exits.
	if err := tryLease(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func (manager *Manager) PruneBranches(ctx context.Context, now time.Time, maxAge time.Duration, maxKeep int, activeJobIDs map[string]struct{}) (int, error) {
	entries, err := os.ReadDir(manager.root)
	if err != nil {
		return 0, err
	}
	var pruned int
	var pruneErr error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return pruned, errors.Join(pruneErr, err)
		}
		id := entry.Name()
		if !entry.IsDir() || !repoIDFormat.MatchString(id) {
			continue
		}
		count, err := manager.pruneWorkspaceBranches(ctx, id, now, maxAge, maxKeep, activeJobIDs)
		pruned += count
		if err != nil {
			pruneErr = errors.Join(pruneErr, fmt.Errorf("prune branches in %s: %w", id, err))
		}
	}
	return pruned, errors.Join(pruneErr, ctx.Err())
}

func (manager *Manager) pruneWorkspaceBranches(ctx context.Context, id string, now time.Time, maxAge time.Duration, maxKeep int, activeJobIDs map[string]struct{}) (int, error) {
	dir := filepath.Join(manager.root, id)
	ready, err := repoExists(dir)
	if err != nil || !ready {
		return 0, err
	}
	lease, err := manager.lockWorkspace(id + ".git")
	if errors.Is(err, ErrBusy) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer releaseLease(lease)
	worktrees, err := git(ctx, dir, nil, "", "worktree", "list", "--porcelain")
	if err != nil {
		return 0, err
	}
	checkedOut := make(map[string]bool)
	for line := range strings.SplitSeq(string(worktrees), "\n") {
		if branch, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "branch refs/heads/"); ok {
			checkedOut[branch] = true
		}
	}
	refs, err := git(ctx, dir, nil, "", "for-each-ref", "--sort=-committerdate",
		"--format=%(refname:short)%09%(committerdate:unix)", "refs/heads/banyan/")
	if err != nil {
		return 0, err
	}
	var pruned, kept int
	defer func() {
		if pruned > 0 && ctx.Err() == nil && manager.checkoutSlotsIdle(id) {
			_, _ = git(ctx, dir, nil, "", "-c", "gc.autoDetach=false", "gc", "--auto")
		}
	}()
	for line := range strings.SplitSeq(strings.TrimSpace(string(refs)), "\n") {
		if line == "" {
			continue
		}
		branch, timestamp, _ := strings.Cut(strings.TrimSpace(line), "\t")
		// Git can qualify a short branch name when a tag has the same name.
		branch = strings.TrimPrefix(branch, "heads/")
		jobID, ok := strings.CutPrefix(branch, "banyan/")
		if !ok {
			return pruned, fmt.Errorf("unexpected Banyan branch %q", branch)
		}
		if _, active := activeJobIDs[jobID]; active || checkedOut[branch] {
			continue
		}
		unix, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil {
			return pruned, fmt.Errorf("invalid committer date for %s: %w", branch, err)
		}
		if (maxAge <= 0 || now.Sub(time.Unix(unix, 0)) <= maxAge) && (maxKeep <= 0 || kept < maxKeep) {
			kept++
			continue
		}
		if _, err := git(ctx, dir, nil, "", "branch", "-D", "--", branch); err != nil {
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

// The metadata lease prevents newly leased slots from reaching their checkouts
// during GC. Check existing lease files because another manager may use more slots.
func (manager *Manager) checkoutSlotsIdle(id string) bool {
	entries, err := os.ReadDir(filepath.Join(manager.root, ".banyan", "workspace-locks"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".lock")
		if !ok || (name != id && !strings.HasPrefix(name, id+"-wt-")) {
			continue
		}
		lease, err := manager.lockWorkspace(name)
		if err != nil {
			return false
		}
		releaseLease(lease)
	}
	return true
}

func (workspace *Workspace) prepare(ctx context.Context, payload *SyncPayload, mode, jobID string) error {
	dir := workspace.Dir
	state, err := loadState(dir)
	if err != nil {
		return err
	}
	if mode == TestOverlay && state.SnapshotHash == payload.SnapshotHash {
		head, headErr := git(ctx, dir, nil, "", "rev-parse", "--verify", "HEAD")
		fingerprint, fingerprintErr := fingerprint(ctx, dir, payload.HEAD, state.ManagedPaths)
		if headErr == nil && strings.TrimSpace(string(head)) == payload.HEAD &&
			fingerprintErr == nil && fingerprint == state.Fingerprint {
			workspace.Unchanged = true
			return nil
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := resetCheckout(ctx, dir, root, payload.HEAD, state.ManagedPaths); err != nil {
		return err
	}
	if mode == WriteBranch {
		return workspace.switchWriteBranch(ctx, jobID, payload.HEAD)
	}
	if len(payload.DiffPatch) != 0 {
		if _, err := git(ctx, dir, payload.DiffPatch, "", "apply", "--index", "--allow-empty", "--whitespace=nowarn"); err != nil {
			return err
		}
	}
	state = workspaceState{SnapshotHash: payload.SnapshotHash}
	if err := applyUntracked(dir, root, &state, payload.Untracked); err != nil {
		return err
	}
	state.Fingerprint, err = fingerprint(ctx, dir, payload.HEAD, state.ManagedPaths)
	if err != nil {
		return err
	}
	return saveState(dir, state)
}

func (workspace *Workspace) prepareWriteBranch(ctx context.Context, payload *SyncPayload, jobID string, opts WriteBranchOptions) error {
	dir := workspace.Dir
	if opts.BaseBranch != "" {
		base, err := resolveBaseBranch(ctx, dir, opts.BaseBranch)
		if err != nil {
			return err
		}
		workspace.BaseCommit = base
	}
	state, err := loadState(dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := resetCheckout(ctx, dir, root, workspace.BaseCommit, state.ManagedPaths); err != nil {
		return err
	}
	if err := workspace.switchWriteBranch(ctx, jobID, workspace.BaseCommit); err != nil {
		return err
	}
	if !opts.AllowOverlay {
		return nil
	}
	if len(payload.DiffPatch) != 0 {
		if _, err := git(ctx, dir, payload.DiffPatch, "", "apply", "--index", "--allow-empty", "--whitespace=nowarn"); err != nil {
			return fmt.Errorf("apply snapshot overlay: %w", err)
		}
	}
	return applyUntracked(dir, root, &workspaceState{}, payload.Untracked)
}

func resetCheckout(ctx context.Context, dir string, root *os.Root, base string, managed []string) error {
	if err := removeManaged(ctx, dir, root, managed); err != nil {
		return err
	}
	if err := resetTracked(ctx, dir, root, base); err != nil {
		return err
	}
	return saveState(dir, workspaceState{})
}

func resolveBaseBranch(ctx context.Context, dir, branch string) (string, error) {
	id, banyanBranch := strings.CutPrefix(branch, "banyan/")
	if strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") ||
		strings.ContainsFunc(branch, unicode.IsControl) || (banyanBranch && !protocol.ValidJobID(id)) {
		return "", fmt.Errorf("invalid base branch %q", branch)
	}
	ref := "refs/heads/" + branch
	if _, err := git(ctx, dir, nil, "", "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("invalid base branch %q: %w", branch, err)
	}
	// Require the exact branch, since revision lookup can also find a similarly named tag.
	if _, err := git(ctx, dir, nil, "", "show-ref", "--verify", "--quiet", "--", ref); err != nil {
		return "", fmt.Errorf("could not resolve local base branch %q: %w", branch, err)
	}
	raw, err := git(ctx, dir, nil, "", "rev-parse", "--verify", "--end-of-options", ref)
	if err != nil {
		return "", fmt.Errorf("could not resolve local base branch %q: %w", branch, err)
	}
	base := strings.TrimSpace(string(raw))
	if !commitFormat.MatchString(base) {
		return "", fmt.Errorf("local base branch %q did not resolve to a commit", branch)
	}
	return base, nil
}

func (workspace *Workspace) switchWriteBranch(ctx context.Context, jobID, base string) error {
	files, err := untrackedPaths(ctx, workspace.Dir)
	if err != nil {
		return err
	}
	for _, name := range files {
		if !reservedWorkerFile(name) {
			return fmt.Errorf("clean write branch requires moving unmanaged file %q out of the workspace", name)
		}
	}
	workspace.Branch = "banyan/" + jobID
	_, err = git(ctx, workspace.Dir, nil, "", "switch", "-C", workspace.Branch, base)
	return err
}

func repoExists(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("repository workspace is not a real directory")
	}
	info, err = os.Lstat(filepath.Join(dir, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("workspace .git is not a real directory")
	}
	return true, nil
}

func realDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a real directory", dir)
	}
	return nil
}

// resolveGitDir checks both sides of a linked worktree registration before
// using its private HEAD, index, or state.
func resolveGitDir(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := realDirectory(dir); err != nil {
		return "", err
	}
	gitFile := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitFile)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return gitFile, nil
	}
	return resolveLinkedGitDir(gitFile, "")
}

func resolveLinkedGitDir(gitFile, expectedParent string) (string, error) {
	gitDir, err := readGitPath(gitFile, "gitdir: ")
	if err != nil {
		return "", err
	}
	worktrees := filepath.Dir(gitDir)
	if expectedParent != "" && pathKey(worktrees) != pathKey(expectedParent) {
		return "", errors.New("workspace worktree belongs to a different repository")
	}
	common := filepath.Dir(worktrees)
	if filepath.Base(worktrees) != "worktrees" {
		return "", errors.New("invalid linked worktree metadata directory")
	}
	for _, path := range []string{common, worktrees, gitDir} {
		if err := realDirectory(path); err != nil {
			return "", err
		}
	}
	backlink, err := readGitPath(filepath.Join(gitDir, "gitdir"), "")
	if err != nil {
		return "", err
	}
	commonDir, err := readGitPath(filepath.Join(gitDir, "commondir"), "")
	if err != nil {
		return "", err
	}
	if pathKey(backlink) != pathKey(gitFile) || pathKey(commonDir) != pathKey(common) {
		return "", errors.New("invalid linked worktree registration")
	}
	if head, err := os.Lstat(filepath.Join(gitDir, "HEAD")); err != nil || !head.Mode().IsRegular() {
		return "", errors.New("linked worktree has no regular HEAD file")
	}
	return gitDir, nil
}

func readGitPath(file, prefix string) (string, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return "", err
	}
	const maxGitPath = 128 << 10
	if !info.Mode().IsRegular() || info.Size() > maxGitPath {
		return "", errors.New("invalid Git path file")
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxGitPath+1))
	if err != nil {
		return "", err
	}
	name, ok := strings.CutPrefix(strings.TrimRight(string(raw), "\r\n"), prefix)
	if len(raw) > maxGitPath || !ok || name == "" || strings.ContainsAny(name, "\r\n\x00") {
		return "", errors.New("invalid Git path file contents")
	}
	if !filepath.IsAbs(name) {
		if filepath.VolumeName(name) != "" || strings.HasPrefix(filepath.ToSlash(name), "/") {
			return "", errors.New("invalid relative Git path")
		}
		name = filepath.Join(filepath.Dir(file), name)
	}
	return filepath.Clean(name), nil
}

func hasCommit(ctx context.Context, dir, head string) bool {
	_, err := git(ctx, dir, nil, "", "cat-file", "-e", head+"^{commit}")
	return err == nil
}

func ensureCommit(ctx context.Context, dir string, payload *SyncPayload) error {
	ready, err := repoExists(dir)
	if err != nil {
		return err
	}
	if ready && hasCommit(ctx, dir, payload.HEAD) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if payload.Bundle == "" {
		return errors.New("worker does not have this commit and needs a Git bundle")
	}
	if !ready {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		format := "sha1"
		if len(payload.HEAD) == 64 {
			format = "sha256"
		}
		if _, err := git(ctx, dir, nil, "", "init", "--object-format="+format); err != nil {
			return err
		}
		if _, err := git(ctx, dir, nil, "", "config", "--local", "core.autocrlf", "false"); err != nil {
			return err
		}
	}
	file, err := os.CreateTemp(filepath.Join(dir, ".git"), "banyan-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, copyErr := io.Copy(file, base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload.Bundle)))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	if _, err := git(ctx, dir, nil, "", "fetch", "--no-auto-maintenance", "--no-tags", file.Name(), "HEAD"); err != nil {
		return err
	}
	if !hasCommit(ctx, dir, payload.HEAD) {
		return errors.New("Git bundle did not contain the requested commit")
	}
	return nil
}

// resetTracked checks collisions before git reset can replace a local cache.
func resetTracked(ctx context.Context, dir string, root *os.Root, head string) error {
	index, err := git(ctx, dir, nil, "", "ls-files", "-z")
	if err != nil {
		return err
	}
	tree, err := git(ctx, dir, nil, "", "ls-tree", "-r", "--name-only", "-z", head)
	if err != nil {
		return err
	}
	tracked := make(map[string]bool)
	for _, name := range gitPaths(index) {
		tracked[pathKey(name)] = true
	}
	for _, name := range append(gitPaths(index), gitPaths(tree)...) {
		if err := checkResetPath(root, name, tracked); err != nil {
			return err
		}
	}
	// Detach first so a previous job's branch and commits survive the reset.
	if _, err := git(ctx, dir, nil, "", "update-ref", "--no-deref", "HEAD", head); err != nil {
		return err
	}
	_, err = git(ctx, dir, nil, "", "reset", "--hard", head)
	return err
}

func checkResetPath(root *os.Root, name string, tracked map[string]bool) error {
	var prefix string
	for component := range strings.SplitSeq(name, "/") {
		prefix = path.Join(prefix, component)
		local, err := filepath.Localize(prefix)
		if err != nil {
			return fmt.Errorf("cannot check out path %q (%w)", prefix, err)
		}
		info, err := root.Lstat(local)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check workspace path %q (%w)", prefix, err)
		}
		if info.IsDir() && prefix != name {
			continue
		}
		if info.IsDir() || !tracked[pathKey(prefix)] {
			return fmt.Errorf("reset would overwrite a local path %q", prefix)
		}
		return nil
	}
	return nil
}

func removeManaged(ctx context.Context, dir string, root *os.Root, files []string) error {
	if len(files) == 0 {
		return nil
	}
	input := []byte(strings.Join(files, "\x00") + "\x00")
	raw, err := git(ctx, dir, input, "", "check-ignore", "--stdin", "-z")
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return err
	}
	ignored := gitPaths(raw)
	for _, name := range files {
		if slices.Contains(ignored, name) {
			continue
		}
		local, err := overlayPath(name)
		if err != nil {
			return err
		}
		info, err := root.Lstat(local)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		// A directory replacing a managed file may now contain worker data.
		if info.IsDir() {
			continue
		}
		if err := checkOverlayParents(root, name); err != nil {
			return err
		}
		if err := root.Remove(local); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func applyUntracked(dir string, root *os.Root, state *workspaceState, files []protocol.OverlayFile) error {
	seen := make(map[string]bool)
	for _, file := range files {
		local, err := overlayPath(file.Path)
		if err != nil {
			return err
		}
		key := pathKey(file.Path)
		if seen[key] || len(file.Data) > maxOverlayFile {
			return fmt.Errorf("invalid overlay file %q", file.Path)
		}
		seen[key] = true
		if err := checkOverlayParents(root, file.Path); err != nil {
			return err
		}
		if _, err := root.Lstat(local); !errors.Is(err, fs.ErrNotExist) {
			if err == nil {
				return fmt.Errorf("overlay would overwrite a local path %q", file.Path)
			}
			return err
		}
		state.ManagedPaths = append(state.ManagedPaths, file.Path)
	}
	for _, file := range files {
		for parent := path.Dir(file.Path); parent != "."; parent = path.Dir(parent) {
			if seen[pathKey(parent)] {
				return fmt.Errorf("overlapping overlay paths %q and %q", parent, file.Path)
			}
		}
	}
	if err := saveState(dir, *state); err != nil {
		return err
	}
	for _, entry := range files {
		local, _ := overlayPath(entry.Path)
		if err := root.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if entry.Executable {
			mode = 0o755
		}
		file, err := root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = file.Write(entry.Data)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func reservedWorkerFile(name string) bool {
	for component := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(strings.TrimRight(component, ". "), ".env.worker") {
			return true
		}
	}
	return false
}

func overlayPath(name string) (string, error) {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") || reservedWorkerFile(name) {
		return "", fmt.Errorf("reserved or unsafe overlay path %q", name)
	}
	for component := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(strings.TrimRight(component, ". "), ".git") {
			return "", fmt.Errorf("reserved overlay path %q", name)
		}
	}
	return filepath.Localize(name)
}

func checkOverlayParents(root *os.Root, name string) error {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		local, _ := filepath.Localize(parent)
		info, err := root.Lstat(local)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("overlay path %q has a non-directory ancestor", name)
		}
	}
	return nil
}

func readOverlay(root *os.Root, local string) ([]byte, fs.FileInfo, error) {
	info, err := root.Lstat(local)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	if info.Size() > maxOverlayFile {
		return nil, nil, errors.New("file exceeds 5 MiB")
	}
	file, err := root.Open(local)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxOverlayFile+1))
	if len(data) > maxOverlayFile {
		return nil, nil, errors.New("file exceeds 5 MiB")
	}
	return data, info, err
}

func fingerprint(ctx context.Context, dir, head string, files []string) (string, error) {
	diff, err := trackedDiff(ctx, dir, head)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	hash := sha256.New()
	fmt.Fprintf(hash, "%x\n", sha256.Sum256(diff))
	for _, name := range files {
		local, err := overlayPath(name)
		if err != nil {
			return "", err
		}
		if err := checkOverlayParents(root, name); err != nil {
			return "", err
		}
		data, info, err := readOverlay(root, local)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%q %o %x\n", name, info.Mode()&0o111, sha256.Sum256(data))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func loadState(dir string) (workspaceState, error) {
	var state workspaceState
	gitDir, err := resolveGitDir(dir)
	if err != nil {
		return state, err
	}
	raw, err := readGitMetadata(gitDir, "banyan-state.json")
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(raw, &state)
	return state, err
}

func saveState(dir string, state workspaceState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	gitDir, err := resolveGitDir(dir)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(gitDir, "banyan-state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(gitDir, "banyan-state.json"))
}

func CollectBranchDiff(repoDir, baseHEAD string) (string, []string, error) {
	return collectBranchDiff(context.Background(), repoDir, baseHEAD)
}

func (workspace *Workspace) CollectBranchDiff(ctx context.Context, baseHEAD string) (string, []string, error) {
	if _, err := workspace.checkedGitDir(); err != nil {
		return "", nil, err
	}
	if err := workspace.saveManagedPaths(ctx); err != nil {
		return "", nil, err
	}
	return collectBranchDiff(ctx, workspace.Dir, baseHEAD)
}

func (workspace *Workspace) saveManagedPaths(ctx context.Context) error {
	files, err := untrackedPaths(ctx, workspace.Dir)
	if err != nil {
		return err
	}
	managed := slices.DeleteFunc(files, reservedWorkerFile)
	return saveState(workspace.Dir, workspaceState{ManagedPaths: managed})
}

func (workspace *Workspace) checkedGitDir() (string, error) {
	gitDir, err := resolveGitDir(workspace.Dir)
	if err != nil {
		return "", err
	}
	if pathKey(gitDir) != pathKey(workspace.gitDir) {
		return "", errors.New("workspace Git directory changed during the job")
	}
	return gitDir, nil
}

// CommitBranchSnapshot saves the worktree to the job branch using a temporary index.
// It returns the current branch tip if there are no changes to commit.
func (workspace *Workspace) CommitBranchSnapshot(ctx context.Context) (string, error) {
	jobID, ok := strings.CutPrefix(workspace.Branch, "banyan/")
	if !ok || !protocol.ValidJobID(jobID) {
		return "", errors.New("branch snapshot requires a valid job branch")
	}
	gitDir, err := workspace.checkedGitDir()
	if err != nil {
		return "", err
	}
	dir, ref := workspace.Dir, "refs/heads/"+workspace.Branch
	actual, err := git(ctx, dir, nil, "", "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read checked-out job branch: %w", err)
	}
	if strings.TrimSpace(string(actual)) != ref {
		return "", fmt.Errorf("cannot snapshot: worktree is no longer on job branch %q", workspace.Branch)
	}
	raw, err := git(ctx, dir, nil, "", "rev-parse", "--verify", "--end-of-options", ref)
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(raw))
	if err := workspace.saveManagedPaths(ctx); err != nil {
		return "", err
	}
	index, cleanup, err := copyWorktreeIndex(gitDir)
	if err != nil {
		return "", err
	}
	defer cleanup()
	// Keep worker-only files at their committed state even if the agent staged them.
	if _, err := git(ctx, dir, nil, index, "reset", "--quiet", "--no-refresh", head, "--", workerFilePathspec, workerDirPathspec); err != nil {
		return "", err
	}
	if err := stageWorktree(ctx, dir, index); err != nil {
		return "", err
	}
	tree, err := git(ctx, dir, nil, index, "write-tree")
	if err != nil {
		return "", err
	}
	parentTree, err := git(ctx, dir, nil, "", "rev-parse", "--verify", "--end-of-options", head+"^{tree}")
	if err != nil {
		return "", err
	}
	if bytes.Equal(bytes.TrimSpace(tree), bytes.TrimSpace(parentTree)) {
		return head, nil
	}
	identity := []string{
		"GIT_AUTHOR_NAME=Banyan", "GIT_COMMITTER_NAME=Banyan",
		"GIT_AUTHOR_EMAIL=banyan@local", "GIT_COMMITTER_EMAIL=banyan@local",
	}
	commit, err := gitWithEnv(ctx, dir, nil, "", identity, "commit-tree", strings.TrimSpace(string(tree)),
		"-p", head, "--no-gpg-sign", "-m", "Save Banyan agent worktree")
	if err != nil {
		return "", err
	}
	saved := strings.TrimSpace(string(commit))
	if _, err := git(ctx, dir, nil, "", "update-ref", ref, saved, head); err != nil {
		return "", err
	}
	return saved, nil
}

func collectBranchDiff(ctx context.Context, dir, base string) (string, []string, error) {
	if !commitFormat.MatchString(base) {
		return "", nil, errors.New("invalid base commit")
	}
	gitDir, err := resolveGitDir(dir)
	if err != nil {
		return "", nil, err
	}
	index, cleanup, err := copyWorktreeIndex(gitDir)
	if err != nil {
		return "", nil, err
	}
	defer cleanup()
	if err := stageWorktree(ctx, dir, index); err != nil {
		return "", nil, err
	}
	diff, err := git(ctx, dir, nil, index, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", base, "--")
	if err != nil {
		return "", nil, err
	}
	names, err := git(ctx, dir, nil, index, "diff", "--cached", "--name-only", "--no-renames", "-z", base, "--")
	return string(diff), gitPaths(names), err
}

func copyWorktreeIndex(gitDir string) (string, func(), error) {
	original, err := readGitMetadata(gitDir, "index")
	if err != nil {
		return "", nil, err
	}
	temp, err := os.MkdirTemp(gitDir, "banyan-index-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(temp) }
	index := filepath.Join(temp, "index")
	if err := os.WriteFile(index, original, 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return index, cleanup, nil
}

const (
	workerFilePathspec = ":(icase,glob)**/.env.worker"
	workerDirPathspec  = ":(icase,glob)**/.env.worker/**"
)

func stageWorktree(ctx context.Context, dir, index string) error {
	_, err := git(ctx, dir, nil, index, "add", "-A", "--", ".",
		":(exclude,icase,glob)**/.env.worker", ":(exclude,icase,glob)**/.env.worker/**")
	return err
}

func readGitMetadata(gitDir, name string) ([]byte, error) {
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Git metadata %q is not a regular file", name)
	}
	return root.ReadFile(name)
}
func trackedDiff(ctx context.Context, dir, head string) ([]byte, error) {
	return git(ctx, dir, nil, "", "diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", head, "--")
}

func untrackedPaths(ctx context.Context, dir string) ([]string, error) {
	raw, err := git(ctx, dir, nil, "", "ls-files", "--others", "--exclude-standard", "-z")
	paths := gitPaths(raw)
	slices.Sort(paths)
	return paths, err
}

func gitPaths(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

func pathKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}

func git(ctx context.Context, dir string, input []byte, index string, args ...string) ([]byte, error) {
	return gitWithEnv(ctx, dir, input, index, nil, args...)
}

func gitWithEnv(ctx context.Context, dir string, input []byte, index string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotePath=true", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	procutil.HideConsole(cmd)
	cmd.Dir = dir
	for _, pair := range cmd.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			continue
		}
		cmd.Env = append(cmd.Env, pair)
	}
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Env = append(cmd.Env, env...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return raw, fmt.Errorf("git %s (%s): %w", args[0], strings.TrimSpace(string(exit.Stderr)), err)
		}
		return raw, fmt.Errorf("git %s: %w", args[0], err)
	}
	return raw, nil
}
