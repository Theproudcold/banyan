package ui

import (
	"cmp"
	"fmt"
	"maps"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
)

type integrationsView struct {
	started, applying bool
	doctorExpanded    bool
	toggles           map[string]bool
	paths             map[host.MCPClient]*integrationPath
}

type integrationPath struct {
	value, observed          string
	expanded, needsAttention bool
}

func (a *App) plugins(c *native.Context, snap state.AppSnapshot) {
	heading(c, "插件与接入")
	a.pluginSettings(c, snap)
	subheading(c, "接入其他工具")
	width, _ := c.Size()
	columns := 1
	if width >= 980 {
		columns = 2
	}
	native.Grid(c).FillWidth().Columns(columns).Gap(theme.Space3).Children(func() {
		a.integrationCard(c.Key(host.Antigravity), snap, host.Antigravity, "Antigravity", "json", iconPlugin)
		a.integrationCard(c.Key(host.Codex), snap, host.Codex, "Codex", "toml", iconCodex)
		a.integrationCard(c.Key(host.ClaudeCode), snap, host.ClaudeCode, "Claude Code", "json", iconCodex)
		a.integrationCard(c.Key(host.GeminiCLI), snap, host.GeminiCLI, "Gemini CLI", "json", iconCodex)
		a.integrationCard(c.Key(host.Cursor), snap, host.Cursor, "Cursor", "json", iconPlugin)
	})
}

func toolStatus(status host.ToolHealth) (string, tone) {
	switch status {
	case host.ToolReady:
		return "可用", good
	case host.ToolMissing:
		return "未找到", neutral
	case host.ToolError:
		return "未就绪", caution
	default:
		return "待检查", neutral
	}
}

func (a *App) pluginSettings(c *native.Context, snap state.AppSnapshot) {
	view := &a.integrations
	if view.applying && !snap.Busy {
		view.applying = false
		if !snap.Notice.Error {
			view.toggles = nil
		}
	}
	card(c.Key("local-plugins")).FillWidth().Children(func() {
		subheading(c, "本机插件")
		if !snap.Runtime.WorkerRunning {
			muted(c, "本机执行未启动。启动后可更改插件开关。")
		}
		if view.toggles == nil {
			view.toggles = make(map[string]bool)
		}
		tools := make(map[string]host.ToolHealth, len(snap.Doctor.Tools))
		ready := 0
		for _, tool := range snap.Doctor.Tools {
			tools[tool.Name] = tool.Status
			if tool.Status == host.ToolReady {
				ready++
			}
		}
		for _, plugin := range snap.Plugins {
			native.Row(c.Key(plugin.Name)).FillWidth().Gap(theme.Space3).AlignItems(native.Center).
				Padding(theme.Space2, theme.Space3).Background(theme.SurfaceHover).Radius(theme.Control).Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Gap(theme.Space1).Children(func() {
					text(c, cmp.Or(plugin.Label, plugin.Name)).FontWeight(600)
					if plugin.Description != "" {
						muted(c, plugin.Description)
					}
					if len(plugin.Tools) > 0 {
						native.Row(c).Gap(theme.Space1).Wrap().Children(func() {
							for _, tool := range plugin.Tools {
								label, colors := toolStatus(tools[tool])
								statusPill(c, tool+" · "+label, colors)
							}
						})
					}
				})
				enabled, edited := view.toggles[plugin.Name]
				if !edited {
					enabled = plugin.Enabled
				}
				disabled := snap.Busy || !snap.Runtime.WorkerRunning
				if native.Switch(c, &enabled).Label("启用" + cmp.Or(plugin.Label, plugin.Name)).Disabled(disabled).Changed() {
					if enabled == plugin.Enabled {
						delete(view.toggles, plugin.Name)
					} else {
						view.toggles[plugin.Name] = enabled
					}
				}
			})
		}
		if len(view.toggles) > 0 {
			native.Row(c.Key("plugin-changes")).FillWidth().Gap(theme.Space2).Wrap().AlignItems(native.Center).
				Padding(theme.Space2, theme.Space3).Background(theme.SageTint).Radius(theme.Control).Children(func() {
				text(c, fmt.Sprintf("已修改 %d 项插件", len(view.toggles))).TextColor(theme.Trunk).Grow(1)
				if view.applying {
					busyLine(c, "正在重载…")
				}
				if secondary(c, "还原", snap.Busy) {
					view.toggles = nil
				}
				if primary(c, "应用并重载", snap.Busy || !snap.Runtime.WorkerRunning) {
					enabled := maps.Clone(view.toggles)
					save := func() {
						view.applying = true
						a.store.ApplyPlugins(enabled)
					}
					local, _ := snap.LocalNode()
					if local.Metrics.ActiveJobs > 0 || local.Metrics.GUIBusy {
						a.confirm("重载本机节点", "正在本机执行的任务会收到取消请求。", "应用并重载", save)
					} else {
						save()
					}
				}
			})
		}
		native.Box(c).FillWidth().Height(1).Background(theme.Line)
		native.Row(c.Key("doctor-actions")).Gap(theme.Space2).Wrap().AlignItems(native.Start).Children(func() {
			native.Column(c).Grow(1).MinWidth(235).Children(func() {
				label := fmt.Sprintf("运行环境详情 · %d/%d 就绪", ready, len(snap.Doctor.Tools))
				native.Collapsible(c.Key("doctor"), label, &view.doctorExpanded, func() {
					native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
						for _, tool := range snap.Doctor.Tools {
							native.Row(c.Key(tool.Name)).Gap(theme.Space3).Wrap().AlignItems(native.Center).Children(func() {
								text(c, tool.Name).Font(theme.Mono).Width(72)
								label, colors := toolStatus(tool.Status)
								statusPill(c, label, colors)
								muted(c, tool.Detail)
							})
						}
						if len(snap.Doctor.Agents) > 0 {
							text(c, "Agent").FontWeight(600)
						}
						for _, agent := range snap.Doctor.Agents {
							native.Row(c.Key("agent:" + agent.Name)).Gap(theme.Space3).Wrap().AlignItems(native.Center).Children(func() {
								text(c, agent.Name).Font(theme.Mono).Width(72)
								switch agent.Status {
								case protocol.AgentReady:
									statusPill(c, "可用", good)
								case protocol.AgentDegraded:
									statusPill(c, "未就绪", caution)
								default:
									statusPill(c, "未找到", neutral)
								}
								auth := "认证状态未知"
								switch agent.AuthStatus {
								case protocol.AuthAuthenticated:
									auth = "已检测到凭据"
								case protocol.AuthUnauthenticated:
									auth = "尚未认证"
								}
								detail := cmp.Or(agent.Detail, auth)
								if agent.Detail != "" && agent.Detail != auth && agent.AuthStatus != protocol.AuthUnknown {
									detail += " · " + auth
								}
								muted(c, detail)
							})
						}
					})
				})
			})
			if snap.DoctorBusy {
				native.Spinner(c).Size(16, 16).MarginTop(9).TextColor(theme.Forest).Label("正在检查运行环境")
			}
			if action(c, "重新检查", iconRefresh, false, snap.DoctorBusy) {
				a.store.CheckDoctor()
			}
		})
	})
}

