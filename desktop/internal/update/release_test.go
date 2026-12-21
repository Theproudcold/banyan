package update

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestReleaseSelection(t *testing.T) {
	for _, tc := range []struct {
		current, next string
		want, invalid bool
	}{
		{"v1.9.9", "v1.10.0", true, false},
		{"v1.2.10", "v1.2.9", false, false},
		{"v2.0.0", "v1.99.0", false, false},
		{"v1.2.3", "v1.2.3", false, false},
		{"dev", "v1.2.3", false, true},
		{"v1.0.0", "v1.1.0-rc.1", false, true},
		{"v1.0.0", "v3.4.1/../../bad", false, true},
	} {
		r := release{Tag: tc.next, Assets: []asset{{Name: "test", Size: 42}}}
		got, err := r.selectAsset(tc.current, "test")
		if (got.Name != "") != tc.want || (err != nil) != tc.invalid {
			t.Fatalf("%+v: %+v, %v", tc, got, err)
		}
	}
	for _, r := range []release{{Draft: true}, {Prerelease: true}, {}} {
		r.Tag = "v2.0.0"
		if _, err := r.selectAsset("v1.0.0", "missing"); err == nil {
			t.Fatal("invalid release accepted")
		}
	}
	if assetName("windows", "amd64") != "Banyan-Portable.exe" || assetName("darwin", "arm64") != "banyan-desktop-darwin-arm64" || assetName("linux", "amd64") != "banyan-desktop-linux-amd64" || assetName("windows", "arm64") != "" {
		t.Fatal("unexpected asset")
	}
}

func TestVerifiedDownloadAndInstall(t *testing.T) {
	dir := t.TempDir()
	name := assetName(runtime.GOOS, runtime.GOARCH)
	content := "verified executable"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	info, _ := json.Marshal(release{Tag: "v2.0.0", Assets: []asset{{Name: name, Digest: "sha256:" + sum, Size: int64(len(content))}}})
	files := map[string]string{"latest": string(info), "SHA256SUMS.txt": sum + "  " + name + "\n", name: content}
	downloads := 0
	c := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "" {
			t.Fatal("unexpected request")
		}
		key := filepath.Base(req.URL.Path)
		s, ok := files[key]
		if !ok {
			t.Fatalf("unexpected path %s", req.URL.Path)
		}
		if key == name {
			downloads++
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s)), ContentLength: int64(len(s))}, nil
	})}
	check := func() (Package, error) { return fetch(t.Context(), c, "v1.0.0", dir, func(string) {}) }
	files[name] = strings.Repeat("x", len(content))
	if _, err := check(); err == nil {
		t.Fatal("corruption accepted")
	}
	files[name] = content
	files["SHA256SUMS.txt"] = "unrelated"
	if _, err := check(); err == nil {
		t.Fatal("missing digest accepted")
	}
	files["SHA256SUMS.txt"] = sum + "  " + name + "\n"
	p, err := check()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := check(); err != nil || downloads != 2 {
		t.Fatalf("cache: %v, downloads %d", err, downloads)
	}
	exe := filepath.Join(dir, "Banyan.exe")
	write := func(path, data string) {
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(data string) {
		t.Helper()
		b, err := os.ReadFile(exe)
		if err != nil || string(b) != data {
			t.Fatalf("expected %q, got %q (%v)", data, b, err)
		}
	}
	write(exe, "old")
	write(p.path, "tampered")
	reserved := false
	reserve := func() (func(), error) { reserved = true; return func() { reserved = false }, nil }
	launch := func() error { expect(content); return nil }
	if err := p.install(t.Context(), exe, reserve, launch); err == nil || reserved {
		t.Fatal("tampered cache accepted")
	}
	expect("old")
	p, err = check()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.install(t.Context(), exe, func() (func(), error) { return nil, errors.New("busy") }, launch); err == nil {
		t.Fatal("active job ignored")
	}
	expect("old")
	if err := p.install(t.Context(), exe, reserve, func() error { return errors.New("cannot launch") }); err == nil || reserved {
		t.Fatal("failed to roll back")
	}
	expect("old")
	if err := p.install(context.Background(), exe, reserve, launch); err != nil {
		t.Fatal(err)
	}
	expect(content)
}

func TestLiveRelease(t *testing.T) {
	if os.Getenv("BANYAN_TEST_LIVE_RELEASE") != "1" {
		t.Skip("explicit integration check")
	}
	p, err := fetch(t.Context(), client(), "v1.2.1", t.TempDir(), func(tag string) { t.Log("downloading", tag) })
	if err != nil {
		t.Fatal(err)
	}
	if p.Version == "" || p.size == 0 {
		t.Fatal("no stable release")
	}
	t.Logf("verified %s (%d bytes)", p.Version, p.size)
}
