package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"banyan/internal/protocol"
	"banyan/internal/transfer"
)

func fetchFromWorker(t *testing.T, node *Worker, input protocol.FetchFilesRequest) protocol.FetchFilesResponse {
	t.Helper()
	envelope, err := protocol.NewEnvelope(protocol.FetchFiles, "fetch-test", node.info.NodeID, input)
	if err != nil {
		t.Fatal(err)
	}
	replies := make(chan rpcReply, 1)
	if err := node.receive(t.Context(), t.Context(), nil, envelope, replies); err != nil {
		t.Fatal(err)
	}
	select {
	case reply := <-replies:
		result, ok := reply.payload.(protocol.FetchFilesResponse)
		if !ok || reply.kind != protocol.FetchFilesResult || reply.id != envelope.RequestID {
			t.Fatalf("unexpected reply: %+v", reply)
		}
		return result
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
		return protocol.FetchFilesResponse{}
	}
}

func TestFetchList(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b.txt", "a.txt", "a/log.txt", "a/nested/deep.txt", ".git/config", "a/.env.worker", "a/.GiT/index"} {
		writeFixture(t, workspace, name, "content")
	}
	outside := t.TempDir()
	writeFixture(t, outside, "secret.txt", "secret")
	for _, tc := range []struct {
		depth, limit int
		glob         string
		names        []string
		truncated    bool
	}{
		{0, 0, "", []string{"a", "a.txt", "a/log.txt", "a/nested", "b.txt"}, false},
		{1, 0, "", []string{"a", "a.txt", "b.txt"}, false},
		{3, 0, "*.txt", []string{"a.txt", "a/log.txt", "a/nested/deep.txt", "b.txt"}, false},
		{3, 0, "a/*.txt", []string{"a/log.txt"}, false},
		{3, 2, "*.txt", []string{"a.txt", "a/log.txt"}, true},
		{1, 2, "*.txt", []string{"a.txt", "b.txt"}, false},
	} {
		result := fetchFromWorker(t, node, protocol.FetchFilesRequest{
			Mode: "list", SourceDir: ".", MaxDepth: tc.depth, Limit: tc.limit, Glob: tc.glob,
		})
		var names []string
		for _, entry := range result.Entries {
			names = append(names, entry.Path)
			if entry.ModTime.IsZero() || entry.Type == "file" && entry.SizeBytes != 7 || entry.Type == "dir" && entry.SizeBytes != 0 {
				t.Errorf("entry metadata: %+v", entry)
			}
		}
		if result.Error != "" || result.Mode != "list" || transfer.Key(result.SourceDir) != transfer.Key(resolved) ||
			!slices.Equal(names, tc.names) || result.Truncated != tc.truncated {
			t.Errorf("depth %d limit %d glob %q: %+v", tc.depth, tc.limit, tc.glob, result)
		}
	}
	for _, tc := range []struct {
		input protocol.FetchFilesRequest
		want  string
	}{
		{protocol.FetchFilesRequest{SourceDir: outside}, "allowed_transfer_roots"},
		{protocol.FetchFilesRequest{SourceDir: ".git"}, "invalid transfer path"},
		{protocol.FetchFilesRequest{SourceDir: ".", MaxDepth: 6}, "max_depth"},
		{protocol.FetchFilesRequest{SourceDir: ".", Limit: 1001}, "limit"},
		{protocol.FetchFilesRequest{SourceDir: ".", Glob: "["}, "glob"},
	} {
		tc.input.Mode = "list"
		if result := fetchFromWorker(t, node, tc.input); !strings.Contains(result.Error, tc.want) {
			t.Errorf("list %+v returned %+v", tc.input, result)
		}
	}
	t.Run("symlinks", func(t *testing.T) {
		if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		if err := os.Symlink(filepath.Join(workspace, "b.txt"), filepath.Join(workspace, "file-link")); err != nil {
			t.Fatal(err)
		}
		result := fetchFromWorker(t, node, protocol.FetchFilesRequest{Mode: "list", SourceDir: ".", Glob: "*link"})
		if result.Error != "" || len(result.Entries) != 0 {
			t.Fatalf("symlinks appeared in listing: %+v", result)
		}
		for _, input := range []protocol.FetchFilesRequest{
			{Mode: "list", SourceDir: "link"},
			{Mode: "read", SourceDir: ".", Path: "file-link"},
			{Mode: "pull", SourceDir: ".", Paths: []string{"link/secret.txt"}},
		} {
			if result := fetchFromWorker(t, node, input); result.Error == "" {
				t.Errorf("symlink was followed for %+v", input)
			}
		}
	})
}

