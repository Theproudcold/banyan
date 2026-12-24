package logclean

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"banyan/internal/protocol"
)

const (
	DefaultMaxImageBytes = 153600
	MaxRawArtifactBytes  = 16 << 20
	MaxSliceLines        = 200
	defaultSliceLines    = 80
	maxSliceLineBytes    = 8 << 10
	maxGrepLineBytes     = 1 << 20
)

type ArtifactStore struct {
	dir string
}

var artifactID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

const binaryArtifactMIME = "application/octet-stream"
const TextArtifactMIME = "text/plain"

type imageFormat struct{ ext, mimeType string }

var imageFormats = [...]imageFormat{
	{".png", "image/png"},
	{".jpg", "image/jpeg"},
	{".webp", "image/webp"},
	{".gif", "image/gif"},
	{".bmp", "image/bmp"},
	{".tiff", "image/tiff"},
	{".bin", binaryArtifactMIME},
}

// RawArtifactMIME returns the safe Content-Type for a raw artifact response.
func RawArtifactMIME(mimeType string) string {
	if mimeType == TextArtifactMIME {
		return mimeType
	}
	for _, format := range imageFormats {
		if format.mimeType == mimeType {
			return mimeType
		}
	}
	return binaryArtifactMIME
}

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

func (store *ArtifactStore) Prune(now time.Time, maxAge time.Duration, maxBytes int64, protectedJobIDs map[string]struct{}) (removed int, freedBytes int64, err error) {
	root, err := os.OpenRoot(store.dir)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	entries, err := os.ReadDir(store.dir)
	if err != nil {
		return 0, 0, err
	}

	var totalBytes int64
	var remaining []fs.FileInfo
	remove := func(info fs.FileInfo) error {
		err := root.Remove(info.Name())
		if err == nil {
			removed++
			freedBytes += info.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		totalBytes -= info.Size()
		return nil
	}

	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		if !entry.Type().IsRegular() || !ValidArtifactID(base) ||
			(ext != ".log" && !slices.ContainsFunc(imageFormats[:], func(format imageFormat) bool {
				return format.ext == ext
			})) {
			continue
		}
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, freedBytes, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		totalBytes += info.Size()
		if protectedArtifact(base, protectedJobIDs) || info.ModTime().After(now) {
			continue
		}
		if maxAge > 0 && now.Sub(info.ModTime()) > maxAge {
			if err := remove(info); err != nil {
				return removed, freedBytes, err
			}
			continue
		}
		remaining = append(remaining, info)
	}
	if maxBytes <= 0 || totalBytes <= maxBytes {
		return removed, freedBytes, nil
	}
	slices.SortFunc(remaining, func(a, b fs.FileInfo) int {
		if order := a.ModTime().Compare(b.ModTime()); order != 0 {
			return order
		}
		return strings.Compare(a.Name(), b.Name())
	})
	for _, info := range remaining {
		if totalBytes <= maxBytes {
			break
		}
		if err := remove(info); err != nil {
			return removed, freedBytes, err
		}
	}
	return removed, freedBytes, nil
}

func protectedArtifact(base string, jobIDs map[string]struct{}) bool {
	for {
		if _, ok := jobIDs[base]; ok {
			return true
		}
		i := strings.LastIndexByte(base, '-')
		if i < 0 {
			return false
		}
		base = base[:i]
	}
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
	return store.readText(ctx, id, offsetLine, limitLines, grepPattern, false)
}

func (store *ArtifactStore) ReadTailContext(ctx context.Context, id string, limitLines int, grepPattern string) (protocol.ReadArtifactResponse, error) {
	return store.readText(ctx, id, 1, limitLines, grepPattern, true)
}

func (store *ArtifactStore) readText(ctx context.Context, id string, offsetLine, limitLines int, grepPattern string, tail bool) (protocol.ReadArtifactResponse, error) {
	file, err := store.OpenText(id)
	if err != nil {
		return protocol.ReadArtifactResponse{ArtifactID: id, Lines: []string{}}, err
	}
	defer file.Close()
	result, err := ReadTextReader(ctx, file, offsetLine, limitLines, MaxSliceLines, grepPattern, tail)
	result.ArtifactID = id
	return result, err
}

