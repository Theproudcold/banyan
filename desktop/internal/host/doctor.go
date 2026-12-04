package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"banyan/internal/config"
	"banyan/internal/procutil"
)

type PluginState struct {
	Name, Label, Description string
	Tools                    []string
	Enabled                  bool
}

var standardPlugins = map[string]PluginState{
	"playwright":  {Label: "浏览器", Description: "通过 Playwright 操作浏览器", Tools: []string{"npx"}},
	"windows-gui": {Label: "Windows 桌面", Description: "操作交互桌面上的应用", Tools: []string{"uvx"}},
	"mobile-adb":  {Label: "手机", Description: "操作通过 ADB 连接的手机", Tools: []string{"npx", "adb"}},
	"docker":      {Label: "Docker 网关", Description: "接入 Docker MCP 工具", Tools: []string{"docker"}},
	"ego-lite":    {Label: "Ego 浏览器", Description: "通过 Ego 操作浏览器", Tools: []string{"ego-browser"}},
}

func presetPlugins() []config.PluginConfig {
	windows, _ := config.GeneratePreset("win-runner", nil, "", "")
	server, _ := config.GeneratePreset("linux-server", nil, "", "")
	var plugins []config.PluginConfig
	for _, plugin := range windows.Plugins {
		if plugin.Name == "ego-lite" || plugin.Name == "windows-gui" && runtime.GOOS != "windows" {
			continue
		}
		// The Windows preset pins Edge. Other systems use Playwright's default.
		if plugin.Name == "playwright" && runtime.GOOS != "windows" {
			plugin.Args = []string{"-y", "@playwright/mcp@latest"}
		}
		plugins = append(plugins, plugin)
	}
	return append(plugins, server.Plugins...)
}

func ListLocalPlugins(cfg config.Config) []PluginState {
	current := make(map[string]config.PluginConfig, len(cfg.Plugins))
	for _, plugin := range cfg.Plugins {
		current[plugin.Name] = plugin
	}
	var result []PluginState
	add := func(plugin config.PluginConfig) {
		entry, known := standardPlugins[plugin.Name]
		if !known {
			entry = PluginState{Label: plugin.Name, Description: plugin.Description}
			if plugin.Command != "" && plugin.Command != "@self" {
				entry.Tools = []string{plugin.Command}
			}
		}
		entry.Name, entry.Enabled = plugin.Name, plugin.Enabled
		entry.Tools = append([]string(nil), entry.Tools...)
		result = append(result, entry)
	}
	for _, plugin := range presetPlugins() {
		if existing, ok := current[plugin.Name]; ok {
			plugin = existing
		}
		add(plugin)
		delete(current, plugin.Name)
	}
	for _, plugin := range cfg.Plugins {
		if existing, ok := current[plugin.Name]; ok {
			add(existing)
			delete(current, plugin.Name)
		}
	}
	return result
}

type ToolHealth string

const (
	ToolReady   ToolHealth = "ready"
	ToolMissing ToolHealth = "missing"
	ToolError   ToolHealth = "error"
)

type ToolState struct {
	Name                     string
	Status                   ToolHealth
	Detail                   string
	Authorized, Unauthorized int
}

type DoctorReport struct {
	Tools []ToolState
}

type probeCommand func(context.Context, string, ...string) (string, error)

func CheckEnvironment(ctx context.Context) DoctorReport {
	return checkEnvironment(ctx, runProbe)
}

func runProbe(ctx context.Context, name string, args ...string) (string, error) {
	cmd, err := procutil.Command(name, args...)
	if err != nil {
		return "", err
	}
	hideConsole(cmd)
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err = procutil.Run(ctx, cmd)
	return output.String(), err
}

func checkEnvironment(ctx context.Context, run probeCommand) DoctorReport {
	names := []string{"npx", "uvx", "adb", "docker", "codex"}
	report := DoctorReport{Tools: make([]ToolState, len(names))}
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() { report.Tools[i] = checkTool(ctx, run, name) })
	}
	wg.Wait()
	return report
}

func checkTool(ctx context.Context, run probeCommand, name string) ToolState {
	call := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return run(ctx, name, args...)
	}
	state := ToolState{Name: name, Status: ToolReady, Detail: "命令可用"}
	version := "--version"
	if name == "adb" {
		version = "version"
	}
	if _, err := call(version); err != nil {
		state.Status, state.Detail = ToolError, "已找到命令，运行失败"
		switch {
		case errors.Is(err, exec.ErrNotFound), errors.Is(err, exec.ErrDot):
			state.Status, state.Detail = ToolMissing, "在 PATH 中找不到命令"
		case errors.Is(err, context.DeadlineExceeded):
			state.Detail = "命令运行超时"
		case errors.Is(err, context.Canceled):
			state.Detail = "检查已取消"
		}
		return state
	}
	switch name {
	case "adb":
		output, err := call("devices")
		state.Authorized, state.Unauthorized = adbDevices(output)
		if err != nil {
			state.Status, state.Detail = ToolError, "ADB 可用，无法获取设备列表"
		} else if state.Authorized > 0 {
			state.Detail = fmt.Sprintf("%d 台设备已授权", state.Authorized)
			if state.Unauthorized > 0 {
				state.Detail += fmt.Sprintf("，%d 台待授权", state.Unauthorized)
			}
		} else if state.Unauthorized > 0 {
			state.Status, state.Detail = ToolError, fmt.Sprintf("%d 台设备待授权，请在手机上确认", state.Unauthorized)
		} else {
			state.Status, state.Detail = ToolError, "没有可用的设备"
		}
	case "docker":
		if _, err := call("info"); err != nil {
			state.Status, state.Detail = ToolError, "Docker 命令可用，守护进程未运行或无法连接"
		} else {
			state.Detail = "Docker 命令和守护进程均可用"
		}
	}
	return state
}

func adbDevices(output string) (authorized, unauthorized int) {
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[1] {
		case "device":
			authorized++
		case "unauthorized":
			unauthorized++
		}
	}
	return
}
