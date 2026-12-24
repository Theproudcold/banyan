package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/transfer"
	"banyan/internal/worker"
)

const fetchRoute = "/api/files/fetch"

func newFetchHub(t *testing.T) (*Hub, *httptest.Server, config.Config) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "fetch-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	return mesh, server, cfg
}

func TestFetchValidationBeforeRPC(t *testing.T) {
	_, server, cfg := newFetchHub(t)
	invalid := []protocol.FetchFilesRequest{
		{Mode: "other", SourceDir: "."},
		{Mode: "list"},
		{Mode: "list", SourceDir: ".", Path: "x"},
		{Mode: "list", SourceDir: ".", Raw: true},
		{Mode: "list", SourceDir: ".", DryRun: true},
		{Mode: "list", SourceDir: ".", MaxDepth: -1},
		{Mode: "list", SourceDir: ".", Limit: 1001},
		{Mode: "list", SourceDir: ".", Glob: "["},
		{Mode: "read", SourceDir: "."},
		{Mode: "read", SourceDir: ".", Path: "x", MaxDepth: 2},
		{Mode: "read", SourceDir: ".", Path: "x", DestDir: "dest"},
		{Mode: "read", SourceDir: ".", Path: "x", Tail: true, Offset: 1},
		{Mode: "read", SourceDir: ".", Path: "x", Raw: true, Limit: 1},
		{Mode: "read", SourceDir: ".", Path: "x", Grep: strings.Repeat("x", 4097)},
		{Mode: "read", SourceDir: ".", Path: "../x"},
		{Mode: "pull", SourceDir: ".", DestDir: "dest"},
		{Mode: "pull", SourceDir: ".", Paths: []string{"x"}},
		{Mode: "pull", SourceDir: ".", Paths: []string{"x"}, DestDir: "dest", Limit: 2},
		{Mode: "pull", SourceDir: ".", Paths: []string{"x", "x/y"}, DestDir: "dest"},
		{Mode: "pull", SourceDir: ".", Paths: []string{"x", "x"}, DestDir: "dest"},
		{Mode: "pull", SourceDir: ".", Paths: []string{".git/config"}, DestDir: "dest"},
		{Mode: "pull", SourceDir: ".", Paths: []string{"x"}, DestDir: filepath.Join(t.TempDir(), ".git", "child")},
	}
	for _, req := range invalid {
		apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusBadRequest, nil)
	}
	parent := fetchDestinationParent(t)
	blocker := filepath.Join(parent, "regular")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := protocol.FetchFilesRequest{Mode: "pull", SourceDir: ".", Paths: []string{"x"}, DryRun: true}
	for _, dest := range []string{blocker, filepath.Join(blocker, "missing")} {
		req.DestDir = dest
		apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusBadRequest, nil)
	}
	t.Run("symlink destination ancestor", func(t *testing.T) {
		link := filepath.Join(parent, "link")
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		req.DestDir = filepath.Join(link, "missing")
		apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusBadRequest, nil)
	})
}

