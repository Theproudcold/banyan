package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

type transferRoot struct {
	declared, resolved string
}

func configureTransferRoots(workspace string, allowed []string) (string, []transferRoot, error) {
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", nil, err
	}
	if len(allowed) == 0 {
		allowed = []string{workspace}
	}
	roots := make([]transferRoot, 0, len(allowed))
	for _, name := range allowed {
		declared, err := filepath.Abs(name)
		if err != nil {
			return "", nil, fmt.Errorf("allowed_transfer_roots: %w", err)
		}
		resolved, err := filepath.EvalSymlinks(declared)
		if errors.Is(err, fs.ErrNotExist) {
			resolved = declared
		} else if err != nil {
			return "", nil, fmt.Errorf("allowed_transfer_roots: %w", err)
		}
		roots = append(roots, transferRoot{declared: declared, resolved: resolved})
	}
	return workspace, roots, nil
}

func (worker *Worker) transferFiles(ctx context.Context, request protocol.JobRequest, result *protocol.JobResult) error {
	var input protocol.TransferPayload
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	if input.SourceDir != "" || len(input.Paths) != 0 || input.GitDirty {
		return errors.New("transfer payload must contain prepared files or patch")
	}
	if input.Patch != "" && len(input.Files) != 0 {
		return errors.New("patch and files cannot be combined")
	}
	if input.Patch == "" && (input.PatchEncoding != "" || input.PatchSHA256 != "") {
		return errors.New("patch_encoding and patch_sha256 require patch")
	}
	// Keep the preflight and writes of overlapping transfer jobs from interleaving.
	select {
	case worker.transferSlot <- struct{}{}:
		defer func() { <-worker.transferSlot }()
	case <-ctx.Done():
		return ctx.Err()
	}

	allowed, relative, target, err := worker.resolveTransferTarget(input.TargetDir)
	if err != nil {
		return err
	}
	defer allowed.Close()
	output := &protocol.TransferResult{TargetDir: target, DryRun: input.DryRun, Warnings: input.Warnings}

	if input.Patch != "" {
		root, err := openTransferTarget(allowed, relative)
		if err != nil {
			return err
		}
		defer root.Close()
		err = applyTransferPatch(ctx, root, input.TransferRequest, output)
		if err != nil {
			return err
		}
		result.Summary = fmt.Sprintf("Applied patch to %d path(s)", len(output.Files))
	} else {
		if err := applyTransferFiles(ctx, allowed, relative, input.TransferRequest, output); err != nil {
			return err
		}
		result.Summary = fmt.Sprintf("Processed %d file transfer path(s)", len(output.Files))
	}
	if input.DryRun {
		result.Summary = fmt.Sprintf("Checked %d transfer path(s) (dry run)", len(output.Files))
	}
	result.ExitCode, result.Transfer = 0, output
	return nil
}

func (worker *Worker) resolveTransferTarget(target string) (*os.Root, string, string, error) {
	if strings.TrimSpace(target) == "" {
		return nil, "", "", errors.New("target_dir is required")
	}
	if !filepath.IsAbs(target) {
		if filepath.VolumeName(target) != "" || strings.HasPrefix(filepath.ToSlash(target), "/") {
			return nil, "", "", errors.New("target_dir must resolve within allowed_transfer_roots")
		}
		target = filepath.Join(worker.transferWorkspace, target)
	}
	target = filepath.Clean(target)
	var best, relative string
	matchLength := -1
	for _, root := range worker.transferRoots {
		for _, base := range []string{root.declared, root.resolved} {
			rel, err := filepath.Rel(base, target)
			if err == nil && filepath.IsLocal(rel) && len(base) > matchLength {
				best, relative, matchLength = root.resolved, filepath.ToSlash(rel), len(base)
			}
		}
	}
	if matchLength < 0 {
		return nil, "", "", fmt.Errorf("target_dir %q is outside allowed_transfer_roots", target)
	}
	if relative != "." {
		if err := transfer.ValidatePath(relative); err != nil {
			return nil, "", "", fmt.Errorf("target_dir: %w", err)
		}
	}
	absolute := filepath.Join(best, filepath.FromSlash(relative))
	if err := transfer.ValidateLocation(absolute); err != nil {
		return nil, "", "", fmt.Errorf("target_dir: %w", err)
	}
	current, err := filepath.EvalSymlinks(best)
	if err != nil {
		return nil, "", "", fmt.Errorf("allowed_transfer_roots: %w", err)
	}
	if transfer.Key(current) != transfer.Key(best) {
		return nil, "", "", fmt.Errorf("allowed_transfer_roots path %q changed since worker startup", best)
	}
	root, err := os.OpenRoot(best)
	if err != nil {
		return nil, "", "", fmt.Errorf("allowed_transfer_roots: %w", err)
	}
	return root, relative, absolute, nil
}

