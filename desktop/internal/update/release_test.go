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

func TestReleaseNotes(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"# Banyan v2.0.0\r\n\r\n## 发布说明\r\n\r\n- **新增**任务统计\r\n- 修复 `SSH`\r\n\r\n## 变更日志\r\n提交列表", "• 新增任务统计\n• 修复 SSH"},
		{"# Banyan v2.0.0\n\n## 变更日志\n\n对比 v1 到 v2：\n\n### 新特性\n- 支持预检\n\n## 下载产物与校验\n安装命令", "新特性\n• 支持预检"},
		{"修复连接错误", "修复连接错误"},
		{"## 发布说明\n\n## 变更日志\n- 修复连接错误", "• 修复连接错误"},
		{"## 下载产物与校验\n安装命令", ""},
		{"", ""},
		{strings.Repeat("新", 2001), strings.Repeat("新", 2000) + "…"},
	} {
		if got := releaseNotes(tc.body); got != tc.want {
			t.Errorf("releaseNotes = %q, want %q", got, tc.want)
		}
	}
}

func TestVerifiedDownloadAndInstall(t *testing.T) {
	dir := t.TempDir()
	name := assetName(runtime.GOOS, runtime.GOARCH)
	content := "verified executable"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	info, _ := json.Marshal(release{Tag: "v2.0.0", Body: "## 发布说明\n新增任务统计", Assets: []asset{{Name: name, Digest: "sha256:" + sum, Size: int64(len(content))}}})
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
	if cached, err := check(); err != nil || downloads != 2 || p.Notes != "新增任务统计" || cached.Notes != p.Notes {
		t.Fatalf("cache: %v, downloads %d, notes %q / %q", err, downloads, p.Notes, cached.Notes)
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

func TestGetPreservesRedirectAndCancellationErrors(t *testing.T) {
	c := client()
	c.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"http://evil.example/payload"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})
	var buf strings.Builder
	err := get(t.Context(), c, "https://api.github.com/repos/Theproudcold/banyan/releases/latest", 1024, &buf)
	if !errors.Is(err, errInvalidRedirect) || errors.Is(err, ErrOffline) {
		t.Fatalf("invalid redirect error = %v, want errInvalidRedirect (not ErrOffline)", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	c.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		return nil, req.Context().Err()
	})
	err = get(canceled, c, "https://api.github.com/repos/Theproudcold/banyan/releases/latest", 1024, &buf)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrOffline) {
		t.Fatalf("canceled error = %v, want context.Canceled (not ErrOffline)", err)
	}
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
