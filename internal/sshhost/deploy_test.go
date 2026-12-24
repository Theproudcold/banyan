package sshhost

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"banyan/internal/config"
)

func TestResolveMirrorURL(t *testing.T) {
	for _, test := range []struct {
		mirror, version, dir, query string
	}{
		{"https://mirror.example/banyan", "v1", "/banyan/v1/", ""},
		{"https://mirror.example/banyan/", "", "/banyan/", ""},
		{"https://mirror.example/{os}/{version}/banyan-{os}-{arch}?key=123", "v1", "/linux/v1/", "?key=123"},
	} {
		bin, sums, err := ResolveMirrorURL(test.mirror, test.version, "linux", "arm64")
		if err != nil || bin != "https://mirror.example"+test.dir+"banyan-linux-arm64"+test.query ||
			sums != "https://mirror.example"+test.dir+"SHA256SUMS.txt"+test.query {
			t.Fatalf("mirror %s resolved to %s and %s: %v", test.mirror, bin, sums, err)
		}
	}
	for _, mirror := range []string{"file:///tmp/bin", "http://mirror.example/bin", "https:///bin", "https://mirror.example/{wrong}", "https://user:password@mirror.example/bin"} {
		if _, _, err := ResolveMirrorURL(mirror, "v1", "linux", "arm64"); err == nil {
			t.Errorf("accepted invalid mirror %q", mirror)
		}
	}
	if _, _, err := ResolveMirrorURL("http://127.0.0.1:8080/banyan", "v1", "linux", "amd64"); err != nil {
		t.Errorf("loopback HTTP mirror should be allowed for local tests: %v", err)
	}
}

func TestBinaryMirrorDownloadAndCache(t *testing.T) {
	binary := []byte("test banyan binary")
	var globalHits, overrideHits, badHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) < 4 || parts[2] != "v-test" {
			http.NotFound(w, r)
			return
		}
		names := "banyan-linux-amd64 banyan-linux-arm64"
		switch parts[1] {
		case "global":
			globalHits.Add(1)
		case "override":
			overrideHits.Add(1)
		case "bad":
			badHits.Add(1)
			names = "banyan-darwin-arm64"
		default:
			http.NotFound(w, r)
			return
		}
		switch parts[len(parts)-1] {
		case "SHA256SUMS.txt":
			sum := sha256.Sum256(binary)
			if parts[1] == "bad" {
				sum[0] ^= 1
			}
			for _, name := range strings.Fields(names) {
				fmt.Fprintf(w, "%x  %s\n", sum, name)
			}
		default:
			_, _ = w.Write(binary)
		}
	}))
	defer server.Close()
	cfg := config.Config{DataDir: t.TempDir(), SSHBinaryMirrorURL: server.URL + "/configured"}
	manager, err := New(cfg, nil, WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.version = "v-test"
	if manager.Settings().EffectiveBinaryMirrorURL != cfg.SSHBinaryMirrorURL {
		t.Fatal("config mirror did not override built-in mirror")
	}
	if _, err := manager.UpdateSettings(server.URL + "/global"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host             config.SSHHostConfig
		os, arch, source string
	}{
		{config.SSHHostConfig{}, "linux", "amd64", "mirror"},
		{config.SSHHostConfig{BinaryMirrorURL: server.URL + "/override/{version}/banyan-{os}-{arch}"}, "linux", "arm64", "mirror"},
		{config.SSHHostConfig{}, "linux", "arm64", "cache"},
	} {
		got, source, err := manager.localBinary(t.Context(), tc.host, tc.os, tc.arch)
		if err != nil || source != tc.source || string(got) != string(binary) {
			t.Fatalf("%s %s: data %q source %q err %v", tc.os, tc.arch, got, source, err)
		}
	}
	for range 2 {
		_, _, err := manager.localBinary(t.Context(), config.SSHHostConfig{BinaryMirrorURL: server.URL + "/bad"}, "darwin", "arm64")
		if err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
			t.Fatalf("invalid checksum accepted: %v", err)
		}
	}
	if globalHits.Load() != 2 || overrideHits.Load() != 2 || badHits.Load() != 4 {
		t.Fatalf("mirror requests: global %d override %d bad %d", globalHits.Load(), overrideHits.Load(), badHits.Load())
	}

	// Missing SHA256SUMS.txt (404) must fail closed and never cache the binary.
	missingSums := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "SHA256SUMS.txt") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("unverified"))
	}))
	defer missingSums.Close()
	if _, _, err := manager.localBinary(t.Context(), config.SSHHostConfig{BinaryMirrorURL: missingSums.URL + "/m"}, "freebsd", "amd64"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing SHA256SUMS.txt should fail closed, got %v", err)
	}

	// Default httpClient CheckRedirect must refuse HTTPS -> HTTP downgrades.
	defaultMgr, err := New(config.Config{DataDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer defaultMgr.Close()
	from, _ := http.NewRequest(http.MethodGet, "https://mirror.example/bin", nil)
	to, _ := http.NewRequest(http.MethodGet, "http://mirror.example/bin", nil)
	if err := defaultMgr.httpClient.CheckRedirect(to, []*http.Request{from}); err == nil {
		t.Fatal("CheckRedirect allowed HTTPS to HTTP downgrade")
	}
}
