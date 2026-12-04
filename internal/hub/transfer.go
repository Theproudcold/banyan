package hub

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"banyan/internal/protocol"
	"banyan/internal/transfer"
	"banyan/internal/ws"
)

func (hub *Hub) serveTransfer(w http.ResponseWriter, r *http.Request) {
	var input protocol.TransferRequest
	if err := readJSONLimit(w, r, &input, transfer.MaxRequestBytes); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session, ok := readJobSession(w, r, nil, "")
	if !ok {
		return
	}
	session.setHints(cmp.Or(input.SourceDir, input.TargetDir), "")
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	prepared, err := prepareTransfer(ctx, input)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload, err := json.Marshal(prepared)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(payload) > ws.MaxMessageSize-(16<<10) {
		writeError(w, http.StatusRequestEntityTooLarge, "transfer exceeds the worker transport limit")
		return
	}
	hub.acceptJob(w, protocol.JobRequest{Kind: protocol.TransferFilesJob, Selector: input.Selector, Payload: payload}, "", session)
}

func prepareTransfer(ctx context.Context, input protocol.TransferRequest) (protocol.TransferPayload, error) {
	prepared := protocol.TransferPayload{TransferRequest: input}
	if strings.TrimSpace(input.TargetDir) == "" {
		return prepared, errors.New("target_dir is required")
	}
	fileMode := input.SourceDir != "" || len(input.Paths) != 0 || input.GitDirty || len(input.Files) != 0
	if input.Patch != "" {
		if fileMode {
			return prepared, errors.New("patch and file transfer inputs cannot be combined")
		}
		raw, digest, err := transfer.Decode(input.Patch, input.PatchEncoding, input.PatchSHA256, transfer.MaxPatchBytes, false)
		if err != nil {
			return prepared, fmt.Errorf("patch: %w", err)
		}
		if len(raw) == 0 {
			return prepared, errors.New("patch must not be empty")
		}
		prepared.Patch, prepared.PatchEncoding, prepared.PatchSHA256 = base64.StdEncoding.EncodeToString(raw), "base64", digest
		return prepared, nil
	}
	if !fileMode {
		return prepared, errors.New("provide source_dir, files or patch")
	}
	if input.PatchEncoding != "" || input.PatchSHA256 != "" {
		return prepared, errors.New("patch_encoding and patch_sha256 require patch")
	}
	if input.SourceDir == "" && (len(input.Paths) != 0 || input.GitDirty) {
		return prepared, errors.New("paths and git_dirty require source_dir")
	}
	files := make([]protocol.TransferFile, 0, len(input.Files))
	var total int
	for _, file := range input.Files {
		if file.Delete {
			if file.Data != "" || file.SHA256 != "" {
				return prepared, fmt.Errorf("%q: delete cannot include data or SHA-256", file.Path)
			}
		} else {
			raw, digest, err := transfer.Decode(file.Data, file.Encoding, file.SHA256, transfer.MaxFileBytes, false)
			if err != nil {
				return prepared, fmt.Errorf("%q: %w", file.Path, err)
			}
			total += len(raw)
			if total > transfer.MaxTotalBytes {
				return prepared, errors.New("transfer exceeds 32 MiB of file data")
			}
			file.Data, file.Encoding, file.SHA256 = base64.StdEncoding.EncodeToString(raw), "base64", digest
		}
		files = append(files, file)
	}
	if input.SourceDir != "" {
		var err error
		files, prepared.Warnings, err = collectTransferFiles(ctx, input, files, total)
		if err != nil {
			return prepared, err
		}
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Path)
	}
	if err := transfer.ValidatePaths(names); err != nil {
		return prepared, err
	}
	prepared.Files = files
	prepared.SourceDir, prepared.Paths, prepared.GitDirty = "", nil, false
	return prepared, nil
}

type sourcePath struct {
	name              string
	explicit, deleted bool
}

