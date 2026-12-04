package host

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

type MCPClient string

const (
	Antigravity MCPClient = "antigravity"
	Codex       MCPClient = "codex"
	ClaudeCode  MCPClient = "claude"
	GeminiCLI   MCPClient = "gemini"
	Cursor      MCPClient = "cursor"
)

func AllMCPClients() []MCPClient {
	return []MCPClient{Antigravity, Codex, ClaudeCode, GeminiCLI, Cursor}
}

func jsonMCPLabel(client MCPClient) string {
	switch client {
	case Antigravity:
		return "Antigravity"
	case ClaudeCode:
		return "Claude Code"
	case GeminiCLI:
		return "Gemini CLI"
	case Cursor:
		return "Cursor"
	default:
		return ""
	}
}

type MCPClientStatus struct {
	Client                         MCPClient
	Path, Command, CorePath, Error string
	Exists, Configured, Matches    bool
}

type MCPInstallResult struct {
	Path, BackupPath string
}

type MCPTestResult struct {
	Stage       string
	OnlineNodes int
}

const (
	MCPStart      = "进程启动失败"
	MCPInitialize = "协议初始化失败"
	MCPConnect    = "主机连接失败"
	MCPReady      = "已连通"
)

type mcpEntry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func entryFor(core, exe string) mcpEntry {
	return mcpEntry{Command: exe, Args: []string{"--mcp", "--config", core}}
}

func defaultMCPPath(client MCPClient) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch client {
	case Antigravity:
		return filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
	case Codex:
		return filepath.Join(home, ".codex", "config.toml")
	case ClaudeCode:
		return filepath.Join(home, ".claude.json")
	case GeminiCLI:
		return filepath.Join(home, ".gemini", "settings.json")
	case Cursor:
		return filepath.Join(home, ".cursor", "mcp.json")
	default:
		return ""
	}
}

func DetectMCPClients(coreConfigPath, exePath string) []MCPClientStatus {
	clients := AllMCPClients()
	statuses := make([]MCPClientStatus, 0, len(clients))
	for _, client := range clients {
		statuses = append(statuses, InspectMCP(client, "", coreConfigPath, exePath))
	}
	return statuses
}

func InspectMCP(client MCPClient, path, core, exe string) MCPClientStatus {
	if path == "" {
		path = defaultMCPPath(client)
	}
	status := MCPClientStatus{Client: client, Path: path}
	if path == "" {
		status.Error = "无法定位配置文件，请手动选择"
		return status
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return status
	}
	var entry mcpEntry
	if err == nil {
		status.Exists = true
		entry, status.Configured, err = inspectEntry(client, raw)
	}
	if err != nil {
		status.Error = fmt.Sprintf("无法读取接入配置：%v", err)
		return status
	}
	status.Command = entry.Command
	if len(entry.Args) == 3 && entry.Args[0] == "--mcp" && entry.Args[1] == "--config" {
		status.CorePath = entry.Args[2]
	}
	status.Matches = status.Configured && equalPath(status.Command, exe) && equalPath(status.CorePath, core)
	return status
}

func equalPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b) || sameFile(a, b)
}

func parseJSONMCPServers(label string, raw []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	root, err := jsonObject(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s 配置必须是有效的 JSON 对象：%w", label, err)
	}
	servers := make(map[string]json.RawMessage)
	if value, ok := root["mcpServers"]; ok {
		if err := json.Unmarshal(value, &servers); err != nil || servers == nil {
			return nil, nil, fmt.Errorf("%s 的 mcpServers 必须是 JSON 对象", label)
		}
	}
	return root, servers, nil
}

func jsonObject(raw []byte) (map[string]json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, errors.New("JSON 格式有误")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if start, _ := decoder.Token(); start != json.Delim('{') {
		return nil, errors.New("需要 JSON 对象")
	}
	if err := rejectDuplicateJSONKeys(decoder, '{'); err != nil {
		return nil, err
	}
	var result map[string]json.RawMessage
	err := json.Unmarshal(raw, &result)
	return result, err
}

