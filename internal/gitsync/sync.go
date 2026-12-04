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
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"lanmesh/internal/protocol"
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

// AddBundle includes a compressed local history only when the worker needs it.
func AddBundle(ctx context.Context, repoPath string, payload *SyncPayload) error {
	dir, err := repositoryRoot(ctx, repoPath)
	if err != nil {
		return err
	}
	if repoID(dir) != payload.RepoID {
		return errors.New("repository path changed while preparing the snapshot")
	}
	bundle, err := git(ctx, dir, nil, "", "bundle", "create", "-", "HEAD")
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
	root string
}

func NewManager(workspaceRoot string) (*Manager, error) {
	root, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &Manager{root: root}, nil
}

type Workspace struct {
	Dir       string
	Branch    string
	Unchanged bool
	lease     *os.File
	once      sync.Once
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lease, err := manager.lockWorkspace(payload.RepoID)
	if err != nil {
		return nil, fmt.Errorf("lease for %s (%w)", payload.RepoID, err)
	}
	workspace := &Workspace{Dir: filepath.Join(manager.root, payload.RepoID), lease: lease}
	if err := workspace.prepare(ctx, payload, mode, jobID); err != nil {
		workspace.Release()
		return nil, err
	}
	return workspace, nil
}

func (manager *Manager) lockWorkspace(id string) (*os.File, error) {
	root, err := os.OpenRoot(manager.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join(".lanmesh", "workspace-locks")
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := root.OpenFile(filepath.Join(dir, id+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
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

func (workspace *Workspace) prepare(ctx context.Context, payload *SyncPayload, mode, jobID string) error {
	hash, err := snapshotHash(payload)
	if err != nil {
		return err
	}
	if hash != payload.SnapshotHash {
		return errors.New("snapshot hash does not match its contents")
	}
	dir := workspace.Dir
	if err := ensureCommit(ctx, dir, payload); err != nil {
		return err
	}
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
	if err := removeManaged(ctx, dir, root, state.ManagedPaths); err != nil {
		return err
	}
	if err := resetTracked(ctx, dir, root, payload.HEAD); err != nil {
		return err
	}
	if err := saveState(dir, workspaceState{}); err != nil {
		return err
	}
	if mode == WriteBranch {
		files, err := untrackedPaths(ctx, dir)
		if err != nil {
			return err
		}
		for _, name := range files {
			if !reservedWorkerFile(name) {
				return fmt.Errorf("clean write branch requires moving unmanaged file %q out of the workspace", name)
			}
		}
		workspace.Branch = "lanmesh/" + jobID
		_, err = git(ctx, dir, nil, "", "switch", "-C", workspace.Branch, payload.HEAD)
		return err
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
	file, err := os.CreateTemp(filepath.Join(dir, ".git"), "lanmesh-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, copyErr := io.Copy(file, base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload.Bundle)))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	if _, err := git(ctx, dir, nil, "", "fetch", "--no-tags", file.Name(), "HEAD"); err != nil {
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
	raw, err := os.ReadFile(filepath.Join(dir, ".git", "lanmesh-state.json"))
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
	gitDir := filepath.Join(dir, ".git")
	file, err := os.CreateTemp(gitDir, "lanmesh-state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(gitDir, "lanmesh-state.json"))
}

func CollectBranchDiff(repoDir, baseHEAD string) (string, []string, error) {
	return collectBranchDiff(context.Background(), repoDir, baseHEAD)
}

func (workspace *Workspace) CollectBranchDiff(ctx context.Context, baseHEAD string) (string, []string, error) {
	files, err := untrackedPaths(ctx, workspace.Dir)
	if err != nil {
		return "", nil, err
	}
	managed := slices.DeleteFunc(files, reservedWorkerFile)
	if err := saveState(workspace.Dir, workspaceState{ManagedPaths: managed}); err != nil {
		return "", nil, err
	}
	return collectBranchDiff(ctx, workspace.Dir, baseHEAD)
}

func collectBranchDiff(ctx context.Context, dir, base string) (string, []string, error) {
	if !commitFormat.MatchString(base) {
		return "", nil, errors.New("invalid base commit")
	}
	temp, err := os.MkdirTemp(filepath.Join(dir, ".git"), "lanmesh-index-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(temp)
	index := filepath.Join(temp, "index")
	original, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(index, original, 0o600); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, dir, nil, index, "add", "-A", "--", ".", ":(exclude,icase,glob)**/.env.worker", ":(exclude,icase,glob)**/.env.worker/**"); err != nil {
		return "", nil, err
	}
	diff, err := git(ctx, dir, nil, index, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", base, "--")
	if err != nil {
		return "", nil, err
	}
	names, err := git(ctx, dir, nil, index, "diff", "--cached", "--name-only", "--no-renames", "-z", base, "--")
	return string(diff), gitPaths(names), err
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
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotePath=true", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	for _, pair := range cmd.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_GRAFT_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, pair)
	}
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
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
