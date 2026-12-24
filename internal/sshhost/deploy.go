package sshhost

import (
	"bytes"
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
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
	"banyan/internal/sshconn"
	"banyan/internal/version"
)

const DefaultBinaryMirrorURL = "https://github.com/Theproudcold/banyan/releases/download/{version}/banyan-{os}-{arch}"
const maxBinaryBytes = 256 << 20

var artifactComponent = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]*$`)

func ResolveMirrorURL(templateOrBase, ver, goos, goarch string) (binURL, sumsURL string, err error) {
	if (ver != "" && !artifactComponent.MatchString(ver)) || !artifactComponent.MatchString(goos) || !artifactComponent.MatchString(goarch) {
		return "", "", errors.New("invalid binary version, OS or architecture")
	}
	templateOrBase = strings.TrimSpace(templateOrBase)
	tokens := strings.NewReplacer("{version}", ver, "{os}", goos, "{arch}", goarch)
	resolved := tokens.Replace(templateOrBase)
	u, err := url.Parse(resolved)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname()))) || strings.ContainsAny(resolved, "{}") {
		return "", "", errors.New("binary mirror must be an HTTPS URL (or loopback HTTP for testing) with optional {version}, {os} and {arch} placeholders")
	}
	if resolved == templateOrBase {
		u = u.JoinPath(ver, binaryName(goos, goarch))
	}
	sums := *u
	// Keep query parameters, including common mirror authorization parameters.
	sums.Path = path.Join(path.Dir(u.Path), "SHA256SUMS.txt")
	sums.RawPath = path.Join(path.Dir(u.EscapedPath()), "SHA256SUMS.txt")
	return u.String(), sums.String(), nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func binaryName(goos, goarch string) string { return "banyan-" + goos + "-" + goarch }

type remoteInfo struct {
	os, arch, home, version string
	tools                   []string
	systemd                 bool
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func remotePath(home, name string) string {
	if name == "~" {
		return home
	}
	if path.IsAbs(name) {
		return path.Clean(name)
	}
	return path.Join(home, strings.TrimPrefix(name, "~/"))
}

func binaryPath(host config.SSHHostConfig) string {
	if host.RemoteBinaryPath != "" {
		return host.RemoteBinaryPath
	}
	return ".local/share/banyan/ssh-" + host.ID + "/banyan"
}

func probe(ctx context.Context, client *sshconn.Client, host config.SSHHostConfig) (remoteInfo, error) {
	name := binaryPath(host)
	bin := shellQuote(name)
	if !path.IsAbs(name) {
		bin = `"$HOME"/` + shellQuote(strings.TrimPrefix(name, "~/"))
	}
	script := `uname -s && uname -m && printf '%s\n' "$HOME" || exit 1
for tool in git go node npm python3 docker codex; do
  if command -v "$tool" >/dev/null 2>&1; then printf '%s ' "$tool"; fi
done
printf '\n'
case "$(systemctl --user is-system-running 2>/dev/null)" in
  running|degraded) printf 'yes\n';;
  *) printf 'no\n';;
esac
if [ -f ` + bin + ` ] && [ -x ` + bin + ` ]; then
  if metadata=$(` + bin + ` version --json 2>/dev/null); then printf '%s\n' "$metadata"; fi
