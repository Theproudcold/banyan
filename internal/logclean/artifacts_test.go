package logclean

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestArtifactSearchContinuationUsesSourceLine(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file, err := store.CreateText("search-log")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("quiet\n错误 A\nquiet\nquiet\n错误 B\nquiet\n错误 C\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	first, err := store.ReadSlice("search-log", 1, 2, "^错误")
	if err != nil || first.StartOffset != 2 || first.NextOffset != 7 || first.TotalLines != 7 || !first.Truncated || first.LinesClipped ||
		len(first.Lines) != 2 || first.Lines[1] != "错误 B" {
		t.Fatalf("first search page = %+v, %v", first, err)
	}
	next, err := store.ReadSlice("search-log", first.NextOffset, 2, "^错误")
	if err != nil || next.StartOffset != 7 || next.NextOffset != 0 || next.Truncated || len(next.Lines) != 1 || next.Lines[0] != "错误 C" {
		t.Fatalf("second search page = %+v, %v", next, err)
	}
}

func TestReadSliceCountsLineBoundaries(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fullBuffer := strings.Repeat("x", 64<<10)
	for _, tc := range []struct {
		name, text         string
		offset             int
		lines              []string
		start, next, total int
	}{
		{name: "empty", offset: 1},
		{name: "empty with offset", offset: 2},
		{name: "CRLF and unterminated last line", text: "first\r\nsecond\r\nlast", offset: 1, lines: []string{"first"}, start: 1, next: 2, total: 3},
		{name: "CRLF and trailing blank line", text: "first\r\nsecond\r\n\r\n", offset: 1, lines: []string{"first"}, start: 1, next: 2, total: 3},
		{name: "select trailing blank line", text: "first\nsecond\n\n", offset: 3, lines: []string{""}, start: 3, total: 3},
		{name: "unterminated CR is content", text: "first\r\nlast\r", offset: 2, lines: []string{"last\r"}, start: 2, total: 2},
		{name: "skip an exact full buffer at EOF", text: fullBuffer, offset: 2, total: 1},
		{name: "skip a line across buffers", text: fullBuffer + "\r\nlast", offset: 2, lines: []string{"last"}, start: 2, total: 2},
		{name: "count exact full buffer at EOF", text: "first\nsecond\n" + fullBuffer, offset: 1, lines: []string{"first"}, start: 1, next: 2, total: 3},
		{name: "count CRLF split across buffers", text: "first\nsecond\n" + fullBuffer[:len(fullBuffer)-1] + "\r\n\nlast", offset: 1, lines: []string{"first"}, start: 1, next: 2, total: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.ReplaceAll(tc.name, " ", "-")
			if err := store.SaveText(id, []byte(tc.text)); err != nil {
				t.Fatal(err)
			}
			got, err := store.ReadSlice(id, tc.offset, 1, "")
			if err != nil || got.ArtifactID != id || !slices.Equal(got.Lines, tc.lines) || got.StartOffset != tc.start ||
				got.NextOffset != tc.next || got.TotalLines != tc.total || got.Truncated != (tc.next != 0) || got.LinesClipped {
				t.Fatalf("slice = %+v, %v", got, err)
			}
		})
	}
}

func TestReadSliceLargePagination(t *testing.T) {
	const totalLines = 50000
	const id = "large-pages"
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for i := 1; i <= totalLines; i++ {
		if i == 2500 || i == 25000 || i == 40000 || i == totalLines {
			fmt.Fprintf(&log, "hit %d", i)
		} else {
			log.WriteString("compile package")
		}
		if i < totalLines {
			log.WriteString("\r\n")
		}
	}
	if err := store.SaveText(id, []byte(log.String())); err != nil {
		t.Fatal(err)
	}
	type artifactPage struct {
		lines       []string
		first, next int
	}
	for _, tc := range []struct {
		name, grep string
		start      int
		pages      []artifactPage
	}{
		{
			name: "plain", start: totalLines - 2,
			pages: []artifactPage{
				{[]string{"compile package", "compile package"}, totalLines - 2, totalLines},
				{[]string{"hit 50000"}, totalLines, 0},
			},
		},
		{
			name: "grep", start: 1000, grep: `^hit \d+$`,
			pages: []artifactPage{
				{[]string{"hit 2500", "hit 25000"}, 2500, 40000},
				{[]string{"hit 40000", "hit 50000"}, 40000, 0},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := tc.start
			for _, page := range tc.pages {
				got, err := store.ReadSlice(id, offset, 2, tc.grep)
				if err != nil || !slices.Equal(got.Lines, page.lines) || got.StartOffset != page.first || got.NextOffset != page.next ||
					got.TotalLines != totalLines || got.Truncated != (page.next != 0) || got.LinesClipped {
					t.Fatalf("page at offset %d = %+v, %v", offset, got, err)
				}
				offset = got.NextOffset
			}
		})
	}
}