func openTransferTarget(allowed *os.Root, relative string) (*os.Root, error) {
	if err := transfer.CheckDirectories(allowed, relative); err != nil {
		return nil, fmt.Errorf("target_dir: %w", err)
	}
	return allowed.OpenRoot(relative)
}

type preparedFile struct {
	result protocol.TransferFileResult
	data   []byte
	mode   fs.FileMode
}

func applyTransferFiles(ctx context.Context, allowed *os.Root, relative string, input protocol.TransferRequest, output *protocol.TransferResult) error {
	names := make([]string, 0, len(input.Files))
	for _, file := range input.Files {
		names = append(names, file.Path)
	}
	if err := transfer.ValidatePaths(names); err != nil {
		return err
	}

	root, err := openTransferTarget(allowed, relative)
	if err != nil && (input.DryRun || !errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	if root != nil {
		defer root.Close()
	}
	prepared := make([]preparedFile, 0, len(input.Files))
	for _, file := range input.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := preflightTransferFile(root, file, input.DryRun)
		if err != nil {
			return fmt.Errorf("transfer path %q: %w", file.Path, err)
		}
		output.TotalBytes += uint64(len(entry.data))
		if output.TotalBytes > transfer.MaxTotalBytes {
			return errors.New("transfer exceeds 32 MiB of file data")
		}
		prepared = append(prepared, entry)
	}
	for _, entry := range prepared {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.result.Path
		switch entry.result.Action {
		case "written":
			if root == nil {
				if err := allowed.MkdirAll(relative, 0o755); err != nil {
					return err
				}
				root, err = openTransferTarget(allowed, relative)
				if err != nil {
					return err
				}
				defer root.Close()
			}
			if err := writeTransferFile(root, name, bytes.NewReader(entry.data), entry.mode); err != nil {
				return err
			}
		case "deleted":
			if err := deleteTransferFile(root, name); err != nil {
				return err
			}
		}
		output.Files = append(output.Files, entry.result)
	}
	return nil
}

func preflightTransferFile(root *os.Root, file protocol.TransferFile, dryRun bool) (preparedFile, error) {
	entry := preparedFile{result: protocol.TransferFileResult{Path: file.Path, Action: "unchanged"}, mode: 0o644}
	var info fs.FileInfo
	if root != nil {
		var err error
		info, err = transfer.LstatFile(root, file.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return entry, err
		}
	}
	if file.Delete {
		if file.Data != "" || file.SHA256 != "" {
			return entry, errors.New("delete cannot include data or SHA-256")
		}
		if info != nil {
			entry.result.Action = "deleted"
			if dryRun {
				entry.result.Action = "would_delete"
			}
		}
		return entry, nil
	}
	data, digest, err := transfer.Decode(file.Data, file.Encoding, file.SHA256, transfer.MaxFileBytes, true)
	if err != nil {
		return entry, err
	}
	entry.data, entry.result.SizeBytes, entry.result.SHA256 = data, len(data), digest
	if file.Executable {
		entry.mode = 0o755
	}
	if info != nil && info.Size() == int64(len(data)) && (runtime.GOOS == "windows" || (info.Mode()&0o111 != 0) == file.Executable) {
		_, current, err := fingerprintFile(root, file.Path, info)
		if err != nil || current == digest {
			return entry, err
		}
	}
	entry.result.Action = "written"
	if dryRun {
		entry.result.Action = "would_write"
	}
	return entry, nil
}

