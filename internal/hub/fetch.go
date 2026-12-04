package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

func (hub *Hub) serveFetchFiles(w http.ResponseWriter, r *http.Request) {
	var input protocol.FetchFilesRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := transfer.ValidateFetchRequest(input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var dest string
	if input.Mode == "pull" {
		var err error
		dest, err = validateFetchDestination(input.DestDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	node, err := hub.selectJobNode(input.Selector, false)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	// A zero ScheduleSelector struct would still serialize as an empty object.
	workerReq := struct {
		protocol.FetchFilesRequest
		Selector *protocol.ScheduleSelector `json:"selector,omitempty"`
	}{FetchFilesRequest: input}
	workerReq.DestDir, workerReq.FetchFilesRequest.Selector = "", protocol.ScheduleSelector{}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	envelope, err := hub.callWorker(ctx, node.NodeID, protocol.FetchFiles, protocol.FetchFilesResult, workerReq)
	cancel()
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var result protocol.FetchFilesResponse
	if err := json.Unmarshal(envelope.Payload, &result); err != nil {
		writeError(w, http.StatusBadGateway, "worker returned an invalid fetch response")
		return
	}
	if result.NotFound {
		message := result.Error
		if message == "" {
			message = "source path not found"
		}
		writeError(w, http.StatusNotFound, message)
		return
	}
	if result.Error != "" {
		writeError(w, http.StatusBadRequest, result.Error)
		return
	}
	if result.Mode != input.Mode || (input.Mode == "read" && result.Path != input.Path) {
		writeError(w, http.StatusBadGateway, "worker returned an invalid fetch response")
		return
	}
	if input.Mode == "pull" {
		prepared, total, err := verifyFetchedFiles(r.Context(), input.Paths, result.Files)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := hub.storeFetchedFiles(r.Context(), dest, input.DryRun, prepared); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("dest_dir: %v", err))
			return
		}
		result.DestDir, result.DryRun, result.TotalBytes = dest, input.DryRun, total
	}
	result.NodeID = node.NodeID
	writeJSON(w, http.StatusOK, result)
}

func validateFetchDestination(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("dest_dir is required for pull")
	}
	dir, err := filepath.Abs(name)
	if err == nil {
		err = transfer.ValidateLocation(dir)
	}
	if err == nil {
		root, openErr := openFetchDestination(dir, false)
		if root != nil {
			root.Close()
		}
		if !errors.Is(openErr, fs.ErrNotExist) {
			err = openErr
		}
	}
	if err != nil {
		return "", fmt.Errorf("dest_dir: %w", err)
	}
	return dir, nil
}

func openFetchDestination(dir string, create bool) (*os.Root, error) {
	base := filepath.VolumeName(dir) + string(filepath.Separator)
	relative, err := filepath.Rel(base, dir)
	if err != nil {
		return nil, err
	}
	relative = filepath.ToSlash(relative)
	// Reject Windows aliases such as short names and trailing dots.
	if runtime.GOOS == "windows" && relative != "." {
		if err := transfer.ValidatePath(relative); err != nil {
			return nil, err
		}
	}
	volume, err := os.OpenRoot(base)
	if err != nil {
		return nil, fmt.Errorf("open destination volume: %v", err)
	}
	defer volume.Close()
	return transfer.OpenDirectory(volume, relative, create)
}

type preparedFetchFile struct {
	result *protocol.FetchedFile
	data   []byte
}

func verifyFetchedFiles(ctx context.Context, paths []string, files []protocol.FetchedFile) ([]preparedFetchFile, uint64, error) {
	if len(paths) != len(files) {
		return nil, 0, errors.New("worker returned an unexpected number of files")
	}
	requested := make(map[string]bool, len(paths))
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		requested[name] = true
	}
	names := make([]string, len(files))
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if !requested[file.Path] {
			return nil, 0, fmt.Errorf("worker returned an unexpected file %q", file.Path)
		}
		names[i] = file.Path
	}
	if err := transfer.ValidatePaths(names); err != nil {
		return nil, 0, err
	}
	prepared := make([]preparedFetchFile, 0, len(files))
	var total uint64
	for i := range files {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		file := &files[i]
		remaining := min(transfer.MaxFileBytes, transfer.MaxTotalBytes-int(total))
		data, digest, err := transfer.Decode(file.Data, "base64", file.SHA256, remaining, true)
		if err != nil {
			return nil, 0, fmt.Errorf("worker file %q: %w", file.Path, err)
		}
		if len(data) != file.SizeBytes || (file.Encoding != "" && file.Encoding != "base64") {
			return nil, 0, fmt.Errorf("worker returned invalid file metadata for %q", file.Path)
		}
		total += uint64(len(data))
		file.Data, file.Encoding, file.SHA256 = "", "", digest
		prepared = append(prepared, preparedFetchFile{result: file, data: data})
	}
	return prepared, total, nil
}

func (hub *Hub) storeFetchedFiles(ctx context.Context, dest string, dryRun bool, files []preparedFetchFile) error {
	// Keep overlapping pulls from interleaving their destination checks and writes.
	select {
	case hub.fetchWrite <- struct{}{}:
		defer func() { <-hub.fetchWrite }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := openFetchDestination(dest, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if root != nil {
		defer root.Close()
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		file.result.Action = "would_write"
		if root == nil {
			continue
		}
		same, err := fetchedFileMatches(root, file.result)
		if err != nil {
			return fmt.Errorf("%q: %w", file.result.Path, err)
		}
		if same {
			file.result.Action = "unchanged"
		}
	}
	if dryRun {
		return nil
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if file.result.Action == "unchanged" {
			continue
		}
		if root == nil {
			root, err = openFetchDestination(dest, true)
			if err != nil {
				return err
			}
			defer root.Close()
		}
		mode := fs.FileMode(0o644)
		if file.result.Executable {
			mode = 0o755
		}
		if err := transfer.WriteFile(root, file.result.Path, bytes.NewReader(file.data), mode); err != nil {
			return fmt.Errorf("%q: %w", file.result.Path, err)
		}
		file.result.Action = "written"
	}
	return nil
}

func fetchedFileMatches(root *os.Root, file *protocol.FetchedFile) (bool, error) {
	info, err := transfer.LstatFile(root, file.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Size() != int64(file.SizeBytes) || (runtime.GOOS != "windows" && (info.Mode()&0o111 != 0) != file.Executable) {
		return false, nil
	}
	current, err := transfer.OpenFile(root, file.Path, info)
	if err != nil {
		return false, err
	}
	defer current.Close()
	hash := sha256.New()
	size, err := io.CopyN(hash, current, int64(file.SizeBytes)+1)
	if err != nil && err != io.EOF {
		return false, err
	}
	return size == int64(file.SizeBytes) && hex.EncodeToString(hash.Sum(nil)) == file.SHA256, nil
}
