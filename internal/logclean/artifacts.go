package logclean

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"banyan/internal/protocol"
)

const (
	DefaultMaxImageBytes = 153600
	MaxSliceLines        = 200
	defaultSliceLines    = 80
	maxSliceLineBytes    = 8 << 10
	maxGrepLineBytes     = 1 << 20
)

type ArtifactStore struct {
	dir string
}

var artifactID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func ValidArtifactID(id string) bool {
	return artifactID.MatchString(id) && filepath.IsLocal(id+".log")
}

func NewArtifactStore(dataDir string) (*ArtifactStore, error) {
	dir, err := filepath.Abs(filepath.Join(dataDir, "artifacts"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &ArtifactStore{dir: dir}, nil
}

func (store *ArtifactStore) CreateText(id string) (*os.File, error) {
	return store.open(id, ".log", os.O_WRONLY|os.O_CREATE|os.O_EXCL)
}

func (store *ArtifactStore) OpenText(id string) (*os.File, error) {
	return store.open(id, ".log", os.O_RDONLY)
}

func (store *ArtifactStore) open(id, ext string, flags int) (*os.File, error) {
	if !ValidArtifactID(id) {
		return nil, errors.New("invalid artifact ID")
	}
	root, err := os.OpenRoot(store.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if flags == os.O_RDONLY {
		info, err := root.Lstat(id + ext)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("artifact is not a regular file")
		}
	}
	return root.OpenFile(id+ext, flags, 0o600)
}

func (store *ArtifactStore) SaveText(id string, data []byte) error {
	return store.save(id, ".log", data)
}

func (store *ArtifactStore) save(id, ext string, data []byte) error {
	file, err := store.open(id, ext, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

func (store *ArtifactStore) ReadSlice(id string, offsetLine, limitLines int, grepPattern string) (protocol.ReadArtifactResponse, error) {
	return store.ReadSliceContext(context.Background(), id, offsetLine, limitLines, grepPattern)
}

func (store *ArtifactStore) ReadSliceContext(ctx context.Context, id string, offsetLine, limitLines int, grepPattern string) (protocol.ReadArtifactResponse, error) {
	result := protocol.ReadArtifactResponse{ArtifactID: id, Lines: []string{}}
	if limitLines <= 0 {
		limitLines = defaultSliceLines
	}
	limitLines = min(limitLines, MaxSliceLines)
	offsetLine = max(offsetLine, 1)
	file, err := store.OpenText(id)
	if err != nil {
		return result, err
	}
	defer file.Close()
	pattern, _ := regexp.Compile(grepPattern)
	lineLimit := maxSliceLineBytes
	if grepPattern != "" {
		lineLimit = maxGrepLineBytes
	}
	reader := bufio.NewReader(file)
	line := make([]byte, 0, maxSliceLineBytes)
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		part, prefix, err := reader.ReadLine()
		if err == io.EOF {
			return result, nil
		}
		if err != nil {
			return result, err
		}
		line = append(line[:0], part...)
		dropped := false
		for prefix {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			part, prefix, err = reader.ReadLine()
			if err != nil && err != io.EOF {
				return result, err
			}
			count := min(lineLimit-len(line), len(part))
			line = append(line, part[:count]...)
			dropped = dropped || count < len(part)
		}
		result.TotalLines++
		if result.TotalLines < offsetLine {
			continue
		}
		if grepPattern != "" {
			result.Truncated = result.Truncated || dropped
			if pattern != nil && !pattern.Match(line) || pattern == nil && !strings.Contains(string(line), grepPattern) {
				continue
			}
		}
		if len(result.Lines) >= limitLines {
			result.Truncated = true
			continue
		}
		lineText := strings.ToValidUTF8(string(line), "�")
		result.Truncated = result.Truncated || dropped || len(lineText) > maxSliceLineBytes
		result.Lines = append(result.Lines, Limit(lineText, maxSliceLineBytes))
	}
}

type ImageResult struct {
	Data       []byte `json:"data,omitempty"`
	MIMEType   string `json:"mime_type"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Notice     string `json:"notice,omitempty"`
}

func (store *ArtifactStore) GuardImage(data []byte, mimeType, id string, maxBytes int) (ImageResult, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxImageBytes
	}
	if len(data) <= maxBytes {
		return ImageResult{MIMEType: mimeType, Data: data}, nil
	}
	return store.saveImage(data, mimeType, id, fmt.Sprintf("Image exceeded the %d-byte inline budget", maxBytes))
}

// SpillImage saves an image when a response has used its aggregate inline quota.
func (store *ArtifactStore) SpillImage(data []byte, mimeType, id string) (ImageResult, error) {
	return store.saveImage(data, mimeType, id, "Inline image quota reached")
}

func (store *ArtifactStore) saveImage(data []byte, mimeType, id, reason string) (ImageResult, error) {
	result := ImageResult{MIMEType: mimeType}
	mediaType, _, _ := strings.Cut(mimeType, ";")
	ext := map[string]string{
		"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp",
		"image/gif": ".gif", "image/bmp": ".bmp", "image/tiff": ".tiff",
	}[strings.ToLower(strings.TrimSpace(mediaType))]
	if ext == "" {
		ext = ".bin"
	}
	if err := store.save(id, ext, data); err != nil {
		return result, err
	}
	result.ArtifactID = id
	result.Notice = fmt.Sprintf("%s. Image saved as artifact %s%s (%d bytes)", reason, id, ext, len(data))
	return result, nil
}
