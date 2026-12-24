package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/mcp"
)

func TestMCPWriteNewOrMerge(t *testing.T) {
	const jsonInput = `{"preferences":{"keep":3},"projects":{"/repo":{"trusted":true}},"theme":"dark","mcpServers":{"other":{"command":"tool","meta":{"preserve":true}},"banyan":{"command":"old","env":{"BANYAN_TOKEN":"stale-token"}}}}`
	const codexInput = "# 保留注释\r\nmodel = 'example'\r\ntext = '''\r\n[mcp_servers.banyan]\r\n'''\r\n" +
		"[[other.rules]]\r\nkey = { keep = [1, 2] }\r\n[[other.rules]]\r\nkey = { keep = [] }\r\n" +
		"[mcp_servers.'banyan'] # 已有配置\r\ncommand = 'old' # 保留命令注释\r\n" +
		"args = [\r\n  '--mcp',\r\n  '--config', 'old',\r\n]\r\nenabled = true\r\n" +
		"[mcp_servers.banyan.env]\r\nBANYAN_TOKEN = 'stale-token'\r\nBANYAN_HUB_URL = 'http://old'\r\n" +
		"[mcp_servers.other]\r\ncommand = 'tool'\r\n"
	for _, tc := range []struct {
		client      MCPClient
		path, input string
	}{
		{Antigravity, "mcp_config.json", jsonInput},
		{Codex, "config.toml", codexInput},
		{ClaudeCode, ".claude.json", jsonInput},
		{GeminiCLI, "settings.json", jsonInput},
		{Cursor, "mcp.json", jsonInput},
	} {
		t.Run(string(tc.client), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, tc.path)
			core := filepath.Join(dir, "空格 路径", "banyan.json")
			exe := filepath.Join(dir, "工具 程序", "banyan.exe")
			result, err := InstallMCP(tc.client, target, core, exe)
			if err != nil || result.Path != target || result.BackupPath != "" {
				t.Fatalf("new config: %+v, %v", result, err)
			}
			if status := InspectMCP(tc.client, target, core, exe); !status.Matches || status.CorePath != core || status.Command != exe {
				t.Fatalf("new config status: %+v", status)
			}
			if err := os.WriteFile(target, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err = InstallMCP(tc.client, target, core, exe)
			if err != nil || result.BackupPath != target+".banyan.bak" {
				t.Fatalf("merge: %+v, %v", result, err)
			}
			if backup, err := os.ReadFile(result.BackupPath); err != nil || string(backup) != tc.input {
				t.Fatalf("backup did not match: %s, %v", backup, err)
			}
			content, err := os.ReadFile(target)
			if err != nil || strings.Contains(string(content), "stale-token") {
				t.Fatalf("credential leaked in file: %s, %v", content, err)
			}
			require := []string{`"preferences"`, `"projects"`, `"trusted": true`, `"theme": "dark"`, `"other"`, `"preserve": true`}
			if tc.client == Codex {
				require = []string{"# 保留注释\r\n", "model = 'example'\r\n", "enabled = true\r\n",
					"tool_timeout_sec = 900\r\n", "[mcp_servers.other]\r\ncommand = 'tool'\r\n", "# 保留命令注释\r\n",
					"[[other.rules]]\r\nkey = { keep = [] }\r\n"}
				if strings.Contains(string(content), "[mcp_servers.banyan.env]") {
					t.Fatal("obsolete env table survived")
				}
			}
			for _, want := range require {
				if !strings.Contains(string(content), want) {
					t.Errorf("missing %q from %s", want, content)
				}
			}
			if status := InspectMCP(tc.client, target, core+"-elsewhere", exe); status.Matches || !status.Configured {
				t.Errorf("misdetected different config path: %+v", status)
			}
			snippet, err := MCPConfigSnippet(tc.client, core, exe)
			if err != nil {
				t.Fatal(err)
			}
			snippetPath := filepath.Join(dir, "snippet")
			if err := os.WriteFile(snippetPath, []byte(snippet), 0o600); err != nil {
				t.Fatal(err)
			}
			if status := InspectMCP(tc.client, snippetPath, core, exe); !status.Matches || status.Error != "" {
				t.Errorf("snippet did not round-trip: %+v", status)
			}
		})
	}
}