func TestFetchWithWorker(t *testing.T) {
	mesh, server, cfg := newFetchHub(t)
	cfg.HubURL, cfg.NodeID = server.URL, "fetch-worker"
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	node, err := worker.New(cfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	waitUntil(t, "fetch worker registers", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	source := filepath.Join(cfg.WorkspaceRoot, "source")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	const contents = "abc\ndef\n"
	if err := os.WriteFile(filepath.Join(source, "nested", "note.txt"), []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	selector := protocol.ScheduleSelector{TargetNode: cfg.NodeID, OS: runtime.GOOS}
	req := protocol.FetchFilesRequest{Mode: "list", SourceDir: "source", Glob: "*.txt", Selector: selector}
	var result protocol.FetchFilesResponse
	apiRequest(t, server, "", http.MethodPost, fetchRoute, req, http.StatusUnauthorized, nil)
	apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusOK, &result)
	if result.NodeID != cfg.NodeID || len(result.Entries) != 1 || result.Entries[0].Path != "nested/note.txt" {
		t.Fatalf("list result: %+v", result)
	}
	req = protocol.FetchFilesRequest{Mode: "read", SourceDir: "source", Path: "missing", Selector: selector}
	apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusNotFound, nil)
	req.Path, req.Raw = "empty", true
	if err := os.Truncate(filepath.Join(source, "empty"), transfer.MaxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusBadRequest, nil)
	if err := os.Truncate(filepath.Join(source, "empty"), 0); err != nil {
		t.Fatal(err)
	}

	parent, leaf := fetchDestinationParent(t), filepath.Join("missing", "dest")
	dest := filepath.Join(parent, leaf)
	req = protocol.FetchFilesRequest{Mode: "pull", SourceDir: "source", Selector: selector,
		Paths: []string{"nested/note.txt", "empty"}, DestDir: dest, DryRun: true}
	pull := func(want ...string) {
		t.Helper()
		var got protocol.FetchFilesResponse
		apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusOK, &got)
		if got.NodeID != cfg.NodeID || got.DestDir != dest || got.DryRun != req.DryRun ||
			got.TotalBytes != uint64(len(contents)) || len(got.Files) != len(want) {
			t.Fatalf("pull result: %+v", got)
		}
		for i, action := range want {
			file := got.Files[i]
			data := []string{contents, ""}[i]
			if file.Path != req.Paths[i] || file.Action != action || file.Data != "" || file.Encoding != "" ||
				file.SizeBytes != len(data) || file.SHA256 != transfer.Digest([]byte(data)) {
				t.Errorf("pull file %d: %+v", i, file)
			}
		}
	}
	pull("would_write", "would_write")
	assertFetchMissing(t, filepath.Join(parent, "missing"))
	req.DryRun = false
	pull("written", "written")
	note := filepath.Join(dest, "nested", "note.txt")
	if data, err := os.ReadFile(note); err != nil || string(data) != contents {
		t.Fatalf("written note = %q (%v)", data, err)
	}
	if info, err := os.Stat(note); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o755) {
		t.Fatalf("written note permissions: %v (%v)", info, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(note)); err != nil || len(entries) != 1 || entries[0].Name() != "note.txt" {
		t.Fatalf("temporary file leaked: %v (%v)", entries, err)
	}
	pull("unchanged", "unchanged")
	// A same-size change still needs replacement. A hard link retains the old file after rename.
	stale := strings.Repeat("x", len(contents))
	if err := os.WriteFile(note, []byte(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := filepath.Join(parent, "previous")
	linkErr := os.Link(note, previous)
	req.DryRun = true
	pull("would_write", "unchanged")
	req.DryRun = false
	pull("written", "unchanged")
	if linkErr == nil {
		if data, err := os.ReadFile(previous); err != nil || string(data) != stale {
			t.Fatalf("replacement modified the old file: %q (%v)", data, err)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(note, 0o644); err != nil {
			t.Fatal(err)
		}
		pull("written", "unchanged")
	}
	req.DestDir = fetchDestinationParent(t)
	if err := os.Mkdir(filepath.Join(req.DestDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, req, http.StatusBadRequest, nil)
	assertFetchMissing(t, filepath.Join(req.DestDir, "nested"))
}

func assertFetchMissing(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%q should be missing: %v", name, err)
	}
}

func fetchDestinationParent(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFetchRejectsUnverifiedWorkerFiles(t *testing.T) {
	_, server, cfg := newFetchHub(t)
	const nodeID = "fetch-fixture"
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: nodeID, Role: protocol.Runner})
	first := protocol.FetchedFile{Path: "first", Data: "YQ==", Encoding: "base64", SizeBytes: 1, SHA256: transfer.Digest([]byte("a"))}
	second := first
	second.Path = "second"
	badHash, unexpected, badSize := second, second, second
	badHash.SHA256 = strings.Repeat("0", 64)
	unexpected.Path = "other"
	badSize.SizeBytes++
	for _, files := range [][]protocol.FetchedFile{
		{first, badHash}, {first, unexpected}, {first, first}, {first, badSize}, {first},
	} {
		dest := filepath.Join(fetchDestinationParent(t), "missing")
		input := protocol.FetchFilesRequest{Mode: "pull", SourceDir: ".", Paths: []string{"first", "second"},
			DestDir: dest, Selector: protocol.ScheduleSelector{TargetNode: nodeID}}
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			envelope, err := readEnvelope(conn)
			if err != nil {
				t.Error(err)
				conn.Close()
				return
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(envelope.Payload, &fields); err != nil || envelope.Type != protocol.FetchFiles ||
				fields["dest_dir"] != nil || fields["selector"] != nil {
				t.Errorf("unexpected worker request: %+v %s (%v)", envelope, envelope.Payload, err)
			}
			sendTestWorker(t, conn, protocol.FetchFilesResult, envelope.RequestID, nodeID, protocol.FetchFilesResponse{Mode: "pull", Files: files})
		}()
		apiRequest(t, server, cfg.Token, http.MethodPost, fetchRoute, input, http.StatusBadGateway, nil)
		<-finished
		assertFetchMissing(t, dest)
	}
}

func TestVerifyFetchedFilesAggregateLimit(t *testing.T) {
	data := make([]byte, transfer.MaxFileBytes)
	file := protocol.FetchedFile{Data: base64.StdEncoding.EncodeToString(data), SHA256: transfer.Digest(data), SizeBytes: len(data)}
	paths := strings.Fields("a b c d e f g")
	files := make([]protocol.FetchedFile, len(paths))
	for i, name := range paths {
		files[i] = file
		files[i].Path = name
	}
	if _, _, err := verifyFetchedFiles(t.Context(), paths, files); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("aggregate limit: %v", err)
	}
}
