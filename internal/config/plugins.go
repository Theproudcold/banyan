package config

import (
	"maps"
	"slices"

	"banyan/internal/protocol"
)

// Clone copies a plugin configuration and its mutable fields.
func (plugin PluginConfig) Clone() PluginConfig {
	plugin.Args = slices.Clone(plugin.Args)
	plugin.Env = maps.Clone(plugin.Env)
	plugin.Capabilities = slices.Clone(plugin.Capabilities)
	return plugin
}

func windowsRunnerPlugins() []PluginConfig {
	return []PluginConfig{
		{Name: "playwright", Command: "npx", Args: []string{"-y", "@playwright/mcp@latest", "--browser", "msedge"}, Capabilities: []string{"browser"}, GUIExclusive: true, TimeoutSec: 120, Description: "Playwright browser automation"},
		{Name: "chrome-devtools", Command: "npx", Args: []string{"-y", "chrome-devtools-mcp@latest"}, Capabilities: []string{"browser", "chrome-devtools"}, GUIExclusive: true, TimeoutSec: 120, Description: "Chrome DevTools browser debugging and automation"},
		{Name: "windows-gui", Command: "uvx", Args: []string{"windows-mcp", "serve", "--transport", "stdio"}, Capabilities: []string{"desktop"}, GUIExclusive: true, TimeoutSec: 120, Description: "Windows desktop automation"},
		{Name: "mobile-adb", Command: "npx", Args: []string{"-y", "@mobilenext/mobile-mcp@latest"}, Capabilities: []string{"mobile"}, GUIExclusive: true, TimeoutSec: 120, Description: "Mobile device automation"},
		{Name: "ego-lite", Command: "@self", Args: []string{"plugin", "ego-lite"}, Capabilities: []string{"browser", "ego-lite"}, GUIExclusive: true, TimeoutSec: 120, Description: "Ego Lite browser automation via ego-browser"},
	}
}

func linuxServerPlugins() []PluginConfig {
	return []PluginConfig{
		{Name: "docker", Command: "docker", Args: []string{"mcp", "gateway", "run"}, Capabilities: []string{"docker"}, TimeoutSec: 120, Description: "Docker MCP gateway"},
		{Name: "chrome-devtools", Command: "npx", Args: []string{"-y", "chrome-devtools-mcp@latest", "--headless"}, Capabilities: []string{"chrome-devtools"}, TimeoutSec: 120, Description: "Chrome DevTools headless browser debugging and automation"},
	}
}

// PresetPlugins returns the disabled presets that may be added through node settings.
func PresetPlugins(goos string) []PluginConfig {
	var plugins []PluginConfig
	for _, plugin := range slices.Concat(windowsRunnerPlugins(), linuxServerPlugins()) {
		if plugin.Name == "ego-lite" || plugin.Name == "windows-gui" && goos != "windows" {
			continue
		}
		if slices.ContainsFunc(plugins, func(existing PluginConfig) bool { return existing.Name == plugin.Name }) {
			continue
		}
		if plugin.Name == "playwright" && goos != "windows" {
			plugin.Args = []string{"-y", "@playwright/mcp@latest"}
		} else if plugin.Name == "chrome-devtools" && goos != "windows" {
			for _, headless := range linuxServerPlugins() {
				if headless.Name == "chrome-devtools" {
					plugin = headless
					break
				}
			}
		}
		plugins = append(plugins, plugin)
	}
	return plugins
}

type PluginMetadata struct {
	Label, Description string
	Tools              []string
}

var standardPlugins = map[string]PluginMetadata{
	"playwright":      {Label: "浏览器", Description: "通过 Playwright 操作浏览器", Tools: []string{"npx"}},
	"chrome-devtools": {Label: "Chrome DevTools", Description: "通过 Chrome DevTools 调试和操作 Chrome", Tools: []string{"npx"}},
	"windows-gui":     {Label: "Windows 桌面", Description: "操作交互桌面上的应用", Tools: []string{"uvx"}},
	"mobile-adb":      {Label: "手机", Description: "操作通过 ADB 连接的手机", Tools: []string{"npx", "adb"}},
	"docker":          {Label: "Docker 网关", Description: "接入 Docker MCP 工具", Tools: []string{"docker"}},
	"ego-lite":        {Label: "Ego 浏览器", Description: "通过 Ego 操作浏览器", Tools: []string{"ego-browser"}},
}

func StandardPluginMetadata(name string) (PluginMetadata, bool) {
	metadata, ok := standardPlugins[name]
	metadata.Tools = slices.Clone(metadata.Tools)
	return metadata, ok
}

// ListPluginSettings lists presets first, then any additional configured plugins.
func ListPluginSettings(goos string, configured []PluginConfig) []protocol.NodePluginSetting {
	current := make(map[string]PluginConfig, len(configured))
	for _, plugin := range configured {
		current[plugin.Name] = plugin
	}
	var result []protocol.NodePluginSetting
	add := func(plugin PluginConfig) {
		_, installed := current[plugin.Name]
		metadata, known := StandardPluginMetadata(plugin.Name)
		if !known {
			metadata.Label, metadata.Description = plugin.Name, plugin.Description
			if plugin.Command != "" && plugin.Command != "@self" {
				metadata.Tools = []string{plugin.Command}
			}
		}
		result = append(result, protocol.NodePluginSetting{
			Installed: installed,
			Name:      plugin.Name, Label: metadata.Label, Description: metadata.Description,
			Capabilities: slices.Clone(plugin.Capabilities), Tools: metadata.Tools,
			Enabled: plugin.Enabled, GUIExclusive: plugin.GUIExclusive,
		})
		delete(current, plugin.Name)
	}
	for _, plugin := range PresetPlugins(goos) {
		if existing, ok := current[plugin.Name]; ok {
			plugin = existing
		}
		add(plugin)
	}
	for _, plugin := range configured {
		if existing, ok := current[plugin.Name]; ok {
			add(existing)
		}
	}
	return result
}