func TestFetchRead(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	content := "start\r\nmatch 1\nother\nmatch 2\nmatch 3\n" + strings.Repeat("x", 10<<10)
	writeFixture(t, workspace, "text.log", content)
	if err := node.artifacts.SaveText("fixture", []byte(content)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		offset, limit int
		grep          string
		tail          bool
	}{
		{2, 2, "", false},
		{1, 2, "match [0-9]", false},
		{0, 2, "match", true},
		{0, 1, "", true},
		{10, 20, "", false},
	} {
		result := fetchFromWorker(t, node, protocol.FetchFilesRequest{
			Mode: "read", SourceDir: ".", Path: "text.log", Offset: tc.offset, Limit: tc.limit, Grep: tc.grep, Tail: tc.tail,
		})
		want, err := node.artifacts.ReadSliceContext(t.Context(), "fixture", tc.offset, tc.limit, tc.grep)
		if tc.tail {
			want, err = node.artifacts.ReadTailContext(t.Context(), "fixture", tc.limit, tc.grep)
		}
		if err != nil || result.Error != "" || result.Path != "text.log" ||
			!slices.Equal(result.Lines, want.Lines) || result.TotalLines != 6 || result.TotalLines != want.TotalLines ||
			result.StartOffset != want.StartOffset || result.NextOffset != want.NextOffset ||
			result.Truncated != want.Truncated || result.LinesClipped != want.LinesClipped ||
			result.SizeBytes != int64(len(content)) || result.SHA256 != transfer.Digest([]byte(content)) {
			t.Errorf("read %+v disagrees with artifact slicing: result %+v, want %+v (%v)", tc, result, want, err)
		}
	}
	writeFixture(t, workspace, "lines", strings.Repeat("line\n", 501))
	for _, tc := range []struct{ limit, want int }{{0, 200}, {600, 500}} {
		result := fetchFromWorker(t, node, protocol.FetchFilesRequest{Mode: "read", SourceDir: ".", Path: "lines", Limit: tc.limit})
		if result.Error != "" || len(result.Lines) != tc.want || result.NextOffset != tc.want+1 || !result.Truncated {
			t.Errorf("limit %d: %+v", tc.limit, result)
		}
	}
	png := "\x89PNG\r\n\x1a\n\x00\xff"
	for _, tc := range []struct{ name, content, mime, encoding string }{
		{"raw.txt", "café\r\n", "text/plain", "utf8"},
		{"raw.bin", "\x00\xff", "application/octet-stream", "base64"},
		{"capture.PNG", png, "image/png", "base64"},
		{"capture", png, "image/png", "base64"},
		{"vector.svg", "<svg/>", "text/plain", "utf8"},
	} {
		writeFixture(t, workspace, tc.name, tc.content)
		result := fetchFromWorker(t, node, protocol.FetchFilesRequest{Mode: "read", SourceDir: ".", Path: tc.name, Raw: true})
		want := tc.content
		if tc.encoding == "base64" {
			want = base64.StdEncoding.EncodeToString([]byte(want))
		}
		if result.Error != "" || result.MIMEType != tc.mime || result.Encoding != tc.encoding || result.Data != want ||
			result.SizeBytes != int64(len(tc.content)) || result.SHA256 != transfer.Digest([]byte(tc.content)) {
			t.Errorf("raw read %q: %+v", tc.name, result)
		}
	}
	missing := fetchFromWorker(t, node, protocol.FetchFilesRequest{Mode: "read", SourceDir: ".", Path: "missing/file", Raw: true})
	if !missing.NotFound || missing.Error == "" {
		t.Fatalf("missing read: %+v", missing)
	}
}

func TestFetchPullAndByteLimits(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	writeFixture(t, workspace, "sub/second", "\x00\xff")
	writeFixture(t, workspace, "first", "abc")
	if err := os.Chmod(filepath.Join(workspace, "first"), 0o755); err != nil {
		t.Fatal(err)
	}
	result := fetchFromWorker(t, node, protocol.FetchFilesRequest{Mode: "pull", SourceDir: ".", Paths: []string{"sub/second", "first"}})
	if result.Error != "" || result.TotalBytes != 5 || len(result.Files) != 2 {
		t.Fatalf("pull result: %+v", result)
	}
	for i, content := range []string{"\x00\xff", "abc"} {
		file := result.Files[i]
		if file.Path != []string{"sub/second", "first"}[i] ||
			file.SizeBytes != len(content) || file.SHA256 != transfer.Digest([]byte(content)) ||
			file.Encoding != "base64" || file.Data != base64.StdEncoding.EncodeToString([]byte(content)) ||
			runtime.GOOS != "windows" && file.Executable != (i == 1) {
			t.Errorf("file %d: %+v", i, file)
		}
	}
	writeFixture(t, workspace, "large", "")
	if err := os.Truncate(filepath.Join(workspace, "large"), transfer.MaxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, input := range []protocol.FetchFilesRequest{
		{Mode: "read", SourceDir: ".", Path: "large", Raw: true},
		{Mode: "pull", SourceDir: ".", Paths: []string{"large"}},
	} {
		if got := fetchFromWorker(t, node, input); got.NotFound || !strings.Contains(got.Error, "read limit") {
			t.Errorf("oversized %s: %+v", input.Mode, got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := node.fetchFiles(ctx, protocol.FetchFilesRequest{Mode: "pull", SourceDir: ".", Paths: []string{"first"}}, &protocol.FetchFilesResponse{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled fetch: %v", err)
	}
}

func TestFetchReadOmitsSHA256WhenIncomplete(t *testing.T) {
	node, workspace := newTransferWorker(t, nil)
	big := strings.Repeat("a\n", (64<<20)/2+512)
	writeFixture(t, workspace, "big.log", big)
	res := fetchFromWorker(t, node, protocol.FetchFilesRequest{
		Mode: "read", SourceDir: ".", Path: "big.log", Offset: 1, Limit: 5,
	})
	if res.Error != "" || !res.Truncated || res.SHA256 != "" {
		t.Fatalf("expected truncated read without SHA256, got truncated=%v sha256=%q err=%q", res.Truncated, res.SHA256, res.Error)
	}
}