func TestMCPDirectoryAliases(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "settings")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(real, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
	target := filepath.Join(alias, "nested", "mcp.json")
	physical := filepath.Join(real, "nested", "mcp.json")
	exe := filepath.Join(root, "banyan")
	// Neither the file nor its immediate parent exists yet.
	for _, protected := range []string{physical, physical + ".banyan.bak"} {
		if _, err := InstallMCP(Cursor, target, protected, exe); err == nil {
			t.Fatalf("accepted protected path %s", protected)
		}
	}
	if _, err := os.Stat(physical); !os.IsNotExist(err) {
		t.Fatalf("protected file was touched: %v", err)
	}

	core := filepath.Join(root, "banyan.json")
	installed, err := InstallMCP(Cursor, target, core, exe)
	if err != nil || installed.Path != target || installed.BackupPath != "" {
		t.Fatalf("install via alias: %+v %v", installed, err)
	}
	before, err := os.ReadFile(physical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Paths{Core: physical + ".banyan.bak"}).UninstallMCP(Cursor, target); err == nil {
		t.Fatal("accepted protected backup alias")
	}
	if _, err := os.Stat(physical + ".banyan.bak"); !os.IsNotExist(err) {
		t.Fatalf("unexpected backup: %v", err)
	}
	removed, err := UninstallMCP(Cursor, target)
	if err != nil || removed.Path != target || removed.BackupPath != target+".banyan.bak" {
		t.Fatalf("uninstall via alias: %+v %v", removed, err)
	}
	if backup, err := os.ReadFile(removed.BackupPath); err != nil || !bytes.Equal(backup, before) {
		t.Fatalf("reported backup does not contain original: %v", err)
	}
	if sameConfigPath(target, filepath.Join(root, "other", "mcp.json")) {
		t.Fatal("same name in another directory treated as the same file")
	}

	link := filepath.Join(root, "linked.json")
	if err := os.Symlink(physical, link); err != nil {
		t.Fatal(err)
	}
	updated, err := InstallMCP(Cursor, link, core, exe)
	if err != nil || !sameFile(updated.BackupPath, physical+".banyan.bak") {
		t.Fatalf("file link backup: %+v %v", updated, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("file link replaced: %v", err)
	}
}

func TestDetectMCPClientDefaultPaths(t *testing.T) {
	home := t.TempDir()
	homeVariable := "HOME"
	if runtime.GOOS == "windows" {
		homeVariable = "USERPROFILE"
	}
	t.Setenv(homeVariable, home)
	clients := []MCPClient{Antigravity, Codex, ClaudeCode, GeminiCLI, Cursor}
	if !slices.Equal(AllMCPClients(), clients) {
		t.Fatalf("unexpected clients: %v", AllMCPClients())
	}
	paths := []string{".gemini/antigravity/mcp_config.json", ".codex/config.toml", ".claude.json",
		".gemini/settings.json", ".cursor/mcp.json"}
	core, exe := filepath.Join(home, "banyan.json"), filepath.Join(home, "banyan.exe")
	for i, client := range clients {
		result, err := InstallMCP(client, "", core, exe)
		if err != nil || result.Path != filepath.Join(home, filepath.FromSlash(paths[i])) {
			t.Fatalf("%s default install: %+v, %v", client, result, err)
		}
	}
	statuses := DetectMCPClients(core, exe)
	if len(statuses) != len(clients) {
		t.Fatalf("unexpected detection results: %+v", statuses)
	}
	for i, status := range statuses {
		if status.Client != clients[i] || status.Path != filepath.Join(home, filepath.FromSlash(paths[i])) || !status.Matches {
			t.Errorf("unexpected detection: %+v", status)
		}
	}
}

func TestJSONMCPRejectsInvalidConfig(t *testing.T) {
	for _, client := range []MCPClient{ClaudeCode, GeminiCLI, Cursor} {
		t.Run(string(client), func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "mcp.json")
			for _, damaged := range []string{
				`{"theme":`, `[]`, `{"mcpServers":null}`, `{"mcpServers":[]}`,
				`{"theme":"dark","theme":"light"}`, `{"mcpServers":{"banyan":{},"banyan":{}}}`,
				`{"mcpServers":{"banyan":{"command":"one","command":"two"}}}`,
			} {
				if err := os.WriteFile(target, []byte(damaged), 0o600); err != nil {
					t.Fatal(err)
				}
				if status := InspectMCP(client, target, "banyan.json", "banyan.exe"); status.Error == "" || !status.Exists {
					t.Errorf("inspection accepted %s: %+v", damaged, status)
				}
				if _, err := InstallMCP(client, target, "banyan.json", "banyan.exe"); err == nil {
					t.Errorf("installation accepted %s", damaged)
				}
				if raw, err := os.ReadFile(target); err != nil || string(raw) != damaged {
					t.Fatalf("invalid config changed: %q, %v", raw, err)
				}
				if _, err := os.Stat(target + ".banyan.bak"); !os.IsNotExist(err) {
					t.Fatalf("unexpected backup: %v", err)
				}
			}
		})
	}
}