fi`
	out, _, err := client.RunCommand(ctx, "sh -c "+shellQuote(script))
	if err != nil {
		return remoteInfo{}, fmt.Errorf("probe SSH host: %w", err)
	}
	fields := strings.SplitN(out, "\n", 6)
	if len(fields) != 6 || fields[0] == "" || fields[1] == "" || !path.IsAbs(fields[2]) {
		return remoteInfo{}, errors.New("invalid SSH probe output")
	}
	info := remoteInfo{os: strings.ToLower(fields[0]), arch: fields[1], home: fields[2], tools: strings.Fields(fields[3]), systemd: fields[4] == "yes"}
	switch info.arch {
	case "x86_64", "x64":
		info.arch = "amd64"
	case "aarch64":
		info.arch = "arm64"
	}
	var metadata version.Info
	if json.Unmarshal([]byte(fields[5]), &metadata) == nil {
		info.version = metadata.Version
	}
	return info, nil
}

func (m *Manager) deploy(ctx context.Context, client *sshconn.Client, host config.SSHHostConfig, remote remoteInfo, force bool) (string, error) {
	sameVersion := strings.TrimPrefix(remote.version, "v") == strings.TrimPrefix(m.version, "v")
	if m.version == "dev" {
		sameVersion = host.LocalBinaryPath == ""
	}
	if !force && remote.version != "" && sameVersion {
		return "reused remote banyan " + remote.version, nil
	}
	data, source, err := m.localBinary(ctx, host, remote.os, remote.arch)
	if err != nil {
		return "", err
	}
	if err := uploadFile(ctx, client, remotePath(remote.home, binaryPath(host)), data, "700", true); err != nil {
		return "", fmt.Errorf("upload banyan: %w", err)
	}
	return "deployed banyan from " + source, nil
}

func (m *Manager) localBinary(ctx context.Context, host config.SSHHostConfig, goos, goarch string) ([]byte, string, error) {
	if host.LocalBinaryPath != "" {
		data, err := readBinary(host.LocalBinaryPath)
		return data, "local path", err
	}
	if !artifactComponent.MatchString(goos) || !artifactComponent.MatchString(goarch) || !artifactComponent.MatchString(m.version) {
		return nil, "", errors.New("invalid binary version, OS or architecture")
	}
	name := binaryName(goos, goarch)
	if executable, err := os.Executable(); err == nil {
		data, err := readBinary(filepath.Join(filepath.Dir(executable), "bin", name))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return data, "sibling bin directory", err
		}
	}
	cache := filepath.Join(m.dataDir, "cache", "binaries", m.version, name)
	data, err := readBinary(cache)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return data, "cache", err
	}
	mirror := host.BinaryMirrorURL
	if mirror == "" {
		mirror = m.Settings().EffectiveBinaryMirrorURL
	}
	release := m.version
	if mirror == DefaultBinaryMirrorURL && release[0] >= '0' && release[0] <= '9' {
		release = "v" + release
	}
	binURL, sumsURL, err := ResolveMirrorURL(mirror, release, goos, goarch)
	if err != nil {
		return nil, "", err
	}
	data, status, err := m.download(ctx, binURL, maxBinaryBytes)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK || len(data) == 0 {
		return nil, "", fmt.Errorf("binary mirror returned HTTP %d or an empty binary", status)
	}
	sums, status, err := m.download(ctx, sumsURL, 1<<20)
	if err != nil {
		return nil, "", err
	}
	switch status {
	case http.StatusOK:
		if err := verifySums(sums, name, data); err != nil {
			return nil, "", err
		}
	default:
		return nil, "", fmt.Errorf("binary checksum mirror returned HTTP %d", status)
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
		return nil, "", err
	}
	if err := atomicfile.WritePrivate(cache, data); err != nil {
		return nil, "", err
	}
	return data, "mirror", nil
}

func readBinary(name string) ([]byte, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBinaryBytes {
		return nil, errors.New("expected a nonempty regular banyan binary up to 256 MiB")
	}
	return readLimited(file, maxBinaryBytes)
}

func (m *Manager) download(ctx context.Context, address string, limit int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, 0, errors.New("invalid binary download URL")
	}
	res, err := m.httpClient.Do(req)
	if err != nil {
		return nil, 0, errors.New("binary mirror request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode, nil
	}
	data, err := readLimited(res.Body, limit)
	return data, res.StatusCode, err
}

func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("binary mirror response or file exceeds size limit")
	}
	return data, err
}

func verifySums(sums []byte, name string, data []byte) error {
	actual := fmt.Sprintf("%x", sha256.Sum256(data))
	for line := range strings.SplitSeq(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(strings.TrimPrefix(fields[1], "*"), "./") == name {
			if !strings.EqualFold(actual, fields[0]) {
				return errors.New("downloaded banyan SHA256 mismatch")
			}
			return nil
		}
	}
	return errors.New("SHA256SUMS.txt has no checksum for " + name)
}

func uploadFile(ctx context.Context, client *sshconn.Client, dest string, data []byte, mode string, verify bool) error {
	tmp := dest + ".tmp-" + config.GenerateToken()[:16]
	script := "umask 077; tmp=" + shellQuote(tmp) + `; trap 'rm -f "$tmp"' 0; mkdir -p ` +
		shellQuote(path.Dir(dest)) + ` && [ ! -d ` + shellQuote(dest) + ` ] && cat > "$tmp" && chmod ` + mode + ` "$tmp"`
	if verify {
		sum := sha256.Sum256(data)
		script += ` && sum=$(sha256sum "$tmp" 2>/dev/null || shasum -a 256 "$tmp" 2>/dev/null)` +
			` && [ "${sum%% *}" = ` + hex.EncodeToString(sum[:]) + ` ]`
	}
	script += ` && mv -f "$tmp" ` + shellQuote(dest)
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	session.Stdin = bytes.NewReader(data)
	if err := session.Run("sh -c " + shellQuote(script)); err != nil {
		if verify {
			return fmt.Errorf("remote write or SHA256 verification failed: %w", err)
		}
		return fmt.Errorf("remote write failed: %w", err)
	}
	return ctx.Err()
}