// The caller has already verified the JSON syntax and consumed the opener.
func rejectDuplicateJSONKeys(decoder *json.Decoder, opener json.Delim) error {
	var keys map[string]struct{}
	if opener == '{' {
		keys = make(map[string]struct{})
	}
	for decoder.More() {
		if opener == '{' {
			token, _ := decoder.Token()
			key := token.(string)
			if _, exists := keys[key]; exists {
				return errors.New("JSON 对象含有重复键")
			}
			keys[key] = struct{}{}
		}
		token, _ := decoder.Token()
		if token == json.Delim('{') || token == json.Delim('[') {
			if err := rejectDuplicateJSONKeys(decoder, token.(json.Delim)); err != nil {
				return err
			}
		}
	}
	_, _ = decoder.Token()
	return nil
}

func inspectEntry(client MCPClient, raw []byte) (entry mcpEntry, configured bool, err error) {
	switch client {
	case Antigravity, ClaudeCode, GeminiCLI, Cursor:
		label := jsonMCPLabel(client)
		_, servers, err := parseJSONMCPServers(label, raw)
		if err != nil {
			return entry, false, err
		}
		if value, ok := servers["banyan"]; ok {
			var decoded *mcpEntry
			if err := json.Unmarshal(value, &decoded); err != nil || decoded == nil {
				return entry, true, fmt.Errorf("%s 的 Banyan 条目格式有误", label)
			}
			return *decoded, true, nil
		}
		return entry, false, nil
	case Codex:
		doc, err := parseTOML(raw)
		if err != nil {
			return entry, false, err
		}
		return doc.entry()
	default:
		return entry, false, errors.New("无法识别接入工具")
	}
}

func MCPConfigSnippet(client MCPClient, core, exe string) (string, error) {
	entry := entryFor(core, exe)
	switch client {
	case Antigravity, ClaudeCode, GeminiCLI, Cursor:
		raw, err := json.MarshalIndent(map[string]any{"mcpServers": map[string]mcpEntry{"banyan": entry}}, "", "  ")
		return string(raw) + "\n", err
	case Codex:
		return "[mcp_servers.banyan]\n" + tomlEntry(entry, "\n"), nil
	default:
		return "", errors.New("无法识别接入工具")
	}
}

var installMCPMu sync.Mutex

func InstallMCP(client MCPClient, targetPath, coreConfigPath, exePath string) (MCPInstallResult, error) {
	installMCPMu.Lock()
	defer installMCPMu.Unlock()
	result, err := installMCP(client, targetPath, coreConfigPath, exePath)
	if err != nil {
		return result, fmt.Errorf("无法写入接入配置：%w", err)
	}
	return result, nil
}

func installMCP(client MCPClient, target, core, exe string) (MCPInstallResult, error) {
	var result MCPInstallResult
	label := jsonMCPLabel(client)
	if label == "" && client != Codex {
		return result, errors.New("无法识别接入工具")
	}
	if target == "" {
		target = defaultMCPPath(client)
	}
	if target == "" || core == "" || exe == "" {
		return result, errors.New("配置文件或程序路径为空")
	}
	var err error
	target, err = filepath.Abs(target)
	if err != nil {
		return result, err
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	} else if _, statErr := os.Lstat(target); statErr == nil {
		return result, fmt.Errorf("无法解析目标路径：%w", err)
	}
	core, err = filepath.Abs(core)
	if err != nil {
		return result, err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return result, err
	}
	backup := target + ".banyan.bak"
	if equalPath(target, core) || equalPath(target, exe) ||
		equalPath(target, filepath.Join(filepath.Dir(core), "desktop.json")) ||
		equalPath(backup, core) || equalPath(backup, exe) ||
		equalPath(backup, filepath.Join(filepath.Dir(core), "desktop.json")) {
		return result, errors.New("请选择接入工具自己的配置文件")
	}
	result.Path = target
	old, err := os.ReadFile(target)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	input := old
	if !exists && label != "" {
		input = []byte("{}")
	}
	entry := entryFor(core, exe)
	var updated []byte
	switch client {
	case Antigravity, ClaudeCode, GeminiCLI, Cursor:
		root, servers, err := parseJSONMCPServers(label, input)
		if err != nil {
			return result, err
		}
		servers["banyan"], _ = json.Marshal(entry)
		root["mcpServers"], _ = json.Marshal(servers)
		updated, _ = json.MarshalIndent(root, "", "  ")
		updated = append(updated, '\n')
	case Codex:
		doc, err := parseTOML(input)
		if err != nil {
			return result, err
		}
		updated, err = doc.merge(entry)
		if err != nil {
			return result, err
		}
	}
	temp, err := stage(target, updated)
	if err != nil {
		return result, err
	}
	defer os.Remove(temp)
	staged, err := os.ReadFile(temp)
	if err != nil {
		return result, err
	}
	installed, ok, err := inspectEntry(client, staged)
	if err != nil || !ok || installed.Command != entry.Command || strings.Join(installed.Args, "\x00") != strings.Join(entry.Args, "\x00") {
		return result, errors.Join(errors.New("临时配置校验失败，原文件已保留"), err)
	}
	current, err := os.ReadFile(target)
	if exists && (err != nil || !bytes.Equal(current, old)) || !exists && !errors.Is(err, os.ErrNotExist) {
		return result, errors.New("配置文件已在其他程序中更改，请重试")
	}
	if exists {
		if err := replaceFile(backup, old); err != nil {
			return result, fmt.Errorf("备份失败：%w", err)
		}
		result.BackupPath = backup
	}
	return result, os.Rename(temp, target)
}

