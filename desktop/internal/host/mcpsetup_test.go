package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
