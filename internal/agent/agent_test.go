package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestBuiltinCommands(t *testing.T) {
	for _, test := range []struct {
		agent, sandbox string
		want           []string
	}{
		{"codex", "", []string{"exec", "-s", "workspace-write", "-m", "v1", "--default", "--extra", "--", "-prompt"}},
		{"claude", "read-only", []string{"-p", "--permission-mode", "plan", "--model", "v1", "--default", "--extra", "--", "-prompt"}},
		{"claude", "workspace-write", []string{"-p", "--permission-mode", "acceptEdits", "--model", "v1", "--default", "--extra", "--", "-prompt"}},
		{"claude", "danger-full-access", []string{"-p", "--dangerously-skip-permissions", "--model", "v1", "--default", "--extra", "--", "-prompt"}},
		{"gemini", "workspace-write", []string{"--approval-mode", "auto_edit", "-m", "v1", "--default", "--extra", "-p", "-prompt"}},
		{"opencode", "danger-full-access", []string{"run", "-m", "v1", "--auto", "--default", "--extra", "--", "-prompt"}},
		{"opencode", "read-only", []string{"run", "-m", "v1", "--default", "--extra", "--", "-prompt"}},
		{"aider", "read-only", []string{"--no-stream", "--no-auto-commits", "--dry-run", "--model", "v1", "--default", "--extra", "--message", "-prompt"}},
		{"aider", "workspace-write", []string{"--no-stream", "--no-auto-commits", "--yes-always", "--model", "v1", "--default", "--extra", "--message", "-prompt"}},
		{"qwen", "danger-full-access", []string{"--approval-mode", "yolo", "-m", "v1", "--default", "--extra", "-p", "-prompt"}},
		{"kimi", "read-only", []string{"--print", "--model", "v1", "--default", "--extra", "-p", "-prompt"}},
		{"kimi", "workspace-write", []string{"--print", "--yolo", "--model", "v1", "--default", "--extra", "-p", "-prompt"}},
	} {
		t.Run(test.agent+"/"+test.sandbox, func(t *testing.T) {
			adapter, ok := Lookup(test.agent)
			if !ok || adapter.Name() != test.agent || adapter.DefaultBin() != test.agent {
				t.Fatalf("lookup returned %v, %t", adapter, ok)
			}
			spec, err := adapter.BuildCommand(config.AgentConfig{Args: []string{"--default"}}, protocol.RemoteAgentRequest{
				Prompt: "-prompt", Model: "v1", Sandbox: test.sandbox, ExtraArgs: []string{"--extra"},
			})
			if err != nil || spec.Bin != test.agent || !slices.Equal(spec.Args, test.want) || spec.Stdin != "" {
				t.Fatalf("command = %+v, %v, want argv %v", spec, err, test.want)
			}
		})
	}
}

func TestExplicitCommandFlags(t *testing.T) {
	for _, test := range []struct {
		name            string
		defaults, extra []string
		want            []string
	}{
		{"codex", []string{"--approve-for-me"}, []string{"--model=custom"}, []string{"exec", "--approve-for-me", "--model=custom", "prompt"}},
		{"codex", []string{"--"}, []string{"--sandbox=read-only"}, []string{"exec", "-s", "danger-full-access", "-m", "model", "--", "--sandbox=read-only", "prompt"}},
		{"claude", nil, []string{"--permission-mode=plan", "--model", "custom"}, []string{"-p", "--permission-mode=plan", "--model", "custom", "prompt"}},
		{"gemini", []string{"--yolo"}, []string{"--model=custom"}, []string{"--yolo", "--model=custom", "-p", "prompt"}},
		{"opencode", []string{"--auto=false"}, []string{"--model=custom"}, []string{"run", "--auto=false", "--model=custom", "prompt"}},
		{"aider", []string{"--stream", "--auto-commits", "--dry-run"}, []string{"--message-file", "message.txt", "--model=custom"}, []string{"--stream", "--auto-commits", "--dry-run", "--message-file", "message.txt", "--model=custom"}},
		{"qwen", []string{"--approval-mode", "plan"}, []string{"-m=custom"}, []string{"--approval-mode", "plan", "-m=custom", "-p", "prompt"}},
		{"kimi", []string{"--yolo"}, []string{"--model", "custom"}, []string{"--print", "--yolo", "--model", "custom", "-p", "prompt"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter, _ := Lookup(test.name)
			spec, err := adapter.BuildCommand(config.AgentConfig{Bin: "override", Args: test.defaults}, protocol.RemoteAgentRequest{
				Prompt: "prompt", Model: "model", Sandbox: "danger-full-access", ExtraArgs: test.extra,
			})
			if err != nil || spec.Bin != "override" || !slices.Equal(spec.Args, test.want) {
				t.Fatalf("command = %+v, %v, want argv %v", spec, err, test.want)
			}
		})
	}
}

