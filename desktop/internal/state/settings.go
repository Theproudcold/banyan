package state

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
)

type MCPState struct {
	host.MCPClientStatus
	Snippet          string
	CLI              string
	Busy             bool
	Removed          bool
	Install          host.MCPInstallResult
	InstallError     string
	OffloadRuleError string
	Test             host.MCPTestResult
	TestError        string
}

type MCPChannelState struct {
	Busy    bool
	Command string
	Args    []string
	Snippet string
	Test    host.MCPTestResult
	Error   string
}

type FullSettings struct {
	host.CoreSettings
	StartOnLogin, StartMinimized, CloseToTray bool
}

func (s *AppStore) newRuntime(core config.Config) *host.Runtime {
	runtime := host.NewRuntime(core, s.logger)
	runtime.SetManagement(s.management(runtime))
	var paused bool
	// Both callbacks run under configMu, in the same order as local settings saves.
	runtime.SetWorkerConfigHooks(&s.configMu, func(cfg config.Config) error {
		s.mu.RLock()
		stale := s.closing || s.runtime != runtime
		if s.snap.Runtime.HubRunning && !s.snap.Runtime.ExternalHub && !s.snap.LastSuccess.IsZero() {
			cfg.GlobalPaused = s.snap.Paused
		}
		s.mu.RUnlock()
		if stale {
			return errors.New("本机服务已更换，请刷新设备配置")
		}
		paused = cfg.GlobalPaused
		return s.paths.SaveCore(cfg)
	}, func(cfg config.Config) {
		cfg.GlobalPaused = paused
		s.core = cfg
		plugins, settings := host.ListLocalPlugins(cfg), host.SettingsFrom(cfg)
		s.mu.Lock()
		defer s.mu.Unlock()
		renamed := s.snap.NodeName != cfg.NodeName
		s.snap.NodeName, s.snap.Runtime.NodeName = cfg.NodeName, cfg.NodeName
		s.snap.Plugins, s.snap.Settings = plugins, settings
		s.snap.RuntimeConfigRevision++
		if renamed && s.snap.Runtime.Mode == host.Host && !s.snap.Runtime.ExternalHub {
			s.snap.HubName = cfg.NodeName
		}
		s.invalidatePollLocked()
		s.changedLocked()
	})
	return runtime
}

func (s *AppStore) RefreshNodeCapabilities(nodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.RefreshingNodes[nodeID] {
		return
	}
	if s.api == nil {
		s.snap.Notice = Notice{Message: "请先连接主机", Error: true}
		s.changedLocked()
		return
	}
	api, session := s.api, s.sessionRevision
	refreshing := maps.Clone(s.snap.RefreshingNodes)
	if refreshing == nil {
		refreshing = make(map[string]bool)
	}
	refreshing[nodeID] = true
	s.snap.RefreshingNodes = refreshing
	s.changedLocked()
	s.wg.Go(func() {
		node, err := api.RefreshNode(s.ctx, nodeID, true)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || session != s.sessionRevision {
			return
		}
		refreshing := maps.Clone(s.snap.RefreshingNodes)
		delete(refreshing, nodeID)
		s.snap.RefreshingNodes = refreshing
		if err != nil {
			s.snap.Notice = Notice{Message: fmt.Sprintf("无法刷新设备能力：%v", err), Error: true}
		} else {
			index := slices.IndexFunc(s.snap.Nodes, func(entry Node) bool { return entry.ID == nodeID })
			next := copySlice(s.snap.Nodes)
			if index < 0 {
				next = append(next, nodeFromInfo(node))
			} else {
				next[index] = nodeFromInfo(node)
				next[index].preserveIdentity(s.snap.Nodes[index])
			}
			s.snap.Nodes = next
			s.snap.Notice = Notice{Message: "设备能力已刷新"}
			// A poll started before the refresh completed may still have the old capabilities.
			s.invalidatePollLocked()
		}
		s.changedLocked()
		s.refresh()
	})
}