func TestReadTailContext(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", maxSliceLineBytes+20)
	for _, tc := range []struct {
		name, text, grep   string
		limit              int
		want               []string
		first, total       int
		truncated, clipped bool
	}{
		{name: "normal", text: "one\r\ntwo\r\nthree\r\nfour", limit: 2, want: []string{"three", "four"}, first: 3, total: 4, truncated: true},
		{name: "grep", text: "hit 1\nquiet\nhit 2\nquiet\nquiet\nhit 3\nquiet\n", grep: "^hit", limit: 2, want: []string{"hit 2", "hit 3"}, first: 3, total: 7, truncated: true},
		{name: "no match", text: "one\ntwo\n", grep: "^no", total: 2},
		{name: "clipped", text: long + "\nlast\n", limit: 2, want: []string{long[:maxSliceLineBytes], "last"}, first: 1, total: 2, truncated: true, clipped: true},
		{name: "clipped and evicted", text: long + "\nlast\n", limit: 1, want: []string{"last"}, first: 2, total: 2, truncated: true, clipped: true},
		{name: "grep beyond preview", text: long + "hit\nquiet\n", grep: "hit$", limit: 1, want: []string{long[:maxSliceLineBytes]}, first: 1, total: 2, truncated: true, clipped: true},
		{name: "short", text: "first\n\nlast\n", want: []string{"first", "", "last"}, first: 1, total: 3},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.SaveText("tail", []byte(tc.text)); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(filepath.Join(store.dir, "tail.log"))
			got, err := store.ReadTailContext(t.Context(), "tail", tc.limit, tc.grep)
			if err != nil || !slices.Equal(got.Lines, tc.want) || got.StartOffset != tc.first ||
				got.TotalLines != tc.total || got.Truncated != tc.truncated || got.LinesClipped != tc.clipped || got.NextOffset != 0 {
				t.Fatalf("tail = %d lines, start %d, total %d, next %d, truncated %t, clipped %t (%v)", len(got.Lines),
					got.StartOffset, got.TotalLines, got.NextOffset, got.Truncated, got.LinesClipped, err)
			}
		})
	}
	if err := store.SaveText("many", []byte(strings.Repeat("line\n", 300))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, want int }{{0, 80}, {300, MaxSliceLines}} {
		got, err := store.ReadTailContext(t.Context(), "many", tc.limit, "")
		if err != nil || len(got.Lines) != tc.want || got.StartOffset != 301-tc.want || !got.Truncated {
			t.Fatalf("tail limit %d = %d lines starting at %d (%v)", tc.limit, len(got.Lines), got.StartOffset, err)
		}
	}
}