func TestStdinPrompts(t *testing.T) {
	for name, want := range map[string][]string{
		"codex":    {"exec", "-s", "workspace-write", "-"},
		"claude":   {"-p", "--permission-mode", "acceptEdits"},
		"gemini":   {"--approval-mode", "auto_edit", "-p", ""},
		"opencode": {"run"},
		"qwen":     {"--approval-mode", "auto_edit"},
		"kimi":     {"--print", "--yolo"},
	} {
		t.Run(name, func(t *testing.T) {
			adapter, _ := Lookup(name)
			for _, mode := range []string{"", "stdin", "arg"} {
				prompt := "multiline\nprompt"
				if mode != "stdin" {
					prompt = strings.Repeat("x", 16385)
				}
				spec, err := adapter.BuildCommand(config.AgentConfig{PromptMode: mode}, protocol.RemoteAgentRequest{Prompt: prompt})
				expected, stdin := want, prompt
				if name == "opencode" && mode != "stdin" {
					expected, stdin = []string{"run", prompt}, ""
				}
				if err != nil || spec.Stdin != stdin || !slices.Equal(spec.Args, expected) {
					t.Fatalf("mode %q: command or stdin differs (%v)", mode, err)
				}
			}
		})
	}
	adapter, _ := Lookup("codex")
	prompt := strings.Repeat("x", 16384)
	spec, err := adapter.BuildCommand(config.AgentConfig{}, protocol.RemoteAgentRequest{Prompt: prompt})
	if err != nil || spec.Stdin != "" || spec.Args[len(spec.Args)-1] != prompt {
		t.Fatal("Codex moved a prompt at the argument length limit to stdin")
	}
}

func TestCustomCommand(t *testing.T) {
	adapter, _ := Lookup("custom")
	cfg := config.AgentConfig{
		Bin: "my-cli", PromptMode: "stdin", ModelFlag: "--model",
		Args: []string{"run", "--message={{prompt}}", "{{model}}", "{{sandbox}}"},
		Env:  map[string]string{"MODE": "test"},
		SandboxArgs: map[string][]string{
			"workspace-write": {"--sandbox", "write"}, "read-only": {"--plan"},
		},
	}
	req := protocol.RemoteAgentRequest{Prompt: "hello {{model}}", Model: "v2", ExtraArgs: []string{"--plan", "--model=override"}}
	spec, err := adapter.BuildCommand(cfg, req)
	want := []string{"run", "--message=hello {{model}}", "v2", "workspace-write", "--plan", "--model=override"}
	if err != nil || spec.Bin != "my-cli" || spec.Stdin != "" || !slices.Equal(spec.Args, want) || spec.Env["MODE"] != "test" {
		t.Fatalf("custom command = %+v, %v, want %v", spec, err, want)
	}
	spec.Env["MODE"] = "changed"
	if cfg.Env["MODE"] != "test" || cfg.Args[1] != "--message={{prompt}}" {
		t.Fatal("building a command modified the config")
	}
	cfg.Args, req.ExtraArgs = nil, nil
	req.Sandbox = "read-only"
	spec, err = adapter.BuildCommand(cfg, req)
	if err != nil || spec.Stdin != req.Prompt || !slices.Equal(spec.Args, []string{"--plan", "--model", "v2"}) {
		t.Fatalf("custom stdin command = %+v, %v", spec, err)
	}
	cfg.PromptMode, req.Prompt = "", "--prompt"
	spec, err = adapter.BuildCommand(cfg, req)
	if err != nil || spec.Stdin != "" || !slices.Equal(spec.Args, []string{"--plan", "--model", "v2", "--prompt"}) {
		t.Fatalf("custom positional command = %+v, %v", spec, err)
	}
}