func (s *AppStore) CheckDoctor() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if s.cancelDoctor != nil {
		s.cancelDoctor()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDoctor = cancel
	s.doctorRevision++
	revision, session := s.doctorRevision, s.sessionRevision
	s.snap.DoctorBusy = true
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		report := host.CheckEnvironment(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closing && revision == s.doctorRevision && session == s.sessionRevision {
			s.snap.Doctor, s.snap.DoctorBusy = report, false
			s.cancelDoctor = nil
			s.changedLocked()
		}
	})
}

func (s *AppStore) ApplyPlugins(enabled map[string]bool) {
	enabled = maps.Clone(enabled)
	s.run(func() error {
		if s.runtime == nil {
			return errors.New("请先启动本机执行")
		}
		snap := s.Snapshot()
		save := func(cfg config.Config) error {
			if snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && !snap.LastSuccess.IsZero() {
				cfg.GlobalPaused = snap.Paused
			}
			return s.paths.SaveCore(cfg)
		}
		if err := s.runtime.ApplyPlugins(s.ctx, enabled, save); err != nil {
			return err
		}
		s.core = s.runtime.Config()
		health := s.runtime.LocalHealth()
		s.mu.Lock()
		s.snap.Plugins, s.snap.Runtime = host.ListLocalPlugins(s.core), health
		s.snap.Notice = Notice{Message: "本机插件已更新，正在重新连接"}
		s.mu.Unlock()
		return nil
	})
}

