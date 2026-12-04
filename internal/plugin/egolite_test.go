package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

func TestEgoLiteToolsThroughSelf(t *testing.T) {
	host, mock, dir := egoFixture(t)
	discovery, err := host.Discover(t.Context(), "ego-lite")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range discovery.Tools {
		names = append(names, tool.Name)
		if !json.Valid(tool.InputSchema) {
			t.Errorf("invalid schema for %s: %s", tool.Name, tool.InputSchema)
		}
	}
	if !slices.Equal(names, []string{"ego_run_script", "ego_version", "ego_skill", "ego_import_list"}) {
		t.Fatalf("tools/list returned %v", names)
	}
	for _, test := range []struct{ tool, want string }{
		{"ego_version", mock + "\nego-browser mock 1.2.3"},
		{"ego_skill", "mock skill"},
		{"ego_import_list", "mock profiles"},
	} {
		result := callEgoThroughHost(t, host, test.tool, "{}")
		if result.Output.IsError || result.Summary != test.want {
			t.Errorf("%s: got %q, want %q", test.tool, result.Summary, test.want)
		}
	}

	script := "const title = \"Ego '脚本'\";\nconsole.log(`title: ${title}`);\n"
	args, err := json.Marshal(map[string]any{"script": script, "server_name": "test-server_1.0"})
	if err != nil {
		t.Fatal(err)
	}
	result := callEgoThroughHost(t, host, "ego_run_script", string(args))
	if result.Output.IsError || !strings.Contains(result.Summary, strings.TrimSpace(script)) || !strings.Contains(result.Summary, "mock stderr") {
		t.Fatalf("script and diagnostics did not survive stdio: %+v", result)
	}
	checkEgoTempRemoved(t, dir)
}

func TestEgoLiteToolErrors(t *testing.T) {
	host, _, dir := egoFixture(t)
	for _, test := range []struct{ args, want string }{
		{`{}`, "script must be a non-empty string"},
		{`{"script":null}`, "script must be a non-empty string"},
		{`{"script":"ok","server_name":"bad/name"}`, "server_name must match"},
		{`{"script":"ok","server_name":""}`, "server_name must match"},
		{`{"script":"ok","timeout_sec":0}`, "timeout_sec must be an integer"},
		{`{"script":"ok","timeout_sec":601}`, "timeout_sec must be an integer"},
		{`{"script":"ok","timeout_sec":1.5}`, "timeout_sec must be an integer"},
		{`{"script":"ok","timeout_sec":null}`, "timeout_sec must be an integer"},
		{`{"script":"ok","unexpected":true}`, "unknown script argument"},
	} {
		result := callEgoThroughHost(t, host, "ego_run_script", test.args)
		if !result.Output.IsError || !strings.Contains(result.Summary, test.want) {
			t.Errorf("%s: got %q, want error containing %q", test.args, result.Summary, test.want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "script-path")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid input launched ego-browser: %v", err)
	}
	failed := callEgoThroughHost(t, host, "ego_run_script", `{"script":"// fail"}`)
	if !failed.Output.IsError || !strings.Contains(failed.Summary, "exit status 7") || !strings.Contains(failed.Summary, "mock failure") {
		t.Fatalf("unexpected nonzero-exit result: %+v", failed)
	}
	checkEgoTempRemoved(t, dir)
}

func TestEgoLiteCancelsTheProcessTree(t *testing.T) {
	t.Run("tool timeout", func(t *testing.T) {
		host, _, dir := egoFixture(t)
		// Warm up the server and the copied mock executable before the timed call.
		version := callEgoThroughHost(t, host, "ego_version", "{}")
		if version.Output.IsError || !strings.Contains(version.Summary, "mock 1.2.3") {
			t.Fatalf("unexpected warmup version result: %+v", version)
		}
		result := callEgoThroughHost(t, host, "ego_run_script", `{"script":"// wait","timeout_sec":5}`)
		if !result.Output.IsError || !strings.Contains(result.Summary, "deadline exceeded") {
			t.Fatalf("unexpected timeout result: %+v", result)
		}
		checkEgoProcessTreeStopped(t, dir)
	})
	t.Run("host cancellation", func(t *testing.T) {
		host, _, dir := egoFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := host.Call(ctx, protocol.PluginCallRequest{
				Plugin: "ego-lite", Tool: "ego_run_script", Arguments: json.RawMessage(`{"script":"// wait"}`),
			}, "ego-cancel", false)
			done <- err
		}()
		waitForFile(t, filepath.Join(dir, "descendant-ready"))
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected cancellation result: %v", err)
		}
		checkEgoProcessTreeStopped(t, dir)
		result := callEgoThroughHost(t, host, "ego_version", "{}")
		if result.Output.IsError || !strings.Contains(result.Summary, "mock 1.2.3") {
			t.Fatalf("plugin did not recover after cancellation: %+v", result)
		}
	})
}