func TestInvalidCommandConfig(t *testing.T) {
	adapter, _ := Lookup("codex")
	if _, err := adapter.BuildCommand(config.AgentConfig{}, protocol.RemoteAgentRequest{Sandbox: "invalid"}); err == nil {
		t.Error("accepted an invalid sandbox")
	}
	if _, err := adapter.BuildCommand(config.AgentConfig{PromptMode: "invalid"}, protocol.RemoteAgentRequest{}); err == nil {
		t.Error("accepted an invalid prompt mode")
	}
	custom, _ := Lookup("custom")
	if _, err := custom.BuildCommand(config.AgentConfig{}, protocol.RemoteAgentRequest{}); err == nil {
		t.Error("accepted a custom agent without a bin")
	}
	if _, ok := Lookup("unknown-adapter"); ok {
		t.Error("found an unknown adapter")
	}
}

func TestResolveBinFindsNewInstallOutsidePATH(t *testing.T) {
	path := t.TempDir()
	home := t.TempDir()
	t.Setenv("PATH", path)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("LOCALAPPDATA", home)
	name, ext := "banyan-test-agent", ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
		t.Setenv("PATHEXT", ".EXE")
	}
	if _, found := ResolveBin(name); found {
		t.Fatal("resolved an executable before installation")
	}
	install := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(install, 0o700); err != nil {
		t.Fatal(err)
	}
	fallback := filepath.Join(install, name+ext)
	if err := os.WriteFile(fallback, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, found := ResolveBin(name); !found || got != fallback {
		t.Fatalf("fallback = %q, %t, want %q", got, found, fallback)
	}
	primary := filepath.Join(path, name+ext)
	if err := os.WriteFile(primary, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, found := ResolveBin(name); !found || got != primary {
		t.Fatalf("PATH result = %q, %t, want %q", got, found, primary)
	}
	if got, found := ResolveBin(fallback); !found || got != fallback {
		t.Fatalf("explicit path = %q, %t, want %q", got, found, fallback)
	}
}

func TestProbeAuth(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient-key")
	env := map[string]string{"CODEX_HOME": t.TempDir(), "CODEX_API_KEY": "", "OPENAI_API_KEY": ""}
	if status, _ := ProbeAuth("codex", env); status != protocol.AuthUnknown {
		t.Fatalf("empty overrides should clear ambient auth hints: %s", status)
	}
	if status, detail := ProbeAuth("codex", map[string]string{"CODEX_HOME": env["CODEX_HOME"]}); status != protocol.AuthAuthenticated ||
		strings.Contains(detail, "ambient-key") {
		t.Fatalf("auth status = %s, detail = %q", status, detail)
	}
	credentials := filepath.Join(env["CODEX_HOME"], "auth.json")
	if err := os.WriteFile(credentials, []byte("credential fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, detail, fingerprint := InspectAuth("codex", env)
	if status != protocol.AuthAuthenticated || strings.Contains(detail+fingerprint, "credential fixture") {
		t.Fatalf("credential file status = %s, detail = %q", status, detail)
	}
	older := time.Now().Add(-time.Hour)
	if err := os.Chtimes(credentials, older, older); err != nil {
		t.Fatal(err)
	}
	if nextStatus, _, nextFingerprint := InspectAuth("codex", env); nextStatus != status || nextFingerprint == fingerprint {
		t.Fatal("credential metadata change was not detected")
	}
	if status, _ := ProbeAuth("custom", env); status != protocol.AuthUnknown {
		t.Fatalf("unknown credentials should not block a custom agent: %s", status)
	}
}

func TestProbeVersion(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestVersionProbeProcess$"}
	t.Setenv("BANYAN_VERSION_FIXTURE", "inherit")
	if version, err := ProbeVersion(t.Context(), exe, args); err != nil || version != "fixture inherit 1.2.3" {
		t.Fatalf("version = %q, %v", version, err)
	}
	if version, err := ProbeVersionWithEnv(t.Context(), exe, args, map[string]string{"BANYAN_VERSION_FIXTURE": "override"}); err != nil || version != "fixture override 1.2.3" {
		t.Fatalf("version with environment = %q, %v", version, err)
	}
	_, err = ProbeVersionWithEnv(t.Context(), exe, args, map[string]string{"BANYAN_VERSION_FIXTURE": "fail"})
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("nonzero probe returned %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err := ProbeVersionWithEnv(ctx, exe, args, map[string]string{"BANYAN_VERSION_FIXTURE": "hang"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed-out probe returned %v", err)
	}
}

func TestVersionProbeProcess(t *testing.T) {
	switch value := os.Getenv("BANYAN_VERSION_FIXTURE"); value {
	case "inherit", "override":
		fmt.Fprintln(os.Stderr, "\nfixture "+value+" 1.2.3")
		os.Exit(0)
	case "fail":
		os.Exit(7)
	case "hang":
		time.Sleep(time.Minute)
	}
}