// SaveDesktopPrefs updates the desktop configuration without reloading local services.
func (s *AppStore) SaveDesktopPrefs(startOnLogin, startMinimized, closeToTray bool, login ...func(bool) error) {
	s.run(func() error {
		previous := s.Snapshot().Prefs
		prefs := previous
		prefs.StartOnLogin, prefs.StartMinimized, prefs.CloseToTray = startOnLogin, startMinimized, closeToTray
		if prefs == previous {
			return nil
		}
		loginChanged := len(login) > 0 && login[0] != nil && prefs.StartOnLogin != previous.StartOnLogin
		if loginChanged {
			if err := login[0](prefs.StartOnLogin); err != nil {
				return fmt.Errorf("无法更新登录启动设置：%w", err)
			}
		}
		if err := s.paths.SaveDesktop(prefs); err != nil {
			if loginChanged {
				err = errors.Join(err, login[0](previous.StartOnLogin))
			}
			return err
		}
		s.mu.Lock()
		s.snap.Prefs = s.preservePendingTheme(prefs)
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) SaveSettings(settings FullSettings, login ...func(bool) error) {
	settings.CoreSettings = settings.CoreSettings.Clone()
	s.run(func() error {
		// The policy is saved independently and may be newer than the submitted form.
		settings.Offload = s.core.Offload
		snap := s.Snapshot()
		prefs := snap.Prefs
		prefs.StartOnLogin, prefs.StartMinimized, prefs.CloseToTray = settings.StartOnLogin, settings.StartMinimized, settings.CloseToTray
		save := func(core config.Config) error {
			if snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && !snap.LastSuccess.IsZero() {
				core.GlobalPaused = snap.Paused
			}
			loginChanged := len(login) > 0 && login[0] != nil && prefs.StartOnLogin != snap.Prefs.StartOnLogin
			if loginChanged {
				if err := login[0](prefs.StartOnLogin); err != nil {
					return fmt.Errorf("无法更新登录启动设置：%w", err)
				}
			}
			if err := s.paths.Save(core, prefs); err != nil {
				if loginChanged {
					err = errors.Join(err, login[0](snap.Prefs.StartOnLogin))
				}
				return err
			}
			return nil
		}
		if s.runtime != nil {
			if err := s.runtime.UpdateSettings(s.ctx, settings.CoreSettings, save); err != nil {
				return err
			}
			s.core = s.runtime.Config()
		} else {
			core, err := settings.CoreSettings.Apply(s.core)
			if err != nil {
				return err
			}
			if err := save(core); err != nil {
				return err
			}
			s.core = core
		}
		s.mu.Lock()
		s.snap.NodeName, s.snap.Prefs, s.snap.Settings = s.core.NodeName, s.preservePendingTheme(prefs), host.SettingsFrom(s.core)
		if prefs.Mode == host.Host && !snap.Runtime.ExternalHub {
			s.snap.HubName = s.core.NodeName
		}
		s.snap.Notice = Notice{Message: "设置已保存"}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) SaveOffload(offload config.OffloadConfig) {
	offload = (host.CoreSettings{Offload: offload}).Clone().Offload
	s.run(func() error {
		if err := offload.Validate(); err != nil {
			return err
		}
		snap := s.Snapshot()
		save := func(core config.Config) error {
			if snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && !snap.LastSuccess.IsZero() {
				core.GlobalPaused = snap.Paused
			}
			return s.paths.SaveCore(core)
		}
		if s.runtime != nil {
			if err := s.runtime.UpdateOffload(offload, save); err != nil {
				return err
			}
			s.core = s.runtime.Config()
		} else {
			core := s.core
			core.Offload = offload
			if err := save(core); err != nil {
				return err
			}
			s.core = core
		}
		notice := s.syncConfiguredOffloadRules(offload)
		s.mu.Lock()
		s.snap.Settings.Offload = s.core.Offload
		s.snap.Notice = notice
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) syncConfiguredOffloadRules(offload config.OffloadConfig) Notice {
	removing := !offload.ShouldSyncClientRules() || offload.Effective().Mode == config.OffloadManual
	clients := s.Snapshot().MCP
	exe, _ := os.Executable()
	var successful, failures []string
	for _, client := range host.AllMCPClients() {
		path := clients[client].Path
		if path != "" && !host.IsDefaultMCPPath(client, path) {
			continue
		}
		// Read the real config even if the integrations page has not been opened.
		status := host.InspectMCP(client, path, s.paths.Core, exe)
		if !status.Configured || !host.IsDefaultMCPPath(client, status.Path) {
			continue
		}
		result, err := s.syncOffloadRule(client, offload)
		if err != nil {
			failures = append(failures, client.Label()+"（"+err.Error()+"）")
		} else if !removing || result.Changed {
			successful = append(successful, client.Label())
		}
	}
	message := "分流策略已保存"
	if len(successful) > 0 {
		action := "，已同步至 "
		if removing {
			action = "，已清理受管规则："
		}
		message += action + strings.Join(successful, "、")
	} else if removing && len(failures) == 0 {
		message += "，没有需要清理的客户端受管规则"
	}
	if len(failures) > 0 {
		action := "；分流规则同步失败："
		if removing {
			action = "；分流规则清理失败："
		}
		message += action + strings.Join(failures, "、")
	}
	return Notice{Message: message, Error: len(failures) > 0}
}

func (s *AppStore) syncOffloadRule(client host.MCPClient, offload config.OffloadConfig) (host.OffloadRuleSyncResult, error) {
	syncRule := s.offloadRuleSyncer
	if syncRule == nil {
		syncRule = host.SyncClientOffloadRule
	}
	return syncRule(client, host.DefaultOffloadRulePath(client), offload)
}

func (s *AppStore) TestHubConnection() {
	s.run(func() error {
		s.mu.Lock()
		s.snap.HubTest = Notice{}
		s.snap.HubTestMS = 0
		s.mu.Unlock()
		start := time.Now()
		var err error
		if s.api == nil {
			err = errors.New("请先连接主机")
		} else {
			snap := s.Snapshot()
			_, _, err = fetchConnectionStatus(s.ctx, s.api, snap.Prefs.Mode, snap.WorkerOnly)
		}
		result := Notice{Message: "主机已连通"}
		if err != nil {
			result = Notice{Message: err.Error(), Error: true}
		}
		s.mu.Lock()
		s.snap.HubTest = result
		if err == nil {
			s.snap.HubTestMS = max(1, time.Since(start).Milliseconds())
		}
		if authFailed(err) {
			s.snap.Connection, s.snap.ConnectionError = Disconnected, err.Error()
			s.snap.AuthFailed = true
		}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) SaveTLSCA(path string) {
	s.run(func() error {
		core, snap := s.core, s.Snapshot()
		core.TLSCA = strings.TrimSpace(path)
		if core.TLSCA == s.core.TLSCA {
			return nil
		}
		if s.api != nil {
			api, err := client.NewWithConfig(core)
			if err != nil {
				return err
			}
			if _, _, err := fetchConnectionStatus(s.ctx, api, snap.Prefs.Mode, snap.WorkerOnly); err != nil {
				return err
			}
		}
		if err := s.reconfigure(core, snap.Prefs, snap.HubName, true); err != nil {
			return err
		}
		s.mu.Lock()
		s.snap.Notice = Notice{Message: "自定义 TLS CA 证书设置已保存"}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) RefreshMCP() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if exe, err := os.Executable(); err == nil {
		s.setMCPChannelConfigLocked(exe)
		s.changedLocked()
	}
	for _, client := range host.AllMCPClients() {
		s.mcpActionLocked(client, "", inspectMCPClient)
	}
}

func (s *AppStore) ChooseMCPPath(client host.MCPClient, path string) {
	s.mcpAction(client, path, inspectMCPClient)
}

func inspectMCPClient(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
	status := host.InspectMCP(client, target, core, exe)
	if current.Path != status.Path {
		return MCPState{MCPClientStatus: status}
	}
	current.MCPClientStatus = status
	return current
}

func (s *AppStore) InstallMCP(client host.MCPClient, path string) {
	s.mcpAction(client, path, s.installMCPClient)
}

func (s *AppStore) installMCPClient(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
	result, err := host.InstallMCP(client, target, core, exe)
	current.Install, current.InstallError, current.Removed = result, "", false
	current.OffloadRuleError = ""
	if err != nil {
		current.InstallError = err.Error()
	} else {
		current.MCPClientStatus = host.InspectMCP(client, cmp.Or(result.Path, target), core, exe)
		if host.IsDefaultMCPPath(client, result.Path) && s.core.Offload.ShouldSyncClientRules() {
			if _, err := s.syncOffloadRule(client, s.core.Offload); err != nil {
				current.OffloadRuleError = fmt.Sprintf("接入配置已写入，分流规则更新失败：%v", err)
			}
		}
	}
	return current
}

func (s *AppStore) InstallAllOutdatedMCP() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, client := range host.AllMCPClients() {
		if current := s.snap.MCP[client]; current.Configured && !current.Matches && !current.Busy {
			s.mcpActionLocked(client, "", s.installMCPClient)
		}
	}
}

func (s *AppStore) UninstallMCP(client host.MCPClient, path string) {
	s.mcpAction(client, path, func(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
		result, err := s.paths.UninstallMCP(client, target)
		current.Install, current.InstallError, current.Removed = result, "", err == nil
		current.OffloadRuleError = ""
		if err != nil {
			current.InstallError = err.Error()
		} else {
			current.MCPClientStatus = host.InspectMCP(client, cmp.Or(result.Path, target), core, exe)
			if host.IsDefaultMCPPath(client, result.Path) {
				if _, err := s.syncOffloadRule(client, config.OffloadConfig{Mode: config.OffloadManual}); err != nil {
					current.OffloadRuleError = fmt.Sprintf("接入配置已移除，分流规则清理失败：%v", err)
				}
			}
		}
		return current
	})
}

func (s *AppStore) TestMCPChannel() {
	s.testMCPChannel("", "")
}

func (s *AppStore) TestMCP(client host.MCPClient, path string) {
	s.testMCPChannel(client, path)
}

func (s *AppStore) testMCPChannel(client host.MCPClient, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.snap.MCP[client]
	if s.closing || s.snap.MCPChannel.Busy || current.Busy {
		return
	}
	session := s.sessionRevision
	channel := &s.snap.MCPChannel
	channel.Busy, channel.Test, channel.Error = true, host.MCPTestResult{}, ""
	if client != "" {
		current.Busy = true
		s.setMCPStateLocked(client, current)
	} else {
		s.changedLocked()
	}
	s.wg.Go(func() {
		exe, err := os.Executable()
		result := host.MCPTestResult{Stage: host.MCPStart}
		if err == nil {
			result, err = host.TestMCPConnection(s.ctx, exe, s.paths.Core)
			if client != "" {
				current = inspectMCPClient(client, cmp.Or(path, current.Path), s.paths.Core, exe, current)
				setMCPClientConfig(client, s.paths.Core, exe, &current)
			}
		}
		message := ""
		if err != nil {
			message = err.Error()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if session != s.sessionRevision || s.closing {
			return
		}
		s.ensureMCPChannelConfigLocked(exe)
		s.snap.MCPChannel.Busy, s.snap.MCPChannel.Test, s.snap.MCPChannel.Error = false, result, message
		if client != "" {
			current.Busy, current.Test, current.TestError = false, result, message
			s.setMCPStateLocked(client, current)
		} else {
			s.changedLocked()
		}
	})
}

type mcpClientAction func(client host.MCPClient, target, core, exe string, current MCPState) MCPState

func (s *AppStore) mcpAction(client host.MCPClient, path string, action mcpClientAction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mcpActionLocked(client, path, action)
}

func (s *AppStore) mcpActionLocked(client host.MCPClient, path string, action mcpClientAction) {
	current := s.snap.MCP[client]
	if s.closing || current.Busy {
		return
	}
	session := s.sessionRevision
	target := cmp.Or(path, current.Path)
	current.Busy = true
	s.setMCPStateLocked(client, current)
	s.wg.Go(func() {
		s.configMu.Lock()
		defer s.configMu.Unlock()
		exe, err := os.Executable()
		result := current
		if err == nil {
			result = action(client, target, s.paths.Core, exe, current)
			setMCPClientConfig(client, s.paths.Core, exe, &result)
		} else {
			result.Error = "无法定位 Banyan 程序"
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if session == s.sessionRevision && !s.closing {
			s.ensureMCPChannelConfigLocked(exe)
			result.Busy = false
			s.setMCPStateLocked(client, result)
		}
	})
}

func setMCPClientConfig(client host.MCPClient, core, exe string, result *MCPState) {
	result.Snippet, _ = host.MCPConfigSnippet(client, core, exe)
	result.CLI = host.MCPCLICommand(client, core, exe)
}

func (s *AppStore) ensureMCPChannelConfigLocked(exe string) {
	channel := s.snap.MCPChannel
	if channel.Command == "" || len(channel.Args) == 0 || channel.Snippet == "" {
		s.setMCPChannelConfigLocked(exe)
	}
}

func (s *AppStore) setMCPChannelConfigLocked(exe string) {
	if config, err := host.BuildGenericMCPConfig(s.paths.Core, exe); err == nil {
		s.snap.MCPChannel.Command, s.snap.MCPChannel.Args, s.snap.MCPChannel.Snippet = config.Command, config.Args, config.Snippet
	}
}

func (s *AppStore) setMCPStateLocked(client host.MCPClient, value MCPState) {
	next := maps.Clone(s.snap.MCP)
	if next == nil {
		next = make(map[host.MCPClient]MCPState)
	}
	next[client] = value
	s.snap.MCP = next
	s.changedLocked()
}