// ReadTextReader consumes a text stream and returns a slice with 1-based line offsets.
func ReadTextReader(ctx context.Context, r io.Reader, offsetLine, limitLines, maxLines int, grepPattern string, tail bool) (protocol.ReadArtifactResponse, error) {
	result := protocol.ReadArtifactResponse{Lines: []string{}}
	offsetLine = max(offsetLine, 1)
	if tail {
		offsetLine = 1
	}
	if limitLines <= 0 {
		limitLines = defaultSliceLines
	}
	limitLines = min(limitLines, max(1, maxLines))
	pattern, _ := regexp.Compile(grepPattern)
	lineLimit := maxSliceLineBytes
	if grepPattern != "" {
		lineLimit = maxGrepLineBytes
	}
	reader := bufio.NewReaderSize(r, 64<<10)
	var lineBuffer []byte
	var tailOffsets []int
	if tail {
		tailOffsets = make([]int, limitLines)
	}
	tailStart := 0
	var skippingLine bool
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if result.TotalLines+1 < offsetLine {
			part, err := reader.ReadSlice('\n')
			switch err {
			case nil:
				result.TotalLines++
				skippingLine = false
			case bufio.ErrBufferFull:
				skippingLine = true
			case io.EOF:
				if skippingLine || len(part) > 0 {
					result.TotalLines++
				}
				return result, nil
			default:
				return result, err
			}
			continue
		}
		if !tail && result.NextOffset != 0 {
			remaining, capped, err := countArtifactLines(ctx, reader)
			result.TotalLines += remaining
			if capped {
				result.Truncated = true
			}
			return result, err
		}
		part, prefix, err := reader.ReadLine()
		if err == io.EOF {
			if tail && len(result.Lines) > 0 {
				result.StartOffset = tailOffsets[tailStart]
				slices.Reverse(result.Lines[:tailStart])
				slices.Reverse(result.Lines[tailStart:])
				slices.Reverse(result.Lines)
			}
			return result, nil
		}
		if err != nil {
			return result, err
		}
		line := part[:min(lineLimit, len(part))]
		dropped := len(line) < len(part)
		if prefix {
			lineBuffer = append(lineBuffer[:0], line...)
			for prefix {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				part, prefix, err = reader.ReadLine()
				if err != nil && err != io.EOF {
					return result, err
				}
				count := min(lineLimit-len(lineBuffer), len(part))
				lineBuffer = append(lineBuffer, part[:count]...)
				dropped = dropped || count < len(part)
			}
			line = lineBuffer
		}
		result.TotalLines++
		if grepPattern != "" {
			result.Truncated = result.Truncated || dropped
			result.LinesClipped = result.LinesClipped || (tail && dropped)
			if pattern != nil && !pattern.Match(line) || pattern == nil && !strings.Contains(string(line), grepPattern) {
				continue
			}
		}
		if !tail && len(result.Lines) >= limitLines {
			result.NextOffset = result.TotalLines
			result.Truncated = true
			continue
		}
		lineText := strings.ToValidUTF8(string(line), "�")
		result.LinesClipped = result.LinesClipped || dropped || len(lineText) > maxSliceLineBytes
		result.Truncated = result.Truncated || result.LinesClipped
		if len(lineText) > maxSliceLineBytes {
			// The clipped prefix must not retain a large grep buffer.
			lineText = strings.Clone(Limit(lineText, maxSliceLineBytes))
		}
		if tail && len(result.Lines) == limitLines {
			result.Lines[tailStart] = lineText
			tailOffsets[tailStart] = result.TotalLines
			tailStart = (tailStart + 1) % limitLines
			result.Truncated = true
			continue
		}
		if tail {
			tailOffsets[len(result.Lines)] = result.TotalLines
		} else if len(result.Lines) == 0 {
			result.StartOffset = result.TotalLines
		}
		result.Lines = append(result.Lines, lineText)
	}
}

const maxCountScanBytes = 64 << 20

func countArtifactLines(ctx context.Context, reader *bufio.Reader) (int, bool, error) {
	var count int
	var scanned int64
	var unterminated bool
	for {
		if err := ctx.Err(); err != nil {
			return count, false, err
		}
		if scanned >= maxCountScanBytes {
			return count, true, nil
		}
		chunk, err := reader.Peek(reader.Size())
		if len(chunk) > 0 {
			limit := int(min(int64(len(chunk)), maxCountScanBytes-scanned))
			part := chunk[:limit]
			count += bytes.Count(part, []byte{'\n'})
			unterminated = part[len(part)-1] != '\n'
			scanned += int64(limit)
			if limit < len(chunk) {
				if unterminated {
					count++
				}
				return count, true, nil
			}
		}
		if err == io.EOF {
			if unterminated {
				count++
			}
			return count, false, ctx.Err()
		}
		if err != nil {
			return count, false, err
		}
		_, _ = reader.Discard(len(chunk))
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
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	ext := ".bin"
	for _, format := range imageFormats {
		if format.mimeType == mediaType {
			ext = format.ext
			break
		}
	}
	if err := store.save(id, ext, data); err != nil {
		return result, err
	}
	result.ArtifactID = id
	result.Notice = fmt.Sprintf("%s. Image saved as artifact %s%s (%d bytes)", reason, id, ext, len(data))
	return result, nil
}

func (store *ArtifactStore) ReadImage(ctx context.Context, id string) ([]byte, string, error) {
	return store.readRaw(ctx, id, imageFormats[:])
}

func (store *ArtifactStore) ReadRaw(ctx context.Context, id string) ([]byte, string, error) {
	formats := append(imageFormats[:], imageFormat{".log", TextArtifactMIME})
	return store.readRaw(ctx, id, formats)
}

func (store *ArtifactStore) readRaw(ctx context.Context, id string, formats []imageFormat) ([]byte, string, error) {
	if !ValidArtifactID(id) {
		return nil, "", errors.New("invalid artifact ID")
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(store.dir)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	for _, format := range formats {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		name := id + format.ext
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if err := checkRawArtifact(info); err != nil {
			return nil, "", err
		}
		data, err := readRawArtifact(ctx, root, name, info)
		if err != nil {
			return nil, "", err
		}
		return data, format.mimeType, nil
	}
	return nil, "", fs.ErrNotExist
}

func checkRawArtifact(info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return errors.New("artifact is not a regular file")
	}
	if info.Size() > MaxRawArtifactBytes {
		return fmt.Errorf("artifact exceeds the %d-byte raw limit", MaxRawArtifactBytes)
	}
	return nil
}

func readRawArtifact(ctx context.Context, root *os.Root, name string, expected fs.FileInfo) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkRawArtifact(info); err != nil {
		return nil, err
	}
	if !os.SameFile(expected, info) {
		return nil, errors.New("artifact changed while opening")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxRawArtifactBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRawArtifactBytes {
		return nil, fmt.Errorf("artifact exceeds the %d-byte raw limit", MaxRawArtifactBytes)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}