func TestArtifactStorePrune(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name string
		age  time.Duration
		size int
	}{
		{"active.log", 72 * time.Hour, 2},
		{"active-diff.log", 72 * time.Hour, 2},
		{"pending-image-1.png", 72 * time.Hour, 2},
		{"activeElse.log", 72 * time.Hour, 3},
		{"expired.bin", 72 * time.Hour, 7},
		{"at-cutoff.jpg", 48 * time.Hour, 1},
		{"a.webp", 24 * time.Hour, 5},
		{"b.gif", 24 * time.Hour, 5},
		{"newest.tiff", time.Hour, 8},
		{"keep.json", 72 * time.Hour, 100},
		{"unknown.file.log", 72 * time.Hour, 100},
	} {
		path := filepath.Join(store.dir, tc.name)
		if err := os.WriteFile(path, make([]byte, tc.size), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-tc.age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(store.dir, "directory.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(store.dir, "link.log")
	linked := os.Symlink(filepath.Join(store.dir, "keep.json"), link) == nil
	protected := map[string]struct{}{"active": {}, "pending": {}}
	if removed, freed, err := store.Prune(now, 48*time.Hour, 0, protected); err != nil || removed != 2 || freed != 10 {
		t.Fatalf("TTL prune = %d files, %d bytes, %v", removed, freed, err)
	}
	// Protected files count toward the 19-byte quota.
	if removed, freed, err := store.Prune(now, 0, 19, protected); err != nil || removed != 2 || freed != 6 {
		t.Fatalf("quota prune = %d files, %d bytes, %v", removed, freed, err)
	}
	for _, name := range []string{"activeElse.log", "expired.bin", "at-cutoff.jpg", "a.webp"} {
		if _, err := os.Lstat(filepath.Join(store.dir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s should be pruned, got %v", name, err)
		}
	}
	for _, name := range []string{"active.log", "active-diff.log", "pending-image-1.png", "b.gif", "newest.tiff", "keep.json", "unknown.file.log", "directory.log"} {
		if _, err := os.Lstat(filepath.Join(store.dir, name)); err != nil {
			t.Errorf("missing retained entry %s: %v", name, err)
		}
	}
	if linked {
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was changed: %v, %v", info, err)
		}
	}
	if removed, freed, err := store.Prune(now, 0, 1, protected); err != nil || removed != 2 || freed != 13 {
		t.Fatalf("quota below protected size = %d files, %d bytes, %v", removed, freed, err)
	}
	if _, err := os.Lstat(filepath.Join(store.dir, "pending-image-1.png")); err != nil {
		t.Fatalf("pending image was removed despite protection: %v", err)
	}
}

func TestReadImage(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte{0, 1, 0xff, 0x20}
	for _, tc := range []struct{ ext, input, want string }{
		{".png", "IMAGE/PNG; param=value", "image/png"},
		{".jpg", "image/jpeg", "image/jpeg"},
		{".webp", "image/webp", "image/webp"},
		{".gif", "image/gif", "image/gif"},
		{".bmp", "image/bmp", "image/bmp"},
		{".tiff", "image/tiff", "image/tiff"},
		{".bin", "image/unknown", "application/octet-stream"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			id := "capture-" + tc.ext[1:]
			if _, err := store.SpillImage(data, tc.input, id); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(store.dir, id+tc.ext)); err != nil {
				t.Fatal(err)
			}
			got, mimeType, err := store.ReadImage(t.Context(), id)
			if err != nil || !bytes.Equal(got, data) || mimeType != tc.want {
				t.Fatalf("ReadImage = %v, %q, %v", got, mimeType, err)
			}
		})
	}
	if _, _, err := store.ReadImage(t.Context(), "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing image: %v", err)
	}
	if err := store.SaveText("text-only", data); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReadImage(t.Context(), "text-only"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("text artifact read as an image: %v", err)
	}
	if got, mimeType, err := store.ReadRaw(t.Context(), "text-only"); err != nil || !bytes.Equal(got, data) || mimeType != TextArtifactMIME {
		t.Fatalf("raw text artifact = %v, %q, %v", got, mimeType, err)
	}
	for _, id := range []string{"", "../capture", `..\capture`, "/capture", "capture.png", "a:b", strings.Repeat("a", 129)} {
		if _, _, err := store.ReadImage(t.Context(), id); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("unsafe ID %q returned %v", id, err)
		}
	}
	if err := os.Mkdir(filepath.Join(store.dir, "directory.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReadImage(t.Context(), "directory"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory artifact: %v", err)
	}
	t.Run("symlink", func(t *testing.T) {
		if err := os.Symlink("capture-png.png", filepath.Join(store.dir, "link.png")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if _, _, err := store.ReadImage(t.Context(), "link"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("symlink artifact: %v", err)
		}
	})
	file := filepath.Join(store.dir, "large.png")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, MaxRawArtifactBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReadImage(t.Context(), "large"); err == nil || !strings.Contains(err.Error(), "raw limit") {
		t.Fatalf("oversized artifact: %v", err)
	}
	if err := os.Truncate(file, MaxRawArtifactBytes); err != nil {
		t.Fatal(err)
	}
	if raw, _, err := store.ReadImage(t.Context(), "large"); err != nil || len(raw) != MaxRawArtifactBytes {
		t.Fatalf("artifact at size limit: %d bytes, %v", len(raw), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := store.ReadImage(ctx, "capture-png"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled image read: %v", err)
	}
}

type repeatingLineReader struct {
	remaining int64
}

func (r *repeatingLineReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), r.remaining))
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			p[i] = 'a'
		} else {
			p[i] = '\n'
		}
	}
	r.remaining -= int64(n)
	return n, nil
}

func TestArtifactPruneSkipsFutureModTimeAndLineCountCaps(t *testing.T) {
	store, err := NewArtifactStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	futurePath := filepath.Join(store.dir, "future.log")
	if err := os.WriteFile(futurePath, make([]byte, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	future := now.Add(time.Hour)
	if err := os.Chtimes(futurePath, future, future); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := store.Prune(now, time.Second, 10, nil); err != nil || removed != 0 {
		t.Fatalf("future-mtime artifact pruned: removed=%d err=%v", removed, err)
	}
	if _, err := os.Lstat(futurePath); err != nil {
		t.Fatalf("future-mtime file missing: %v", err)
	}

	res, err := ReadTextReader(t.Context(), &repeatingLineReader{remaining: maxCountScanBytes + (1 << 20)}, 1, 5, 10, "", false)
	if err != nil {
		t.Fatalf("ReadTextReader error: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected Truncated=true when exceeding %d scan bytes, got %+v", maxCountScanBytes, res)
	}
	if res.TotalLines >= int((maxCountScanBytes+(1<<20))/2) {
		t.Fatalf("line counter scanned past cap: TotalLines=%d", res.TotalLines)
	}
}