func collectTransferFiles(ctx context.Context, input protocol.TransferRequest, files []protocol.TransferFile, total int) ([]protocol.TransferFile, []string, error) {
	if strings.TrimSpace(input.SourceDir) == "" || (!input.GitDirty && len(input.Paths) == 0) {
		return nil, nil, errors.New("source_dir requires git_dirty or paths")
	}
	dir, err := filepath.Abs(input.SourceDir)
	if err != nil {
		return nil, nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("source_dir: %w", err)
	}
	if err := transfer.ValidateLocation(dir); err != nil {
		return nil, nil, fmt.Errorf("source_dir: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("source_dir: %w", err)
	}
	defer root.Close()
	paths := make(map[string]sourcePath)
	for _, name := range input.Paths {
		if err := transfer.ValidatePath(name); err != nil {
			return nil, nil, err
		}
		paths[transfer.Key(name)] = sourcePath{name: name, explicit: true}
	}
	var special map[string]bool
	if input.GitDirty {
		special, err = collectGitDirty(ctx, dir, paths)
		if err != nil {
			return nil, nil, err
		}
	}
	ordered := make([]string, 0, len(paths))
	for key := range paths {
		ordered = append(ordered, key)
	}
	slices.Sort(ordered)
	var warnings []string
	for _, key := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		entry := paths[key]
		info, err := transfer.LstatFile(root, entry.name)
		switch {
		case errors.Is(err, fs.ErrNotExist) && entry.deleted && !special[key]:
			files = append(files, protocol.TransferFile{Path: entry.name, Delete: true})
			continue
		case !entry.explicit && (errors.Is(err, transfer.ErrNotRegular) || (errors.Is(err, fs.ErrNotExist) && special[key])):
			warnings = append(warnings, fmt.Sprintf("Skipped non-regular Git path %q", entry.name))
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("source path %q: %w", entry.name, err)
		}
		if info.Size() > transfer.MaxFileBytes || info.Size() > int64(transfer.MaxTotalBytes-total) {
			return nil, nil, fmt.Errorf("source path %q exceeds the transfer size limit", entry.name)
		}
		file, err := transfer.OpenFile(root, entry.name, info)
		if err != nil {
			return nil, nil, err
		}
		remaining := min(transfer.MaxFileBytes, transfer.MaxTotalBytes-total)
		raw, err := io.ReadAll(io.LimitReader(file, int64(remaining)+1))
		file.Close()
		if err != nil {
			return nil, nil, err
		}
		if len(raw) > remaining {
			return nil, nil, fmt.Errorf("source path %q exceeds the transfer size limit", entry.name)
		}
		total += len(raw)
		files = append(files, protocol.TransferFile{
			Path: entry.name, Data: base64.StdEncoding.EncodeToString(raw), Encoding: "base64",
			SHA256: transfer.Digest(raw), Executable: info.Mode()&0o111 != 0,
		})
	}
	return files, warnings, nil
}

func collectGitDirty(ctx context.Context, dir string, paths map[string]sourcePath) (map[string]bool, error) {
	rawPrefix, err := transfer.Git(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(string(rawPrefix), "\n")
	raw, err := transfer.Git(ctx, dir, "status", "--porcelain=v1", "-z", "-uall", "--renames", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	entries := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	mayDelete := false
	add := func(name string, deleted bool) error {
		name, inside := strings.CutPrefix(name, prefix)
		if !inside || name == "" {
			return nil
		}
		if err := transfer.ValidatePath(name); err != nil {
			return err
		}
		key := transfer.Key(name)
		entry := paths[key]
		if entry.name == "" {
			entry.name = name
		}
		entry.deleted = entry.deleted || deleted
		mayDelete = mayDelete || deleted
		paths[key] = entry
		return nil
	}
	for i := 0; len(raw) != 0 && i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 || entry[2] != ' ' {
			return nil, errors.New("invalid Git status record")
		}
		status, name := entry[:2], entry[3:]
		if status == "??" {
			// Git reports embedded repositories as an untracked directory.
			name = strings.TrimSuffix(name, "/")
		}
		if err := add(name, strings.Contains(status, "D")); err != nil {
			return nil, err
		}
		if strings.ContainsAny(status, "RC") {
			i++
			if i == len(entries) || entries[i] == "" {
				return nil, errors.New("missing original path in Git status")
			}
			if strings.Contains(status, "R") {
				if err := add(entries[i], true); err != nil {
					return nil, err
				}
			}
		}
	}
	if !mayDelete {
		return nil, nil
	}
	return gitSpecialPaths(ctx, dir, prefix)
}

func gitSpecialPaths(ctx context.Context, dir, prefix string) (map[string]bool, error) {
	index, err := transfer.Git(ctx, dir, "ls-files", "--full-name", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	// A staged deletion may only exist in HEAD. An unborn branch has no HEAD.
	var tree []byte
	if _, err := transfer.Git(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		tree, err = transfer.Git(ctx, dir, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
		if err != nil {
			return nil, err
		}
	} else {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return nil, err
		}
	}
	special := make(map[string]bool)
	for _, raw := range [][]byte{index, tree} {
		for line := range strings.SplitSeq(string(raw), "\x00") {
			meta, name, _ := strings.Cut(line, "\t")
			mode, _, _ := strings.Cut(meta, " ")
			if name, ok := strings.CutPrefix(name, prefix); ok && (mode == "120000" || mode == "160000") {
				special[transfer.Key(name)] = true
			}
		}
	}
	return special, nil
}
