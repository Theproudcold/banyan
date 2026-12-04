// Package transfer shares the validation rules used at both ends of a transfer.
package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"banyan/internal/procutil"
)

const (
	MaxFileBytes    = 5 << 20
	MaxTotalBytes   = 32 << 20
	MaxPatchBytes   = 16 << 20
	MaxRequestBytes = 32 << 20
)

var (
	ErrNotRegular    = errors.New("not a regular file or a real directory ancestor")
	windowsShortName = regexp.MustCompile(`(?i)^.{1,6}~[0-9]+(?:\.[^.]{1,3})?$`)
)

func Key(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ToUpper(name))
	}
	return name
}

func ValidatePath(name string) error {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") {
		return fmt.Errorf("invalid transfer path %q", name)
	}
	for part := range strings.SplitSeq(name, "/") {
		if protectedComponent(part) ||
			(runtime.GOOS == "windows" && (!filepath.IsLocal(part) ||
				strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") ||
				strings.ContainsAny(part, `<>"|?*`) || strings.IndexFunc(part, func(r rune) bool { return r < 32 }) >= 0 ||
				windowsShortName.MatchString(part))) {
			return fmt.Errorf("invalid transfer path component %q in %q", part, name)
		}
	}
	return nil
}

func ValidateLocation(absPath string) error {
	fromVolume := filepath.ToSlash(absPath[len(filepath.VolumeName(absPath)):])
	for part := range strings.SplitSeq(fromVolume, "/") {
		if protectedComponent(part) {
			return fmt.Errorf("protected transfer directory %q", absPath)
		}
	}
	return nil
}

func protectedComponent(name string) bool {
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, ".env.worker")
}

func ValidatePaths(names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if err := ValidatePath(name); err != nil {
			return err
		}
		key := Key(name)
		if seen[key] {
			return fmt.Errorf("duplicate transfer path %q", name)
		}
		seen[key] = true
	}
	for _, name := range names {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[Key(parent)] {
				return fmt.Errorf("conflicting transfer paths %q and %q", parent, name)
			}
		}
	}
	return nil
}

func Decode(data, encoding, expectedSHA string, limit int, requireSHA bool) ([]byte, string, error) {
	var raw []byte
	switch encoding {
	case "", "utf8":
		if len(data) > limit {
			return nil, "", fmt.Errorf("data exceeds %d bytes", limit)
		}
		if !utf8.ValidString(data) {
			return nil, "", errors.New("invalid UTF-8 data")
		}
		raw = []byte(data)
	case "base64":
		if len(data) > base64.StdEncoding.EncodedLen(limit) {
			return nil, "", fmt.Errorf("data exceeds %d bytes", limit)
		}
		var err error
		raw, err = base64.StdEncoding.Strict().DecodeString(data)
		if err != nil {
			return nil, "", fmt.Errorf("invalid base64 data: %w", err)
		}
	default:
		return nil, "", fmt.Errorf("unsupported encoding %q", encoding)
	}
	if len(raw) > limit {
		return nil, "", fmt.Errorf("data exceeds %d bytes", limit)
	}
	digest := Digest(raw)
	if (requireSHA || expectedSHA != "") && !strings.EqualFold(expectedSHA, digest) {
		return nil, "", errors.New("SHA-256 must be a matching 64-digit hexadecimal digest")
	}
	return raw, digest, nil
}

func Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func CheckDirectories(root *os.Root, name string) error {
	if name == "." {
		return nil
	}
	var prefix string
	for part := range strings.SplitSeq(name, "/") {
		prefix = path.Join(prefix, part)
		info, err := root.Lstat(prefix)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q: %w", prefix, ErrNotRegular)
		}
	}
	return nil
}

func LstatFile(root *os.Root, name string) (fs.FileInfo, error) {
	if err := CheckDirectories(root, path.Dir(name)); err != nil {
		return nil, err
	}
	info, err := root.Lstat(name)
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q: %w", name, ErrNotRegular)
	}
	return info, err
}

func OpenFile(root *os.Root, name string, expected fs.FileInfo) (*os.File, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(expected, info)) {
		err = fmt.Errorf("%q changed while opening", name)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func Git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return git(ctx, dir, nil, args...)
}

func GitApply(ctx context.Context, stagingDir string, patch []byte, args ...string) ([]byte, error) {
	return git(ctx, stagingDir, patch, append([]string{"apply"}, args...)...)
}

func git(ctx context.Context, dir string, patch []byte, args ...string) ([]byte, error) {
	flags := []string{"--no-optional-locks", "-c", "core.quotePath=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	cmd := exec.CommandContext(ctx, "git", append(flags, args...)...)
	procutil.HideConsole(cmd)
	cmd.Dir = dir
	env := cmd.Environ()
	cmd.Env = make([]string, 0, len(env))
	for _, pair := range env {
		key, _, _ := strings.Cut(pair, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			cmd.Env = append(cmd.Env, pair)
		}
	}
	if patch != nil {
		// Apply against an isolated directory, even if the temp directory is inside a repository.
		cmd.Env = append(cmd.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir),
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		cmd.Stdin = bytes.NewReader(patch)
	}
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return raw, nil
}