func TestMCPDamagedConfigAndMixedLegacyEnv(t *testing.T) {
	for _, tc := range []struct {
		client  MCPClient
		damaged string
	}{
		{Antigravity, "{ \"mcpServers\": [] }"}, {Antigravity, "{\"mcpServers\": {}, \"mcpServers\": {}}"},
		{Codex, "[other]\nargs = [\"value\"\n"}, {Codex, "[first]\na = 1\na = 2\n"},
		{Codex, "[parent.branch.child]\n[ parent ]\nbranch = 3\n"},
	} {
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, []byte(tc.damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := InstallMCP(tc.client, target, "banyan.json", "banyan.exe"); err == nil {
			t.Errorf("damaged config accepted: %q", tc.damaged)
		}
		if contents, _ := os.ReadFile(target); string(contents) != tc.damaged {
			t.Errorf("damaged config overwritten: %q", contents)
		}
		if _, err := os.Stat(target + ".banyan.bak"); !os.IsNotExist(err) {
			t.Errorf("unexpected backup for invalid data: %v", err)
		}
	}
	target := filepath.Join(t.TempDir(), "config.toml")
	old := "[mcp_servers.banyan.env] # 保留自定义环境\nBANYAN_TOKEN = 'expired'\nKEEP = 'example'\n"
	if err := os.WriteFile(target, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallMCP(Codex, target, "banyan.json", "banyan.exe"); err != nil {
		t.Fatal(err)
	}
	updated, _ := os.ReadFile(target)
	if !strings.Contains(string(updated), "[mcp_servers.banyan.env] # 保留自定义环境\nKEEP = 'example'") ||
		strings.Contains(string(updated), "BANYAN_TOKEN") || !strings.Contains(string(updated), "tool_timeout_sec = 900") {
		t.Fatalf("incorrect env merge: %s", updated)
	}
	if _, err := InstallMCP(Codex, target, target, "banyan.exe"); err == nil {
		t.Fatal("allowed overwriting the Banyan core config")
	}
}

func TestUninstallMCP(t *testing.T) {
	const jsonInput = `{"theme":"dark","other":{"keep":true},"mcpServers":{"other":{"command":"tool"}}}`
	const tomlInput = "# 配置注释\r\nmodel = 'example'\r\n\r\n[mcp_servers.other]\r\ncommand = 'tool' # 保留\r\n"
	for _, client := range AllMCPClients() {
		t.Run(string(client), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "settings")
			backup := target + ".banyan.bak"
			core, exe := filepath.Join(dir, "banyan.json"), filepath.Join(dir, "banyan.exe")
			if result, err := UninstallMCP(client, target); err != nil || result.Path != target || result.BackupPath != "" {
				t.Fatalf("uninstall absent file: %+v, %v", result, err)
			}
			source, damaged := jsonInput, `{"mcpServers":{"banyan":false}}`
			if client == Codex {
				source, damaged = tomlInput, "model = 'unterminated"
			}
			if err := os.WriteFile(target, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			if result, err := UninstallMCP(client, target); err != nil || result.BackupPath != "" {
				t.Fatalf("uninstall absent entry: %+v, %v", result, err)
			}
			if _, err := os.Stat(backup); !os.IsNotExist(err) {
				t.Fatalf("unexpected backup for absent entry: %v", err)
			}
			if _, err := InstallMCP(client, target, core, exe); err != nil {
				t.Fatal(err)
			}
			installed, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if client == Codex {
				installed = bytes.Replace(installed, []byte("[mcp_servers.banyan]\r\n"),
					[]byte("[mcp_servers.banyan] # 保留表注释\r\n"), 1)
				installed = bytes.Replace(installed, []byte("args = ["), []byte("args = [\r\n# 参数注释\r\n"), 1)
				installed = append(installed, []byte("[mcp_servers.banyan.env]\r\n# 环境注释\r\nKEEP = 'value'\r\n"+
					"[mcp_servers.banyan.env.nested]\r\nvalue = 'gone' # 保留行末注释\r\n"+
					"[mcp_servers.other.env]\r\nKEEP = 'still here'\r\n")...)
				if err := os.WriteFile(target, installed, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := UninstallMCP(client, target)
			if err != nil || result.Path != target || result.BackupPath != backup {
				t.Fatalf("uninstall installed entry: %+v, %v", result, err)
			}
			if raw, err := os.ReadFile(backup); err != nil || !bytes.Equal(raw, installed) {
				t.Fatalf("backup did not preserve input: %s, %v", raw, err)
			}
			status := InspectMCP(client, target, core, exe)
			if status.Error != "" || status.Configured || !status.Detected {
				t.Fatalf("invalid status after removal: %+v", status)
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if client == Codex {
				want := tomlInput + "\r\n# 保留表注释\r\n# 参数注释\r\n# 环境注释\r\n# 保留行末注释\r\n" +
					"[mcp_servers.other.env]\r\nKEEP = 'still here'\r\n"
				if string(raw) != want {
					t.Fatalf("unexpected TOML after removal: %q", raw)
				}
			} else {
				var actual, want map[string]any
				if err := json.Unmarshal(raw, &actual); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(jsonInput), &want); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(actual, want) {
					t.Fatalf("unrelated JSON was changed: %s", raw)
				}
			}
			if result, err := UninstallMCP(client, target); err != nil || result.BackupPath != "" {
				t.Fatalf("repeated uninstall: %+v, %v", result, err)
			}
			if after, err := os.ReadFile(backup); err != nil || !bytes.Equal(after, installed) {
				t.Fatalf("repeated uninstall changed backup: %s, %v", after, err)
			}
			broken := filepath.Join(dir, "broken")
			if err := os.WriteFile(broken, []byte(damaged), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := UninstallMCP(client, broken); err == nil {
				t.Fatal("uninstall accepted damaged configuration")
			}
			if contents, err := os.ReadFile(broken); err != nil || string(contents) != damaged {
				t.Fatalf("damaged file changed: %q, %v", contents, err)
			}
			if _, err := os.Stat(broken + ".banyan.bak"); !os.IsNotExist(err) {
				t.Fatalf("unexpected backup for damaged file: %v", err)
			}
		})
	}
}

func TestUninstallMCPProtectedPathsAndInlineTOML(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.toml")
	for _, input := range []string{
		"mcp_servers = { banyan = { command = 'old' }, other = { command = 'keep' } }\n",
		"[mcp_servers]\nbanyan = { command = 'old' }\n",
	} {
		if err := os.WriteFile(target, []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := UninstallMCP(Codex, target); err == nil || !strings.Contains(err.Error(), "独立表") {
			t.Fatalf("expected inline TOML error: %v", err)
		}
		if raw, err := os.ReadFile(target); err != nil || string(raw) != input {
			t.Fatalf("inline config changed: %q, %v", raw, err)
		}
		if _, err := os.Stat(target + ".banyan.bak"); !os.IsNotExist(err) {
			t.Fatalf("unexpected inline backup: %v", err)
		}
	}
	other := "mcp_servers = { other = { command = 'keep' } }\n"
	if err := os.WriteFile(target, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := UninstallMCP(Codex, target); err != nil || result.BackupPath != "" {
		t.Fatalf("inline other entry should be kept: %+v, %v", result, err)
	}
	for _, paths := range []Paths{{Core: target}, {Desktop: target}, {Core: target + ".banyan.bak"}} {
		if _, err := paths.UninstallMCP(Codex, target); err == nil {
			t.Fatalf("allowed protected path %+v", paths)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallMCP(Codex, exe); err == nil || !strings.Contains(err.Error(), "自己的配置文件") {
		t.Fatalf("missing executable path protection: %v", err)
	}
	link := filepath.Join(dir, "linked.toml")
	if err := os.Symlink(target, link); err == nil {
		if _, err := (Paths{Core: target}).UninstallMCP(Codex, link); err == nil {
			t.Fatal("allowed a link to a protected path")
		}
	}
}

func TestInspectMCPDetectsDirectoryExecutableAndCustomPath(t *testing.T) {
	original := lookPathMCP
	t.Cleanup(func() { lookPathMCP = original })
	for _, client := range AllMCPClients() {
		t.Run(string(client), func(t *testing.T) {
			dir := t.TempDir()
			if runtime.GOOS == "windows" {
				t.Setenv("USERPROFILE", dir)
			} else {
				t.Setenv("HOME", dir)
			}
			found := false
			lookPathMCP = func(name string) (string, error) {
				if found && name == string(client) {
					return filepath.Join(dir, name), nil
				}
				return "", os.ErrNotExist
			}
			target := defaultMCPPath(client)
			if status := InspectMCP(client, "", "core.json", "banyan.exe"); status.Detected || status.Exists {
				t.Fatalf("empty home was detected: %+v", status)
			}
			found = true
			if status := InspectMCP(client, "", "core.json", "banyan.exe"); status.Detected != (client != Antigravity) || status.Exists {
				t.Fatalf("unexpected PATH detection: %+v", status)
			}
			found = false
			toolDir := filepath.Dir(target)
			if client == ClaudeCode {
				toolDir = filepath.Join(dir, ".claude")
			}
			if err := os.MkdirAll(toolDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if status := InspectMCP(client, target, "core.json", "banyan.exe"); !status.Detected || status.Exists {
				t.Fatalf("default config directory not detected: %+v", status)
			}
			custom := filepath.Join(dir, "custom")
			found = true
			if status := InspectMCP(client, custom, "core.json", "banyan.exe"); status.Detected {
				t.Fatalf("missing custom path borrowed default detection: %+v", status)
			}
			if err := os.WriteFile(custom, []byte("]"), 0o600); err != nil {
				t.Fatal(err)
			}
			if status := InspectMCP(client, custom, "core.json", "banyan.exe"); !status.Detected || !status.Exists || status.Error == "" {
				t.Fatalf("existing damaged custom path: %+v", status)
			}
		})
	}
}

func TestInspectMCPMismatchReason(t *testing.T) {
	const core, exe = "current.json", "banyan.exe"
	target := filepath.Join(t.TempDir(), "mcp.json")
	for _, tc := range []struct {
		command string
		args    []string
		reason  string
	}{
		{exe, []string{"--mcp", "--config", core}, ""},
		{"old.exe", []string{"--mcp", "--config", "old.json"}, "Banyan 程序路径已变更"},
		{exe, []string{"--mcp", "--config", "old.json"}, "内核配置路径已变更"},
		{exe, []string{"--mcp", "--config", core, "--verbose"}, "启动参数待更新"},
		{exe, []string{"--mcp", "--config=" + core}, "启动参数待更新"},
	} {
		snippet, err := jsonMCPSnippet(mcpEntry{Command: tc.command, Args: tc.args})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(snippet), 0o600); err != nil {
			t.Fatal(err)
		}
		status := InspectMCP(Cursor, target, core, exe)
		if !status.Configured || status.Matches != (tc.reason == "") || status.MismatchReason != tc.reason {
			t.Errorf("inspection for %+v: %+v", tc, status)
		}
	}
}

func TestMCPCLICommandAndGenericConfig(t *testing.T) {
	const core, exe = "/my settings/core & config.json", "/my tools/banyan.exe"
	const launch = `"/my tools/banyan.exe" --mcp --config "/my settings/core & config.json"`
	for client, want := range map[MCPClient]string{
		ClaudeCode: "claude mcp add --scope user banyan -- " + launch,
		Codex:      "codex mcp add banyan -- " + launch,
		GeminiCLI:  "gemini mcp add --scope user banyan " + launch,
		Cursor:     "", Antigravity: "", "unknown": "",
	} {
		if got := MCPCLICommand(client, core, exe); got != want {
			t.Errorf("%s command = %q, want %q", client, got, want)
		}
		if MCPCLICommand(client, "", exe) != "" || MCPCLICommand(client, core, "") != "" {
			t.Errorf("%s accepted an empty launch path", client)
		}
	}
	want := "\"a\\$b\\`c\\\"d\""
	if runtime.GOOS == "windows" {
		want = "\"a`$b``c`\"d\""
	}
	if got := quoteMCPArgument("a$b`c\"d"); got != want {
		t.Fatalf("shell metacharacter quoting = %q, want %q", got, want)
	}
	generic, err := BuildGenericMCPConfig(core, exe)
	if err != nil || generic.Command != exe || !slices.Equal(generic.Args, []string{"--mcp", "--config", core}) {
		t.Fatalf("unexpected generic config: %+v, %v", generic, err)
	}
	entry, present, err := inspectEntry(Cursor, []byte(generic.Snippet))
	if err != nil || !present || entry.Command != generic.Command || !slices.Equal(entry.Args, generic.Args) {
		t.Fatalf("snippet differs from command and args: %+v, %v", entry, err)
	}
	if _, err := BuildGenericMCPConfig("", exe); err == nil {
		t.Fatal("generic config accepted an empty core path")
	}
}

func TestShortenHomePath(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	inside := filepath.Join(home, ".claude", "mcp.json")
	outside := filepath.Join(home+"-other", ".claude.json")
	for path, want := range map[string]string{
		home: "~", inside: filepath.Join("~", ".claude", "mcp.json"),
		outside: outside, "relative.json": "relative.json", "": "",
	} {
		if got := ShortenHomePath(path); got != want {
			t.Errorf("ShortenHomePath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "--mcp" && os.Args[2] == "--config" {
		if os.Getenv("BANYAN_MCP_TEST_BROKEN") == "yes" {
			fmt.Println("invalid stdio")
			os.Exit(0)
		}
		cfg, err := config.Load(os.Args[3])
		if err == nil {
			var server *mcp.Server
			server, err = mcp.New(cfg.HubURL, cfg.Token, nil)
			if err == nil {
				err = server.Serve(context.Background(), os.Stdin, os.Stdout)
			}
		}
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestMCPStdioConnectionStages(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	paths, _ := ConfigPaths(filepath.Join(dir, "banyan.json"))
	cfg := testCore(t)
	cfg.Token = "stdio-test-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+cfg.Token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/status" {
			t.Errorf("unexpected MCP request %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": []map[string]bool{{"online": true}, {"online": false}}})
	}))
	defer server.Close()
	cfg.HubURL = server.URL
	if err := paths.SaveCore(cfg); err != nil {
		t.Fatal(err)
	}
	result, err := TestMCPConnection(t.Context(), exe, paths.Core)
	if err != nil || result.Stage != MCPReady || result.OnlineNodes != 1 {
		t.Fatalf("connected: %+v, %v", result, err)
	}
	result, err = TestMCPConnection(t.Context(), filepath.Join(dir, "absent.exe"), paths.Core)
	if err == nil || result.Stage != MCPStart {
		t.Errorf("start condition: %+v, %v", result, err)
	}
	t.Run("protocol", func(t *testing.T) {
		t.Setenv("BANYAN_MCP_TEST_BROKEN", "yes")
		result, err := TestMCPConnection(t.Context(), exe, paths.Core)
		if err == nil || result.Stage != MCPInitialize {
			t.Errorf("protocol condition: %+v, %v", result, err)
		}
	})
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer bad.Close()
	cfg.HubURL = bad.URL
	if err := paths.SaveCore(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err = TestMCPConnection(ctx, exe, paths.Core)
	if err == nil || result.Stage != MCPConnect {
		t.Errorf("Hub condition: %+v, %v", result, err)
	}
}

func TestCodexTOMLMergeHandlesBanyanTLSCA(t *testing.T) {
	legacy := []byte("[mcp_servers.banyan]\ncommand = \"old\"\nargs = [\"mcp\"]\n\n[mcp_servers.banyan.env]\nBANYAN_HUB_URL = \"https://hub\"\nBANYAN_TOKEN = \"tok\"\nBANYAN_TLS_CA = \"/old/ca.pem\"\n")
	doc, err := parseTOML(legacy)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := doc.merge(mcpEntry{Command: "banyan", Args: []string{"--mcp", "--config", "cfg.json"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"BANYAN_HUB_URL", "BANYAN_TOKEN", "BANYAN_TLS_CA"} {
		if bytes.Contains(merged, []byte(secret)) {
			t.Fatalf("merged TOML retained legacy %s:\n%s", secret, merged)
		}
	}

	inline := []byte("[mcp_servers.banyan]\ncommand = \"old\"\nenv = { BANYAN_TLS_CA = \"/old/ca.pem\" }\n")
	doc2, err := parseTOML(inline)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doc2.merge(mcpEntry{Command: "banyan", Args: []string{"--mcp"}}); err == nil {
		t.Fatal("expected inline BANYAN_TLS_CA to be rejected")
	}
}
