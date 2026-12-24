package worker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

func (worker *Worker) fetchFiles(ctx context.Context, input protocol.FetchFilesRequest, result *protocol.FetchFilesResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := transfer.ValidateFetchRequest(input); err != nil {
		return err
	}
	allowed, relative, source, err := worker.resolveTransferTarget(input.SourceDir)
	if err != nil {
		return fmt.Errorf("source_dir: %w", err)
	}
	defer allowed.Close()
	root, err := openTransferTarget(allowed, relative)
	if err != nil {
		return fmt.Errorf("source_dir: %w", err)
	}
	defer root.Close()
	result.Mode, result.SourceDir, result.DryRun = input.Mode, source, input.DryRun
	switch input.Mode {
	case "list":
		return listFetchEntries(ctx, root, input, result)
	case "read":
		return readFetchFile(ctx, root, input, result)
	case "pull":
		return pullFetchFiles(ctx, root, input.Paths, result)
	}
	return nil
}

func listFetchEntries(ctx context.Context, root *os.Root, input protocol.FetchFilesRequest, result *protocol.FetchFilesResponse) error {
	depth, limit := input.MaxDepth, input.Limit
	if depth == 0 {
		depth = 2
	}
	if limit == 0 {
		limit = 200
	}
	fullPath := strings.Contains(input.Glob, "/")
	// Keep the first limit+1 matches in path order, regardless of the filesystem's order.
	entries := make([]protocol.FetchEntry, 0, limit+1)
	err := walkFetchEntries(ctx, root, "", depth, func(name string, info fs.FileInfo) {
		matchName := path.Base(name)
		if fullPath {
			matchName = name
		}
		if input.Glob != "" {
			if matched, _ := path.Match(input.Glob, matchName); !matched {
				return
			}
		}
		index, _ := slices.BinarySearchFunc(entries, name, func(entry protocol.FetchEntry, name string) int {
			return strings.Compare(entry.Path, name)
		})
		if index > limit {
			return
		}
		if len(entries) > limit {
			entries = entries[:limit]
		}
		entry := protocol.FetchEntry{Path: name, Type: "dir", ModTime: info.ModTime()}
		if info.Mode().IsRegular() {
			entry.Type, entry.SizeBytes = "file", info.Size()
		}
		entries = slices.Insert(entries, index, entry)
	})
	result.Truncated = len(entries) > limit
	result.Entries = entries[:min(len(entries), limit)]
	return err
}

func walkFetchEntries(ctx context.Context, root *os.Root, prefix string, depth int, visit func(string, fs.FileInfo)) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, readErr := dir.ReadDir(128)
		for _, entry := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if strings.EqualFold(name, ".git") || strings.EqualFold(name, ".env.worker") {
				continue
			}
			info, err := root.Lstat(name)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				continue
			}
			relative := path.Join(prefix, name)
			visit(relative, info)
			if info.IsDir() && depth > 1 {
				child, err := transfer.OpenDirectory(root, name, false)
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, transfer.ErrNotRegular) {
					continue
				}
				if err != nil {
					return err
				}
				err = walkFetchEntries(ctx, child, relative, depth-1, visit)
				child.Close()
				if err != nil {
					return err
				}
			}
		}
		if readErr == io.EOF || errors.Is(readErr, fs.ErrPermission) {
			return ctx.Err()
		}
		if readErr != nil {
			return readErr
		}
	}
}

func readFetchFile(ctx context.Context, root *os.Root, input protocol.FetchFilesRequest, result *protocol.FetchFilesResponse) error {
	result.Path = input.Path
	if input.Raw {
		data, _, err := readBoundedFetchFile(ctx, root, input.Path, transfer.MaxFileBytes)
		if err != nil {
			return err
		}
		result.SizeBytes, result.SHA256 = int64(len(data)), transfer.Digest(data)
		if mimeType := fetchImageMIME(input.Path, data); mimeType != "" {
			result.MIMEType, result.Encoding, result.Data = mimeType, "base64", base64.StdEncoding.EncodeToString(data)
		} else if utf8.Valid(data) {
			result.MIMEType, result.Encoding, result.Data = "text/plain", "utf8", string(data)
		} else {
			result.MIMEType, result.Encoding, result.Data = "application/octet-stream", "base64", base64.StdEncoding.EncodeToString(data)
		}
		return nil
	}

	info, err := transfer.LstatFile(root, input.Path)
	if err != nil {
		return err
	}
	file, err := transfer.OpenFile(root, input.Path, info)
	if err != nil {
		return err
	}
	defer file.Close()
	limit := input.Limit
	if limit == 0 {
		limit = 200
	}
	reader := &fetchReader{ctx: ctx, source: file}
	hash := sha256.New()
	slice, err := logclean.ReadTextReader(ctx, io.TeeReader(reader, hash), input.Offset, limit, 500, input.Grep, input.Tail)
	if err != nil {
		return err
	}
	result.Lines, result.TotalLines = slice.Lines, slice.TotalLines
	result.StartOffset, result.NextOffset = slice.StartOffset, slice.NextOffset
	result.LinesClipped, result.Truncated = slice.LinesClipped, slice.Truncated
	result.SizeBytes = reader.size
	if reader.size == info.Size() {
		result.SHA256 = hex.EncodeToString(hash.Sum(nil))
	}
	return nil
}

func fetchImageMIME(name string, data []byte) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".tiff":
		return "image/tiff"
	}
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, "image/") && logclean.RawArtifactMIME(detected) == detected {
		return detected
	}
	return ""
}

func pullFetchFiles(ctx context.Context, root *os.Root, paths []string, result *protocol.FetchFilesResponse) error {
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := min(transfer.MaxFileBytes, transfer.MaxTotalBytes-int(result.TotalBytes))
		data, info, err := readBoundedFetchFile(ctx, root, name, remaining)
		if err != nil {
			return fmt.Errorf("source path %q: %w", name, err)
		}
		result.TotalBytes += uint64(len(data))
		result.Files = append(result.Files, protocol.FetchedFile{
			Path: name, SizeBytes: len(data), SHA256: transfer.Digest(data), Executable: info.Mode()&0o111 != 0,
			Data: base64.StdEncoding.EncodeToString(data), Encoding: "base64",
		})
	}
	return nil
}

func readBoundedFetchFile(ctx context.Context, root *os.Root, name string, limit int) ([]byte, fs.FileInfo, error) {
	info, err := transfer.LstatFile(root, name)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() > int64(limit) {
		return nil, nil, fmt.Errorf("file exceeds the %d-byte read limit", limit)
	}
	file, err := transfer.OpenFile(root, name, info)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(&fetchReader{ctx: ctx, source: file}, int64(limit)+1))
	if err == nil && len(data) > limit {
		err = fmt.Errorf("file exceeds the %d-byte read limit", limit)
	}
	if err != nil {
		return nil, nil, err
	}
	return data, info, ctx.Err()
}

type fetchReader struct {
	ctx    context.Context
	source io.Reader
	size   int64
}

func (reader *fetchReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := reader.source.Read(p)
	reader.size += int64(n)
	return n, err
}
