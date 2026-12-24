package ui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

type integrationsView struct {
	started, applying bool
	doctorExpanded    bool
	toggles           map[string]bool
	paths             map[host.MCPClient]*integrationPath
	expanded          host.MCPClient
	moreExpanded      bool
	genericExpanded   bool
	genericPane       codePane
}

type integrationPath struct {
	value, observed string
	manualTab       int
	snippetPane     codePane
}

func (a *App) plugins(c *native.Context, snap state.AppSnapshot) {
	heading(c, "插件与接入")
	a.pluginSettings(c, snap)
	if !snap.WorkerOnly {
		a.mcpIntegrations(c, snap)
	}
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
			insetRow(c.Key("worker-stopped-hint")).Padding(theme.Space2, theme.Space3).Children(func() {
				muted(c, "本机执行未启动，启动后可调整插件开关。").Grow(1).MinWidth(0)
				if snap.Runtime.Mode != "" && secondary(c, "启动本机执行", snap.Busy) {
					a.store.SetLocalWorkerEnabled(true)
				}
			})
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
			insetRow(c.Key(plugin.Name)).Children(func() {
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
				Padding(theme.Space2, theme.Space3).Background(paletteOf(c).SageTint).Radius(theme.Control).Children(func() {
				text(c, fmt.Sprintf("已修改 %d 项插件", len(view.toggles))).TextColor(paletteOf(c).Trunk).Grow(1)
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
		native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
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
				native.Spinner(c).Size(16, 16).MarginTop(9).TextColor(paletteOf(c).Forest).Label("正在检查运行环境")
			}
			if action(c, "重新检查", iconRefresh, false, snap.DoctorBusy) {
				a.store.CheckDoctor()
			}
		})
	})
}

type mcpIntegration struct {
	client           host.MCPClient
	label, extension string
	icon             *native.SVG
}

var mcpIntegrations = []mcpIntegration{
	{host.Antigravity, "Antigravity", "json", iconOrbit},
	{host.Codex, "Codex", "toml", iconCodex},
	{host.ClaudeCode, "Claude Code", "json", iconTerminal},
	{host.GeminiCLI, "Gemini CLI", "json", iconSparkle},
	{host.Cursor, "Cursor", "json", iconCursor},
}

var mcpDetailsTransition = native.ElementTransition{
	Duration: 140 * time.Millisecond,
	Ease:     native.EaseOut,
	Enter:    &native.Motion{Collapse: true},
}

func mcpPriority(entry state.MCPState) int {
	switch {
	case entry.Configured && !entry.Matches:
		return 0
	case entry.Error != "":
		return 1
	case entry.Matches:
		return 2
	case entry.Detected:
		return 3
	default:
		return 4
	}
}

