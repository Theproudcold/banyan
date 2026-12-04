package logclean

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const benchmarkPlainLog = "compile package internal/worker\nlink cmd/banyan\nrun integration tests for internal/worker\nPASS internal/worker\n"

func BenchmarkCleanReaderPlain(b *testing.B) {
	benchmarkCleanReader(b, 4<<20, benchmarkPlainLog)
}

func BenchmarkCleanReaderANSI(b *testing.B) {
	benchmarkCleanReader(b, 2<<20, "\x1b[32mcompile package internal/worker\x1b[0m\ncompile packages 25%\rcompile packages 100%\n\x1b[33mlink cmd/banyan\x1b[0m\n")
}

func benchmarkCleanReader(b *testing.B, size int, entry string) {
	input := benchmarkLog(size, entry)
	b.SetBytes(int64(len(input)))
	for b.Loop() {
		if _, err := CleanReader("go test ./...", strings.NewReader(input), DefaultMaxOutputBytes); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamCleanerChunked(b *testing.B) {
	input := []byte(benchmarkLog(4<<20, benchmarkPlainLog))
	b.SetBytes(int64(len(input)))
	for b.Loop() {
		cleaner := NewStreamCleaner("go test ./...", DefaultMaxOutputBytes)
		for chunk := range slices.Chunk(input, 4<<10) {
			_, _ = cleaner.Write(chunk)
		}
		cleaner.Finish()
	}
}

func BenchmarkWriteAndCleanComparison(b *testing.B) {
	const command = "go test ./..."
	input := []byte(benchmarkLog(4<<20, benchmarkPlainLog))
	for _, mode := range []struct {
		name   string
		stream bool
	}{
		{name: "StreamWhileWriting", stream: true},
		{name: "ReadBackAfterWriting"},
	} {
		b.Run(mode.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "build.log")
			b.SetBytes(int64(len(input)))
			for b.Loop() {
				file, err := os.Create(path)
				if err != nil {
					b.Fatal(err)
				}
				var cleaner *StreamCleaner
				if mode.stream {
					cleaner = NewStreamCleaner(command, DefaultMaxOutputBytes)
				}
				for chunk := range slices.Chunk(input, 4<<10) {
					n, err := file.Write(chunk)
					if err != nil {
						file.Close()
						b.Fatal(err)
					}
					if cleaner != nil {
						_, _ = cleaner.Write(chunk[:n])
					}
				}
				if err := file.Close(); err != nil {
					b.Fatal(err)
				}
				if cleaner != nil {
					cleaner.Finish()
					continue
				}
				file, err = os.Open(path)
				if err != nil {
					b.Fatal(err)
				}
				_, err = CleanReader(command, file, DefaultMaxOutputBytes)
				closeErr := file.Close()
				if err != nil || closeErr != nil {
					b.Fatalf("clean log: %v, close log: %v", err, closeErr)
				}
			}
		})
	}
}

func benchmarkLog(size int, entry string) string {
	return strings.Repeat(entry, (size+len(entry)-1)/len(entry))[:size]
}

func BenchmarkReadSliceMid(b *testing.B) {
	store := benchmarkArtifactStore(b)
	for b.Loop() {
		if _, err := store.ReadSlice("build", 5000, 80, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadTail(b *testing.B) {
	store := benchmarkArtifactStore(b)
	for b.Loop() {
		if _, err := store.ReadTailContext(b.Context(), "build", 80, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkArtifactStore(b *testing.B) *ArtifactStore {
	b.Helper()
	store, err := NewArtifactStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	data := strings.Repeat("compile package internal/worker: build completed\n", 50000)
	if err := store.SaveText("build", []byte(data)); err != nil {
		b.Fatal(err)
	}
	return store
}
