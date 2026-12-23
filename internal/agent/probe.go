package agent

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

// ResolveBin uses the worker's PATH before checking common user install directories.
func ResolveBin(bin string) (string, bool) {
	if strings.TrimSpace(bin) == "" {
		return "", false
	}
	if path, err := exec.LookPath(bin); err == nil {
		path, err = filepath.Abs(path)
		return path, err == nil
	}
	if filepath.Base(bin) != bin || filepath.VolumeName(bin) != "" || bin == "." || bin == ".." {
		return "", false
	}

	var dirs []string
	home, _ := os.UserHomeDir()
	add := func(root, suffix string) {
		if filepath.IsAbs(root) {
			dirs = append(dirs, filepath.Join(root, suffix))
		}
	}
	if runtime.GOOS == "windows" {
		add(os.Getenv("APPDATA"), "npm")
		local := os.Getenv("LOCALAPPDATA")
		add(local, "Programs/OpenAI/Codex/bin")
		add(home, ".local/bin")
		add(home, ".cargo/bin")
		add(local, "Microsoft/WinGet/Links")
	} else {
		add(home, ".local/bin")
		add(home, ".npm-global/bin")
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	}
	for _, dir := range dirs {
		if path, err := exec.LookPath(filepath.Join(dir, bin)); err == nil {
			return path, true
		}
	}
	return "", false
}

func ProbeAuth(adapterName string, env map[string]string) (authStatus, detail string) {
	authStatus, detail, _ = InspectAuth(adapterName, env)
	return authStatus, detail
}

// InspectAuth checks for credential hints without reading the credential contents.
// The fingerprint tracks file metadata and key presence for subsequent scans.
func InspectAuth(adapterName string, env map[string]string) (status, detail, fingerprint string) {
	getenv := func(key string) string {
		if value, ok := env[key]; ok {
			return value
		}
		if runtime.GOOS == "windows" {
			for _, candidate := range slices.Sorted(maps.Keys(env)) {
				if strings.EqualFold(candidate, key) {
					return env[candidate]
				}
			}
		}
		return os.Getenv(key)
	}
	home := getenv("HOME")
	if runtime.GOOS == "windows" {
		home = getenv("USERPROFILE")
	}
	at := func(root, path string) string {
		if root == "" {
			return ""
		}
		return filepath.Join(root, path)
	}
	var keys, files []string
	switch adapterName {
	case "codex":
		keys = []string{"CODEX_API_KEY", "OPENAI_API_KEY"}
		root := getenv("CODEX_HOME")
		if root == "" {
			root = at(home, ".codex")
		}
		files = []string{at(root, "auth.json")}
	case "claude":
		keys = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
		root := getenv("CLAUDE_CONFIG_DIR")
		if root == "" {
			root = at(home, ".claude")
		}
		files = []string{at(root, ".credentials.json")}
	case "gemini":
		keys = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}
		files = []string{at(home, ".gemini/oauth_creds.json"), getenv("GOOGLE_APPLICATION_CREDENTIALS")}
	case "opencode":
		keys = []string{"OPENCODE_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"}
		root := getenv("XDG_DATA_HOME")
		if root == "" {
			root = at(home, ".local/share")
		}
		files = []string{at(root, "opencode/auth.json")}
	case "aider":
		keys = []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY", "DEEPSEEK_API_KEY"}
	case "qwen":
		keys = []string{"DASHSCOPE_API_KEY", "QWEN_API_KEY", "OPENAI_API_KEY"}
		files = []string{at(home, ".qwen/oauth_creds.json")}
	case "kimi":
		keys = []string{"KIMI_API_KEY", "MOONSHOT_API_KEY"}
		files = []string{at(home, ".kimi/credentials/kimi-code.json")}
	}
	status = protocol.AuthUnknown
	var state strings.Builder
	for _, key := range keys {
		if strings.TrimSpace(getenv(key)) != "" {
			status = protocol.AuthAuthenticated
			detail = "API credential configured"
			state.WriteString(key + "\n")
		}
	}
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		fmt.Fprintf(&state, "%q %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		if info.Size() > 0 && status == protocol.AuthUnknown {
			status = protocol.AuthAuthenticated
			detail = "local credential file found"
		}
	}
	return status, detail, state.String()
}

func ProbeVersion(ctx context.Context, bin string, args []string) (string, error) {
	return ProbeVersionWithEnv(ctx, bin, args, nil)
}

func ProbeVersionWithEnv(ctx context.Context, bin string, args []string, env map[string]string) (string, error) {
	if len(args) == 0 {
		args = []string{"--version"}
	}
	output, err := ProbeOutput(ctx, bin, args, env, true)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, line))
		if line != "" {
			runes := []rune(line)
			return string(runes[:min(256, len(runes))]), nil
		}
	}
	return "", nil
}

// ProbeOutput runs a local discovery command with bounded output and runtime.
func ProbeOutput(ctx context.Context, bin string, args []string, env map[string]string, includeStderr bool) (string, error) {
	return ProbeOutputTimeout(ctx, 5*time.Second, bin, args, env, includeStderr)
}

// ProbeOutputTimeout runs a local discovery command with an explicit timeout.
func ProbeOutputTimeout(ctx context.Context, timeout time.Duration, bin string, args []string, env map[string]string, includeStderr bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd, err := procutil.Command(bin, args...)
	if err != nil {
		return "", err
	}
	if len(env) > 0 {
		cmd.Env = cmd.Environ()
		for _, key := range slices.Sorted(maps.Keys(env)) {
			cmd.Env = append(cmd.Env, key+"="+env[key])
		}
	}
	var output probeBuffer
	cmd.Stdout = &output
	if includeStderr {
		cmd.Stderr = &output
	}
	cmd.WaitDelay = 100 * time.Millisecond
	err = procutil.Run(ctx, cmd)
	return string(output), err
}

type probeBuffer []byte

func (buffer *probeBuffer) Write(data []byte) (int, error) {
	*buffer = append(*buffer, data[:min(len(data), (16<<10)-len(*buffer))]...)
	return len(data), nil
}