func (a *App) mcpIntegrations(c *native.Context, snap state.AppSnapshot) {
	view := &a.integrations
	main, undetected := make([]mcpIntegration, 0, len(mcpIntegrations)), []mcpIntegration{}
	outdated, installed := 0, 0
	canUpdate, anyBusy := false, false
	for _, tool := range mcpIntegrations {
		entry := snap.MCP[tool.client]
		anyBusy = anyBusy || entry.Busy
		priority := mcpPriority(entry)
		if priority == 0 {
			outdated++
			canUpdate = canUpdate || !entry.Busy
		}
		if entry.Matches {
			installed++
		}
		if priority == 4 {
			undetected = append(undetected, tool)
		} else {
			main = append(main, tool)
		}
	}
	slices.SortStableFunc(main, func(left, right mcpIntegration) int {
		return cmp.Compare(mcpPriority(snap.MCP[left.client]), mcpPriority(snap.MCP[right.client]))
	})
	if len(main) == 0 {
		main, undetected = undetected, nil
	}

	card(c.Key("mcp-integrations")).FillWidth().Children(func() {
		channel := snap.MCPChannel
		native.Row(c.Key("mcp-toolbar")).FillWidth().Justify(native.SpaceBetween).AlignItems(native.Center).
			Gap(theme.Space2).Wrap().Children(func() {
			native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
				subheading(c, "AI 客户端接入")
				switch {
				case outdated > 0:
					statusPill(c, fmt.Sprintf("%d 项需更新", outdated), caution)
				case installed > 0:
					statusPill(c, fmt.Sprintf("已接入 %d/%d", installed, len(mcpIntegrations)), good)
				default:
					statusPill(c, "尚未接入", neutral)
				}
			})
			native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
				if outdated >= 2 && primary(c.Key("update-all"), "全部更新", !canUpdate) {
					a.store.InstallAllOutdatedMCP()
				}
				if channel.Busy {
					native.Spinner(c).Size(16, 16).Shrink(0).TextColor(paletteOf(c).Forest).Label("正在测试 MCP")
				}
				if action(c.Key("test-channel"), "测试 MCP", iconPlay, false, channel.Busy) {
					a.store.TestMCPChannel()
				}
				if action(c.Key("refresh-clients"), "刷新", iconRefresh, false, anyBusy) {
					a.store.RefreshMCP()
				}
				if ghostAction(c.Key("generic-config-toggle"), "通用配置") {
					view.genericExpanded = !view.genericExpanded
					c.Invalidate()
				}
			})
		})
		if channel.Error != "" {
			message := channel.Error
			if channel.Test.Stage != "" {
				message = channel.Test.Stage + "：" + message
			}
			banner(c.Key("mcp-channel-result"), message, bad)
		} else if channel.Test.Stage == host.MCPReady {
			banner(c.Key("mcp-channel-result"), fmt.Sprintf("MCP 通道已连通 · %d 台设备在线", channel.Test.OnlineNodes), good)
		} else if channel.Test.Stage != "" {
			banner(c.Key("mcp-channel-result"), channel.Test.Stage, bad)
		}
		if view.genericExpanded {
			a.genericMCPPanel(c, channel)
		}
		a.mcpRows(c.Key("detected-clients"), snap, main)
		if len(undetected) > 0 {
			native.Divider(c).Background(paletteOf(c).Line)
			native.Collapsible(c.Key("more-mcp-clients"), fmt.Sprintf("更多支持的工具（%d）", len(undetected)), &view.moreExpanded, func() {
				a.mcpRows(c.Key("undetected-clients"), snap, undetected)
			})
		}
	})
}

func (a *App) genericMCPPanel(c *native.Context, channel state.MCPChannelState) {
	native.Column(c.Key("generic-mcp")).FillWidth().MinWidth(0).Gap(theme.Space2).
		Transition(mcpDetailsTransition).Children(func() {
		muted(c, "适用于 Windsurf、Cline、Cherry Studio 等支持 MCP Stdio 的客户端")
		if channel.Snippet == "" {
			return
		}
		args, _ := json.Marshal(channel.Args)
		native.Row(c).FillWidth().Gap(theme.Space3).Wrap().Children(func() {
			a.mcpCopyValue(c.Key("generic-command"), "Command", channel.Command)
			a.mcpCopyValue(c.Key("generic-args"), "Args", string(args))
		})
		a.codeBlock(c, &a.integrations.genericPane, channel.Snippet, codeBlockOptions{
			Title: "通用 MCP 配置", Badge: "json", Icon: iconCodex,
			Language: editor.LanguageFor("config.json"), MaxHeight: 220,
			CopyID: "mcp-generic-copy", CopyLabel: "复制配置", CopyToast: "通用 MCP 配置已复制",
		})
	})
}

func (a *App) mcpCopyValue(c *native.Context, label, value string) {
	id := "mcp-generic-copy-" + label
	native.Row(c).Grow(1).MinWidth(180).Gap(theme.Space1).AlignItems(native.Center).Children(func() {
		text(c, label).FontSize(12).FontWeight(600).Shrink(0)
		muted(c, value).Font(theme.Mono).FontSize(12).MaxLines(1).Grow(1).MinWidth(0).Selectable()
		copyLabel, _ := a.copyFeedback(c, id, "复制 "+label)
		if ghostAction(c.Key(id), copyLabel) {
			a.copyText(c, id, value, label+" 已复制")
		}
	})
}

func (a *App) mcpRows(c *native.Context, snap state.AppSnapshot, tools []mcpIntegration) {
	native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
		for _, tool := range tools {
			a.mcpRow(c.Key(tool.client), tool, snap.MCP[tool.client])
		}
	})
}