func (a *App) integrationCard(c *native.Context, snap state.AppSnapshot, client host.MCPClient, label, extension string, icon *native.SVG) {
	entry := snap.MCP[client]
	if a.integrations.paths == nil {
		a.integrations.paths = make(map[host.MCPClient]*integrationPath)
	}
	needsAttention := !entry.Busy && (entry.Error != "" || !entry.Exists)
	path := a.integrations.paths[client]
	if path == nil {
		path = &integrationPath{value: entry.Path, observed: entry.Path}
		a.integrations.paths[client] = path
	}
	if path.observed != entry.Path {
		path.value, path.observed = entry.Path, entry.Path
	}
	if needsAttention && !path.needsAttention {
		path.expanded = true
	}
	path.needsAttention = needsAttention
	card(c).FillWidth().MinWidth(0).Children(func() {
		target := strings.TrimSpace(path.value)
		installed := entry.Matches && target == entry.Path
		copyID := "mcp-copy-" + string(client)
		native.Row(c).AlignItems(native.Center).Gap(theme.Space2).Wrap().Children(func() {
			native.Icon(c, icon).Size(16, 16).TextColor(theme.Forest)
			subheading(c, label).Grow(1)
			switch {
			case entry.Busy:
				native.Spinner(c).Size(16, 16).TextColor(theme.Forest).Label("正在处理")
			case target != entry.Path:
				statusPill(c, "路径待更新", caution)
			case entry.Error != "":
				statusPill(c, "配置读取失败", bad)
			case installed:
				statusPill(c, "已接入", good)
			case entry.Configured:
				statusPill(c, "路径待更新", caution)
			case entry.Exists:
				statusPill(c, "尚未接入", neutral)
			default:
				statusPill(c, "配置文件尚未创建", neutral)
			}
		})
		native.Collapsible(c, "配置文件路径", &path.expanded, func() {
			native.TextInput(c, &path.value).Label(label + " 配置文件路径").Placeholder("输入配置文件的完整路径").
				FillWidth().MinHeight(36).Disabled(entry.Busy)
		})
		native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
			if installed {
				if primary(c, "测试连接", entry.Busy) {
					a.store.TestMCP(client, target)
				}
			} else if primary(c, "一键备份并写入", entry.Busy || target == "") {
				a.store.InstallMCP(client, target)
			}
			more := "更多"
			if a.copiedRecently(c, copyID) {
				more = "已复制"
			}
			native.PopoverMenuButton(c.Key("integration-more"), more, func(menu *native.Menu) {
				if menu.Item("选择配置文件").Disabled(entry.Busy || a.picking).Chosen() {
					a.pickPath("选择 "+label+" 配置文件", target, false, []mygo.FileFilter{
						{Name: label + " 配置文件", Extensions: []string{extension}},
					}, func(selected string) {
						path.value, path.expanded = selected, true
						a.store.ChooseMCPPath(client, selected)
					})
				}
				if menu.Item("复制配置片段").Disabled(entry.Snippet == "").Chosen() {
					a.copyText(c, copyID, entry.Snippet, "接入配置已复制")
				}
			}).MinHeight(36)
		})
		if target == entry.Path {
			banner(c, entry.Error, caution)
			if entry.Install.BackupPath != "" {
				muted(c, "备份文件  "+entry.Install.BackupPath).Font(theme.Mono).Selectable()
			}
			if entry.InstallError != "" {
				banner(c, entry.InstallError, bad)
			} else if entry.Install.Path != "" {
				banner(c, "接入配置已写入", good)
			}
		}
		if target == entry.Path && (entry.Test.Stage != "" || entry.TestError != "") {
			if entry.TestError != "" {
				message := entry.TestError
				if entry.Test.Stage != "" {
					message = entry.Test.Stage + "：" + message
				}
				banner(c, message, bad)
			} else {
				banner(c, fmt.Sprintf("已连通 · %d 台设备在线", entry.Test.OnlineNodes), good)
			}
		}
	})
}
