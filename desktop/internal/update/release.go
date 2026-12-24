// Package update fetches stable desktop builds from Banyan's release repository.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const (
	repository = "Theproudcold/banyan"
	latestURL  = "https://api.github.com/repos/" + repository + "/releases/latest"
	maxBinary  = 160 << 20
)

// Only compare final X.Y.Z releases, ignoring development and prerelease tags.
func parseVersion(tag string) (v [3]uint64, ok bool) {
	parts := strings.Split(strings.TrimPrefix(tag, "v"), ".")
	if len(parts) != len(v) {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != p {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func Stable(tag string) bool {
	_, ok := parseVersion(tag)
	return ok && strings.HasPrefix(tag, "v")
}

func assetName(platform, arch string) string {
	if platform == "windows" && arch == "amd64" {
		return "Banyan-Portable.exe"
	}
	if (platform == "linux" || platform == "darwin") && (arch == "amd64" || arch == "arm64") {
		return "banyan-desktop-" + platform + "-" + arch
	}
	return ""
}

type asset struct {
	Name, Digest string
	Size         int64
}

type release struct {
	Tag               string `json:"tag_name"`
	Body              string `json:"body"`
	Draft, Prerelease bool
	Assets            []asset
}

type Package struct {
	Version string
	Notes   string
	path    string
	sum     [sha256.Size]byte
	size    int64
}

// Prefer the annotated tag's summary over the generated commit list. Never
// include the download table or platform-specific install instructions.
func releaseNotes(body string) string {
	body = "\n" + strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")) + "\n"
	body, _, _ = strings.Cut(body, "\n## 下载产物与校验\n")
	summary, changes, _ := strings.Cut(body, "\n## 变更日志\n")
	if _, notes, ok := strings.Cut(summary, "\n## 发布说明\n"); ok {
		summary = notes
	}
	summary = strings.TrimSpace(summary)
	if strings.HasPrefix(summary, "# Banyan ") {
		_, summary, _ = strings.Cut(summary, "\n")
	}
	if strings.TrimSpace(summary) == "" {
		summary = strings.TrimSpace(changes)
		if strings.HasPrefix(summary, "对比 ") {
			_, summary, _ = strings.Cut(summary, "\n")
		}
	}
	plain := strings.NewReplacer("**", "", "`", "", "### ", "", "\n- ", "\n• ").Replace("\n" + strings.TrimSpace(summary))
	notes := []rune(strings.TrimSpace(plain))
	if len(notes) > 2000 {
		return string(notes[:2000]) + "…"
	}
	return string(notes)
}

func (r release) selectAsset(current, name string) (asset, error) {
	a, _ := parseVersion(current)
	b, _ := parseVersion(r.Tag)
	if !Stable(current) || !Stable(r.Tag) || r.Draft || r.Prerelease {
		return asset{}, errors.New("仅支持正式版本更新")
	}
	if slices.Compare(b[:], a[:]) <= 0 {
		return asset{}, nil
	}
	for _, f := range r.Assets {
		if name != "" && f.Name == name && f.Size > 0 && f.Size <= maxBinary {
			return f, nil
		}
	}
	return asset{}, errors.New("未找到适合当前平台的桌面更新包")
}

var (
	// ErrOffline distinguishes a failed connection from a withdrawn or invalid release.
	ErrOffline         = errors.New("无法连接 GitHub，请检查网络或代理设置")
	errInvalidRedirect = errors.New("更新地址无效")
)

func client() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	proxy := httpproxy.FromEnvironment()
	if proxy.HTTPSProxy == "" {
		proxy.HTTPSProxy, proxy.NoProxy = systemProxy(proxy.NoProxy)
	}
	selectProxy := proxy.ProxyFunc()
	transport.Proxy = func(req *http.Request) (*url.URL, error) { return selectProxy(req.URL) }
	return &http.Client{Transport: transport, Timeout: 5 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		host := req.URL.Hostname()
		if len(via) > 5 || req.URL.Scheme != "https" || (host != "github.com" && !strings.HasSuffix(host, ".githubusercontent.com")) {
			return errInvalidRedirect
		}
		return nil
	}}
}

func get(ctx context.Context, c *http.Client, url string, limit int64, dst io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Banyan-Desktop")
	res, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errInvalidRedirect) {
			return errInvalidRedirect
		}
		return ErrOffline
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub 返回 HTTP %d，请稍后重试", res.StatusCode)
	}
	if res.ContentLength > limit {
		return errors.New("更新文件大小超出限制")
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, limit+1))
	if err != nil || n > limit {
		return errors.New("更新下载不完整或大小异常")
	}
	return nil
}

// Fetch returns a verified file in the user's cache, or a zero Package if
// already up to date. No credentials or Hub settings are sent to GitHub.
func Fetch(ctx context.Context, current string, downloading func(string)) (Package, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return Package{}, err
	}
	return fetch(ctx, client(), current, filepath.Join(cache, "Banyan", "updates"), downloading)
}

func fetch(ctx context.Context, c *http.Client, current, cache string, downloading func(string)) (Package, error) {
	var empty Package
	var data strings.Builder
	var r release
	if !Stable(current) {
		return empty, errors.New("开发版不支持自动更新")
	}
	if err := get(ctx, c, latestURL, 2<<20, &data); err != nil {
		return empty, err
	}
	if json.Unmarshal([]byte(data.String()), &r) != nil {
		return empty, errors.New("无法读取最新版本信息")
	}
	f, err := r.selectAsset(current, assetName(runtime.GOOS, runtime.GOARCH))
	if err != nil || f.Name == "" {
		return empty, err
	}
	p := Package{Version: r.Tag, Notes: releaseNotes(r.Body), size: f.Size}
	digest, ok := strings.CutPrefix(f.Digest, "sha256:")
	raw, err := hex.DecodeString(digest)
	if !ok || err != nil || len(raw) != len(p.sum) {
		return empty, errors.New("更新包缺少有效的 SHA-256 摘要")
	}
	copy(p.sum[:], raw)
	if downloading != nil {
		downloading(p.Version)
	}
	// Construct URLs only from the validated version and the local platform.
	base := "https://github.com/" + repository + "/releases/download/" + r.Tag + "/"
	data.Reset()
	if err := get(ctx, c, base+"SHA256SUMS.txt", 64<<10, &data); err != nil {
		return empty, err
	}
	if !strings.Contains("\n"+strings.ReplaceAll(data.String(), "\r\n", "\n")+"\n", "\n"+digest+"  "+f.Name+"\n") {
		return empty, errors.New("发布清单与更新包摘要不一致")
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return empty, err
	}
	p.path = filepath.Join(cache, digest+".bin")
	if p.copyVerified(io.Discard) == nil {
		return p, nil
	}
	out, err := os.CreateTemp(cache, "download-*")
	if err != nil {
		return empty, err
	}
	defer os.Remove(out.Name())
	err = get(ctx, c, base+f.Name, f.Size, out)
	if closeErr := out.Close(); err != nil || closeErr != nil {
		return empty, errors.Join(err, closeErr)
	}
	tmp := p
	tmp.path = out.Name()
	if err := tmp.copyVerified(io.Discard); err != nil {
		return empty, err
	}
	if err := os.Rename(out.Name(), p.path); err != nil {
		return empty, err
	}
	return p, nil
}

func (p Package) copyVerified(dst io.Writer) error {
	in, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer in.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(in, p.size+1))
	if err != nil {
		return err
	}
	if n != p.size || [sha256.Size]byte(h.Sum(nil)) != p.sum {
		return errors.New("更新包校验失败，请重新检查更新")
	}
	return nil
}