func TestMCPConnection(ctx context.Context, exePath, coreConfigPath string) (MCPTestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	result := MCPTestResult{Stage: MCPStart}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	cmd, err := procutil.Command(exePath, "--mcp", "--config", coreConfigPath)
	if err != nil {
		return result, err
	}
	hideConsole(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return result, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return result, err
	}
	defer stdout.Close()
	process, err := procutil.Start(cmd)
	if err != nil {
		return result, err
	}
	stop := context.AfterFunc(ctx, process.Kill)
	defer func() {
		stop()
		process.Kill()
		_ = process.Wait()
	}()
	encoder := json.NewEncoder(stdin)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	exchange := func(id, method string, params any, reply any) error {
		request := map[string]any{"jsonrpc": "2.0", "method": method}
		if id != "" {
			request["id"] = id
		}
		if params != nil {
			request["params"] = params
		}
		if err := encoder.Encode(request); err != nil {
			return errors.Join(errors.New("无法向 MCP 进程发送请求"), ctx.Err())
		}
		if id == "" {
			return nil
		}
		for scanner.Scan() {
			var response protocol.RPCMessage
			if json.Unmarshal(scanner.Bytes(), &response) != nil || response.JSONRPC != "2.0" {
				return errors.New("MCP 进程返回了无效消息")
			}
			if string(response.ID) != fmt.Sprintf("%q", id) {
				continue
			}
			if response.Error != nil {
				return errors.New("MCP 进程拒绝了请求")
			}
			if len(response.Result) == 0 || json.Unmarshal(response.Result, reply) != nil {
				return errors.New("MCP 进程返回了无效结果")
			}
			return nil
		}
		if ctx.Err() != nil {
			return errors.New("MCP 请求超时或已取消")
		}
		return errors.New("MCP 进程未返回响应，请检查 Banyan 配置")
	}
	result.Stage = MCPInitialize
	var initialized struct {
		Version string `json:"protocolVersion"`
	}
	err = exchange("1", "initialize", map[string]any{
		"protocolVersion": protocol.MCPVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "Banyan", "version": "1"},
	}, &initialized)
	if err != nil {
		return result, err
	}
	if initialized.Version != protocol.MCPVersion {
		return result, errors.New("MCP 进程返回了不兼容的协议版本")
	}
	if err := exchange("", "notifications/initialized", nil, nil); err != nil {
		return result, err
	}
	result.Stage = MCPConnect
	var response struct {
		IsError bool `json:"isError"`
		Content []protocol.MCPContent
	}
	if err := exchange("2", "tools/call", map[string]string{"name": "cluster_status"}, &response); err != nil {
		return result, err
	}
	if response.IsError {
		return result, errors.New("请检查主机地址、网络及配对凭据")
	}
	for _, item := range response.Content {
		var status struct {
			Nodes json.RawMessage
		}
		if item.Type != "text" || json.Unmarshal([]byte(item.Text), &status) != nil || status.Nodes == nil {
			continue
		}
		var nodes []protocol.NodeInfo
		if json.Unmarshal(status.Nodes, &nodes) != nil {
			continue
		}
		for _, node := range nodes {
			if node.Online {
				result.OnlineNodes++
			}
		}
		result.Stage = MCPReady
		return result, nil
	}
	return result, errors.New("主机状态缺少有效的设备列表")
}