func (a *App) mcpRow(c *native.Context, tool mcpIntegration, entry state.MCPState) {
	view := &a.integrations
	if view.paths == nil {
		view.paths = make(map[host.MCPClient]*integrationPath)
	}
	path := view.paths[tool.client]
	if path == nil {
		path = &integrationPath{value: entry.Path, observed: entry.Path}
		view.paths[tool.client] = path
	} else if path.observed != entry.Path {
		path.value, path.observed = entry.Path, entry.Path
	}
	target := strings.TrimSpace(path.value)
	edited, expanded := target != entry.Path, view.expanded == tool.client
	p := paletteOf(c)
	rowBg := p.Page
	if c.Theme().Dark {
		rowBg = p.Inset
	}
	rowBorder := p.Line
	if expanded {
		rowBorder = p.BorderHover
	}
	row := native.Column(c).FillWidth().MinWidth(0).Gap(theme.Space2).
		Padding(10, theme.Space3).Background(rowBg).Border(1, rowBorder).Radius(theme.Control)
	row.Children(func() {
		native.Row(c).FillWidth().Gap(theme.Space3).AlignItems(native.Center).Children(func() {
			bg, fg := p.Inset, p.Muted
			if entry.Matches && !edited {
				bg, fg = p.SageTint, p.Forest
			}
			native.Box(c).Size(28, 28).Shrink(0).Center().Radius(theme.Control).Background(bg).Children(func() {
				native.Icon(c, tool.icon).Size(16, 16).TextColor(fg)
			})
			native.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
					text(c, tool.label).FontWeight(600)
					mcpRowStatus(c, entry, edited)
				})
				mcpRowPath(c, entry, target, edited)
			})
			native.Row(c).Shrink(0).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
				a.mcpRowAction(c, tool.client, entry, target, edited)
				label := "配置"
				if expanded {
					label = "收起"
				}
				if ghostAction(c.Key("detail-toggle"), label) {
					if expanded {
						view.expanded = ""
					} else {
						view.expanded = tool.client
					}
					c.Invalidate()
				}
			})
		})
		if expanded {
			a.mcpDetails(c, tool, entry, path, target, edited)
		} else if !entry.Busy {
			mcpWriteFeedback(c, tool, entry, edited, false)
		}
	})
}

func mcpRowStatus(c *native.Context, entry state.MCPState, edited bool) {
	switch {
	case entry.Busy:
		native.Spinner(c).Size(16, 16).TextColor(paletteOf(c).Forest).Label("正在处理")
	case edited:
		statusPill(c, "路径已修改", caution)
	case entry.Error != "":
		statusPill(c, "配置异常", bad)
	case entry.Matches:
		statusPill(c, "已接入", good)
	case entry.Configured:
		statusPill(c, "需更新", caution)
	case entry.Detected:
		statusPill(c, "未接入", neutral)
	default:
		statusPill(c, "未检测到", neutral)
	}
}

func mcpRowPath(c *native.Context, entry state.MCPState, target string, edited bool) {
	display := host.ShortenHomePath(target)
	switch {
	case entry.Error != "" && !edited:
		message := strings.TrimPrefix(entry.Error, "无法读取接入配置：")
		if entry.Path != "" {
			message = strings.Replace(message, entry.Path, display, 1)
		}
		muted(c, message).FontSize(12).MaxLines(1)
	case entry.Configured && !entry.Matches && !edited && entry.MismatchReason != "":
		muted(c, entry.MismatchReason+" · "+display).FontSize(12).MaxLines(1)
	case display != "":
		muted(c, display).Font(theme.Mono).FontSize(12).MaxLines(1)
	}
}

func (a *App) mcpRowAction(c *native.Context, client host.MCPClient, entry state.MCPState, target string, edited bool) {
	disabled := entry.Busy || target == ""
	var clicked bool
	switch {
	case edited || entry.Configured && !entry.Matches:
		clicked = primary(c.Key("update"), "更新", disabled)
	case entry.Matches:
		return
	case entry.Detected:
		p := paletteOf(c)
		button := native.Button(c.Key("connect"), "接入").MinHeight(34).PaddingX(theme.Space3).Disabled(disabled).
			TextColor(p.Trunk).Border(1, p.Sage)
		background := p.SageTint
		if button.Hovered() && !disabled {
			background = p.Sage
			button.Cursor(native.CursorPointer)
		}
		clicked = button.Background(button.AnimateColor("background", background, interaction)).Clicked()
	default:
		clicked = secondary(c.Key("connect"), "接入", disabled)
	}
	if clicked {
		a.store.InstallMCP(client, target)
	}
}