func writeTransferFile(root *os.Root, name string, source io.Reader, mode fs.FileMode) error {
	if _, err := transfer.LstatFile(root, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := path.Dir(name)
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	if err := transfer.CheckDirectories(root, parent); err != nil {
		return err
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	temp := ".banyan-transfer-" + rand.Text()
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dir.Remove(temp)
	_, err = io.Copy(file, source)
	if err == nil && runtime.GOOS != "windows" {
		err = file.Chmod(mode)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	base := path.Base(name)
	if _, err := transfer.LstatFile(dir, base); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return dir.Rename(temp, base)
}

func deleteTransferFile(root *os.Root, name string) error {
	if _, err := transfer.LstatFile(root, name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return root.Remove(name)
}

func fingerprintFile(root *os.Root, name string, info fs.FileInfo) (int, string, error) {
	file, err := transfer.OpenFile(root, name, info)
	if err != nil {
		return 0, "", err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	return int(size), hex.EncodeToString(hash.Sum(nil)), err
}

var patchMode = regexp.MustCompile(`(?m)^(?:(?:old mode|new mode|new file mode|deleted file mode)[ \t]+|index [[:xdigit:]]+\.\.[[:xdigit:]]+[ \t]+)([0-7]+)`)

func applyTransferPatch(ctx context.Context, root *os.Root, input protocol.TransferRequest, output *protocol.TransferResult) error {
	patch, digest, err := transfer.Decode(input.Patch, input.PatchEncoding, input.PatchSHA256, transfer.MaxPatchBytes, true)
	if err != nil {
		return fmt.Errorf("patch: %w", err)
	}
	for _, match := range patchMode.FindAllSubmatch(patch, -1) {
		mode, err := strconv.ParseUint(string(match[1]), 8, 32)
		if err != nil || mode&0o170000 != 0o100000 {
			return errors.New("patch must use regular file modes (symlink mode 120000 and submodule mode 160000 are forbidden)")
		}
	}
	// Git parses and applies the patch in a private directory. Only validated
	// regular files are copied across the target root boundary in either direction.
	staging, err := os.MkdirTemp("", "banyan-patch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	names, err := patchPaths(ctx, staging, patch)
	if err != nil {
		return err
	}
	scratch, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer scratch.Close()
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := transfer.LstatFile(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := copyTransferFile(scratch, root, name, info); err != nil {
			return err
		}
	}
	if _, err := transfer.GitApply(ctx, staging, patch, "--check", "--whitespace=nowarn"); err != nil {
		return err
	}
	output.PatchSHA256 = digest
	if input.DryRun {
		for _, name := range names {
			output.Files = append(output.Files, protocol.TransferFileResult{Path: name, Action: "would_patch"})
		}
		return nil
	}
	if _, err := transfer.GitApply(ctx, staging, patch, "--whitespace=nowarn"); err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := protocol.TransferFileResult{Path: name, Action: "patched"}
		info, err := transfer.LstatFile(scratch, name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			entry.Action = "deleted"
			err = deleteTransferFile(root, name)
		case err == nil:
			if err = copyTransferFile(root, scratch, name, info); err == nil {
				info, err = transfer.LstatFile(root, name)
			}
			if err == nil {
				entry.SizeBytes, entry.SHA256, err = fingerprintFile(root, name, info)
			}
		}
		if err != nil {
			return err
		}
		output.TotalBytes += uint64(entry.SizeBytes)
		output.Files = append(output.Files, entry)
	}
	output.PatchApplied = true
	return nil
}

func copyTransferFile(destination, source *os.Root, name string, info fs.FileInfo) error {
	file, err := transfer.OpenFile(source, name, info)
	if err != nil {
		return err
	}
	defer file.Close()
	return writeTransferFile(destination, name, file, info.Mode().Perm())
}

func patchPaths(ctx context.Context, dir string, patch []byte) ([]string, error) {
	seen := make(map[string]bool)
	// Git apply reports the destination in numstat. Reverse numstat exposes
	// the other side of renames and copies, which must also be validated.
	for _, reverse := range [][]string{nil, {"--reverse"}} {
		args := append([]string{"--numstat", "-z"}, reverse...)
		raw, err := transfer.GitApply(ctx, dir, patch, args...)
		if err != nil {
			return nil, err
		}
		if len(raw) > 0 && raw[len(raw)-1] != 0 {
			return nil, errors.New("invalid Git patch numstat")
		}
		entries := strings.Split(string(raw), "\x00")
		for i := 0; i < len(entries)-1; i++ {
			parts := strings.SplitN(entries[i], "\t", 3)
			if len(parts) != 3 {
				return nil, errors.New("invalid Git patch numstat record")
			}
			paths := parts[2:]
			if parts[2] == "" {
				if i+2 >= len(entries)-1 {
					return nil, errors.New("missing Git patch rename paths")
				}
				paths = entries[i+1 : i+3]
				i += 2
			}
			for _, name := range paths {
				if err := transfer.ValidatePath(name); err != nil {
					return nil, err
				}
				seen[name] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil, errors.New("patch must affect at least one file")
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, transfer.ValidatePaths(names)
}