func TestEgoLiteStdioProtocol(t *testing.T) {
	input := strings.NewReader("\n" + strings.Join([]string{
		`{`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"unknown"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ego_version","arguments":[]}}`,
	}, "\r\n"))
	var output strings.Builder
	if err := ServeEgoLite(t.Context(), input, &output); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var codes []int
	scanner := bufio.NewScanner(strings.NewReader(output.String()))
	for scanner.Scan() {
		var reply protocol.RPCMessage
		if err := json.Unmarshal(scanner.Bytes(), &reply); err != nil || reply.JSONRPC != "2.0" {
			t.Fatalf("invalid stdio frame %q: %v", scanner.Text(), err)
		}
		ids = append(ids, string(reply.ID))
		if reply.Error != nil {
			codes = append(codes, reply.Error.Code)
		}
		if string(reply.ID) == `"init"` && !strings.Contains(string(reply.Result), `"protocolVersion":"2025-11-25"`) {
			t.Errorf("unexpected initialization reply: %s", reply.Result)
		}
		if string(reply.ID) == "2" && string(reply.Result) != "{}" {
			t.Errorf("unexpected ping reply: %s", reply.Result)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{"null", "1", `"init"`, "2", "3", "4"}) || !slices.Equal(codes, []int{-32700, -32002, -32601, -32602}) {
		t.Fatalf("unexpected response IDs or codes: %v, %v", ids, codes)
	}
}

func egoFixture(t *testing.T) (*Host, string, string) {
	t.Helper()
	dir := t.TempDir()
	temp := filepath.Join(dir, "space's #临时")
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	t.Setenv("BANYAN_EGO_TEST_DIR", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mock := filepath.Join(dir, "ego mock"+filepath.Ext(exe))
	copyEgoTestExecutable(t, exe, mock)
	t.Setenv("BANYAN_EGO_BROWSER_BIN", mock)
	cfg := config.Defaults()
	cfg.Plugins = []config.PluginConfig{{
		Name: "ego-lite", Enabled: true, Command: "@self", TimeoutSec: 20,
		Args: []string{"-test.run=^TestEgoLiteServerProcess$"}, Env: map[string]string{"BANYAN_EGO_TEST_SERVER": "1"},
	}}
	artifacts, err := logclean.NewArtifactStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	host := New(cfg, artifacts, nil)
	t.Cleanup(host.Close)
	return host, mock, dir
}

func copyEgoTestExecutable(t *testing.T, source, dest string) {
	t.Helper()
	in, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		t.Fatal(err)
	}
}

var egoArtifactSequence atomic.Uint64

func callEgoThroughHost(t *testing.T, host *Host, tool, args string) CallResult {
	t.Helper()
	result, err := host.Call(t.Context(), protocol.PluginCallRequest{
		Plugin: "ego-lite", Tool: tool, Arguments: json.RawMessage(args),
	}, fmt.Sprintf("ego-test-%d", egoArtifactSequence.Add(1)), false)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func checkEgoTempRemoved(t *testing.T, dir string) {
	t.Helper()
	path, err := os.ReadFile(filepath.Join(dir, "script-path"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(string(path))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary module directory was not removed: %v", err)
	}
}

func checkEgoProcessTreeStopped(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "descendant-ready")); err != nil {
		t.Fatalf("helper did not create descendant-ready: %v", err)
	}
	checkEgoTempRemoved(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "check-descendant"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "descendant-survived")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ego-browser descendant survived cancellation: %v", err)
		}
	}
}

func TestEgoLiteServerProcess(t *testing.T) {
	if os.Getenv("BANYAN_EGO_TEST_SERVER") != "1" {
		return
	}
	if err := ServeEgoLite(t.Context(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestMain(m *testing.M) {
	if dir := os.Getenv("BANYAN_EGO_TEST_DIR"); dir != "" && strings.HasPrefix(filepath.Base(os.Args[0]), "ego mock") {
		os.Exit(mockEgoBrowser(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func mockEgoBrowser(dir string, args []string) int {
	if slices.Equal(args, []string{"--version"}) {
		fmt.Println("ego-browser mock 1.2.3")
		return 0
	}
	if slices.Equal(args, []string{"skill"}) {
		fmt.Println("mock skill")
		return 0
	}
	if slices.Equal(args, []string{"import", "list"}) {
		fmt.Println("mock profiles")
		return 0
	}
	if slices.Equal(args, []string{"ego-test-descendant"}) {
		if err := os.WriteFile(filepath.Join(dir, "descendant-ready"), nil, 0o600); err != nil {
			return 1
		}
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, "check-descendant")); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "descendant-survived"), nil, 0o600)
				break
			}
		}
		return 0
	}
	withServer := len(args) == 4 && args[0] == "--ego-server-name=test-server_1.0"
	if withServer {
		args = args[1:]
	}
	if len(args) != 3 || args[0] != "nodejs" || args[1] != "-e" {
		fmt.Fprintln(os.Stderr, "unexpected CLI arguments", args)
		return 2
	}
	address, ok := strings.CutPrefix(args[2], "await import('")
	address, closed := strings.CutSuffix(address, "')")
	if !ok || !closed || strings.Contains(address, "'") || !strings.HasPrefix(address, "file:///") {
		fmt.Fprintln(os.Stderr, "unexpected module import", args[2])
		return 2
	}
	uri, err := url.Parse(address)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	path := uri.Path
	if runtime.GOOS == "windows" {
		path = strings.TrimPrefix(path, "/")
	}
	path = filepath.FromSlash(path)
	raw, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "script-path"), []byte(path), 0o600)
	}
	if err != nil || filepath.Ext(path) != ".mjs" || !strings.HasPrefix(filepath.Base(filepath.Dir(path)), "banyan-ego-") {
		fmt.Fprintln(os.Stderr, "invalid temp module", path, err)
		return 2
	}
	switch string(raw) {
	case "// fail":
		fmt.Fprintln(os.Stderr, "mock failure")
		return 7
	case "// wait":
		child := exec.Command(os.Args[0], "ego-test-descendant")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	default:
		if !withServer {
			fmt.Fprintln(os.Stderr, "missing server selector")
			return 2
		}
		_, _ = os.Stdout.Write(raw)
		fmt.Fprintln(os.Stderr, "mock stderr")
	}
	return 0
}