func (a *App) mcpDetails(c *native.Context, tool mcpIntegration, entry state.MCPState, path *integrationPath, target string, edited bool) {
	native.Column(c.Key("mcp-details")).FillWidth().MinWidth(0).Gap(theme.Space2).Transition(mcpDetailsTransition).Children(func() {
		native.Divider(c).Background(paletteOf(c).Line)
		text(c, "配置文件路径").FontWeight(550)
		native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.TextInput(c, &path.value).Grow(1).MinWidth(0).MinHeight(36).Disabled(entry.Busy).
				Label(tool.label + " 配置文件路径").Placeholder("输入配置文件的完整路径")
			if action(c.Key("browse"), "浏览…", iconFolder, false, entry.Busy || a.picking) {
				a.pickPath("选择 "+tool.label+" 配置文件", target, false, []mygo.FileFilter{
					{Name: tool.label + " 配置文件", Extensions: []string{tool.extension}},
				}, func(selected string) {
					path.value = selected
				})
			}
		})
		if edited {
			native.Row(c).FillWidth().Gap(theme.Space2).Justify(native.End).Wrap().Children(func() {
				if secondary(c.Key("reset-path"), "还原", entry.Busy) {
					path.value = entry.Path
					c.Invalidate()
				}
				if primary(c.Key("write-path"), "写入新路径", entry.Busy || target == "") {
					a.store.InstallMCP(tool.client, target)
				}
			})
		}
		a.mcpManualConfig(c, tool, entry, path)
		if !entry.Busy {
			banner(c.Key("read-error"), entry.Error, caution)
			mcpWriteFeedback(c, tool, entry, edited, true)
		}
		if entry.Configured && !edited {
			native.Row(c).FillWidth().Gap(theme.Space2).Justify(native.End).Wrap().Children(func() {
				if entry.Matches && secondary(c.Key("rewrite"), "重新写入", entry.Busy) {
					a.store.InstallMCP(tool.client, target)
				}
				if danger(c.Key("uninstall"), "移除接入", entry.Busy) {
					a.confirm("移除 "+tool.label+" 接入", "将备份配置文件并移除 Banyan。重启 "+tool.label+" 后生效。", "移除接入", func() {
						a.store.UninstallMCP(tool.client, target)
					})
					c.Invalidate()
				}
			})
		}
	})
}

func mcpWriteFeedback(c *native.Context, tool mcpIntegration, entry state.MCPState, edited, showBackup bool) {
	switch {
	case entry.InstallError != "":
		banner(c.Key("write-error"), entry.InstallError, bad)
	case !edited && entry.Install.Path != "":
		message := "已写入配置，重启 " + tool.label + " 后生效"
		if entry.Removed {
			message = "已从配置文件移除 Banyan"
		}
		banner(c.Key("write-result"), message, good)
		if showBackup && entry.Install.BackupPath != "" {
			muted(c, "已自动备份："+host.ShortenHomePath(entry.Install.BackupPath)).Font(theme.Mono).Selectable()
		}
	}
	if !edited {
		banner(c.Key("offload-rule-error"), entry.OffloadRuleError, caution)
	}
}

func (a *App) mcpManualConfig(c *native.Context, tool mcpIntegration, entry state.MCPState, path *integrationPath) {
	if entry.Snippet == "" {
		return
	}
	if entry.CLI != "" {
		smoothSegmented(c, "mcp-manual-"+string(tool.client), &path.manualTab, "手动配置方式", false, "配置片段", "CLI 命令")
	}
	content, title, extension, copyLabel := entry.Snippet, "配置片段", tool.extension, "复制配置"
	copyToast := "接入配置已复制"
	if entry.CLI != "" && path.manualTab == 1 {
		content, title, extension, copyLabel = entry.CLI, "CLI 命令", "sh", "复制命令"
		copyToast = "CLI 命令已复制"
	}
	a.codeBlock(c, &path.snippetPane, content, codeBlockOptions{
		Title: title, Label: tool.label + " " + title, Badge: extension, Icon: iconCodex,
		Language: editor.LanguageFor("config." + extension), MaxHeight: 220,
		CopyID: "mcp-copy-" + string(tool.client) + "-" + extension, CopyLabel: copyLabel, CopyToast: copyToast,
	})
}
