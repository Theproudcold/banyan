package ui

import (
	"cmp"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/config"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
)

const sshConfigSource = "来自 banyan.json"

type sshHostForm struct {
	config.SSHHostConfig
	showTestResult                                    bool
	original                                          sshhost.HostView
	port, password, passphrase, capabilities, plugins string
	mirror, savedMirror                               string
	advanced, mirrorOpen, trust, clearSecret          bool
	tested                                            *sshTestInput
}

type sshTestInput struct {
	host, alias, port, user, proxyJump, auth, key, password, passphrase string
	clearSecret                                                         bool
}

func newSSHHostForm(snap state.AppSnapshot, host sshhost.HostView) *sshHostForm {
	f := &sshHostForm{SSHHostConfig: host.Config, original: host}
	f.Mode = cmp.Or(f.Mode, "stdio")
	if f.AuthType == "" {
		switch {
		case f.PasswordEnv != "":
			f.AuthType = "password"
		case f.KeyPath != "" || f.PassphraseEnv != "":
			f.AuthType = "key"
		default:
			f.AuthType = "agent"
		}
	}
	if f.Port != 0 {
		f.port = strconv.Itoa(f.Port)
	}
	f.capabilities, f.plugins = strings.Join(f.Capabilities, ", "), strings.Join(f.Plugins, ", ")
	f.mirror = snap.SSHSettings.DefaultBinaryMirrorURL
	f.savedMirror = f.mirror
	return f
}

func (f sshHostForm) testInput() sshTestInput {
	f.splitAddress()
	return sshTestInput{f.Host, f.SSHConfigAlias, f.port, f.User, f.ProxyJump, f.AuthType, f.KeyPath,
		f.password, f.passphrase, f.clearSecret}
}

func (f *sshHostForm) importConfig(entry sshconn.SSHConfigEntry) {
	f.SSHConfigAlias, f.Host, f.User, f.ProxyJump = entry.Alias, entry.HostName, entry.User, entry.ProxyJump
	f.port, f.KeyPath = strconv.Itoa(cmp.Or(entry.Port, 22)), ""
	if len(entry.IdentityFiles) > 0 {
		f.KeyPath = entry.IdentityFiles[0]
	}
	f.AuthType = "agent"
	if f.KeyPath != "" {
		f.AuthType = "key"
	}
	f.password, f.passphrase = "", ""
}

// While typing, resolve the address on a copy so the cursor stays in place.
// Once focus leaves the field the individual values remain editable.
func (f *sshHostForm) splitAddress() bool {
	f.Host = strings.TrimSpace(f.Host)
	if f.Host == "" {
		return strings.TrimSpace(f.SSHConfigAlias) != ""
	}
	user, host, port, err := sshconn.ParseDestination(f.Host)
	if err != nil {
		return false
	}
	// Preserve the stored spelling of an unchanged IPv6 address. The Hub
	// compares the literal host when deciding whether credentials still apply.
	if f.Host == f.original.Config.Host && user == "" && port == 0 {
		return true
	}
	f.Host = host
	if user != "" {
		f.User = user
	}
	if port != 0 {
		f.port = strconv.Itoa(port)
	}
	return true
}

var sshIDSeparators = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func sshSuggestedID(snap state.AppSnapshot, target string) string {
	// Leave room for the direct-mode service prefix and a numeric suffix.
	slug := strings.Trim(sshIDSeparators.ReplaceAllString(target, "-"), "._-")
	base := "ssh-" + cmp.Or(slug[:min(len(slug), 36)], "host")
	taken := map[string]bool{snap.Runtime.NodeID: true}
	for _, node := range snap.Nodes {
		taken[node.ID] = true
	}
	for _, host := range snap.SSHHosts {
		taken[host.Config.ID] = true
	}
	id := base
	for i := 2; taken[id]; i++ {
		id = base + "-" + strconv.Itoa(i)
	}
	return id
}

func sshFormPort(value string) (int, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, true
	}
	port, err := strconv.Atoi(value)
	return port, err == nil && port > 0 && port <= 65535
}

func sshFormList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

func (f sshHostForm) request(snap state.AppSnapshot) (sshhost.HostMutationRequest, bool) {
	validAddress := f.splitAddress()
	cfg := f.SSHHostConfig
	cfg.ID, cfg.Name = strings.TrimSpace(cfg.ID), strings.TrimSpace(cfg.Name)
	cfg.Host, cfg.User, cfg.ProxyJump = strings.TrimSpace(cfg.Host), strings.TrimSpace(cfg.User), strings.TrimSpace(cfg.ProxyJump)
	cfg.SSHConfigAlias, cfg.KeyPath = strings.TrimSpace(cfg.SSHConfigAlias), strings.TrimSpace(cfg.KeyPath)
	target := cmp.Or(cfg.SSHConfigAlias, cfg.Host)
	if f.original.Config.ID != "" {
		cfg.ID = f.original.Config.ID
	} else if cfg.ID == "" && validAddress {
		cfg.ID = sshSuggestedID(snap, target)
	}
	cfg.Name = cmp.Or(cfg.Name, target)
	port, validPort := sshFormPort(f.port)
	cfg.Port = port
	cfg.DirectHubURL, cfg.DirectTLSCA = strings.TrimSpace(cfg.DirectHubURL), strings.TrimSpace(cfg.DirectTLSCA)
	cfg.WorkspaceRoot, cfg.BinaryMirrorURL = strings.TrimSpace(cfg.WorkspaceRoot), strings.TrimSpace(cfg.BinaryMirrorURL)
	cfg.LocalBinaryPath, cfg.CodexBin = strings.TrimSpace(cfg.LocalBinaryPath), strings.TrimSpace(cfg.CodexBin)
	cfg.Capabilities, cfg.Plugins = sshFormList(f.capabilities), sshFormList(f.plugins)
	old := f.original.Config
	sameHost := cfg.Host == old.Host && cfg.Port == old.Port && cfg.SSHConfigAlias == old.SSHConfigAlias && cfg.ProxyJump == old.ProxyJump
	if !sameHost {
		cfg.HostKeyFingerprint = ""
	}
	if !sameHost || cfg.User != old.User {
		cfg.SecretRef, cfg.PasswordEnv, cfg.PassphraseEnv = "", "", ""
	}
	if f.clearSecret {
		cfg.PasswordEnv, cfg.PassphraseEnv = "", ""
	}
	req := sshhost.HostMutationRequest{SSHHostConfig: cfg, ClearSecret: f.clearSecret}
	if !req.ClearSecret {
		switch cfg.AuthType {
		case "password":
			req.Password = f.password
		case "key":
			req.Passphrase = f.passphrase
		}
	}
	return req, validPort && validAddress
}

func (a *App) deviceTabs(c *native.Context, snap state.AppSnapshot) {
	smoothTabs(c, "device-method", &a.deviceTab, "局域网配对", "SSH 云主机").FillWidth()
	if a.deviceTab == 1 && a.sshForm == nil {
		a.sshForm = newSSHHostForm(snap, sshhost.HostView{})
		a.store.ClearSSHTest()
		a.store.LoadSSHConfig()
		c.Invalidate()
	}
}

func (a *App) openSSHHost(snap state.AppSnapshot, host sshhost.HostView) {
	if host.Source == "config" || sshDisabled(snap) {
		return
	}
	a.page, a.pairOpen, a.deviceTab, a.pairTab = nodesPage, true, 1, 0
	a.sshForm = newSSHHostForm(snap, host)
	a.store.ClearSSHTest()
	a.store.LoadSSHConfig()
}

func sshDisabled(snap state.AppSnapshot) bool {
	return snap.WorkerOnly || snap.Connection != state.Connected || snap.Busy || snap.SSHBusy
}

func (a *App) sshDeviceForm(c *native.Context, snap state.AppSnapshot) {
	f := a.sshForm
	disabled := sshDisabled(snap)
	editing := f.original.Config.ID != ""
	native.Scroll(c.Key("ssh-form")).FillWidth().Grow(1).MinHeight(0).Transition(pairContentTransition).
		ScrollbarInsets(2, 0, 2, 0).Children(func() {
		native.Column(c).FillWidth().Gap(theme.Space3).Padding(0, theme.Space3, 0, 0).Children(func() {
			sshCoreFields(c, snap, f, disabled, editing)
			native.Collapsible(c.Key("ssh-advanced"), "高级设置", &f.advanced, func() {
				sshAdvancedFields(c, snap, f, disabled)
				a.sshMirrorSection(c, snap, f, disabled)
			}).FillWidth()
			if f.tested != nil && *f.tested != f.testInput() {
				f.tested, f.trust = nil, false
				f.showTestResult = false
				a.store.ClearSSHTest()
				snap.SSHTestBusy, snap.SSHTestResult, snap.SSHTestError = false, nil, ""
			}
			if snap.SSHTestResult != nil || snap.SSHTestError != "" {
				feedback := native.Column(c.Key("ssh-test-feedback")).FillWidth().Gap(theme.Space2).Children(func() {
					sshTestFeedback(c, snap, &f.trust)
				})
				if f.showTestResult {
					f.showTestResult = false
					feedback.ScrollIntoView()
				}
			}
			if snap.Notice.Error {
				banner(c, snap.Notice.Message, bad)
			}
		})
	})
	native.Divider(c).Background(paletteOf(c).Line)
	if snap.SSHTestBusy {
		busyLine(c, "正在测试 SSH 连接…")
	}
	a.sshFormActions(c, snap, f, disabled)
}

func sshConfigImport(c *native.Context, snap state.AppSnapshot, f *sshHostForm, disabled bool) {
	if len(snap.SSHConfigEntries) == 0 {
		return
	}
	native.PopoverMenuButton(c.Key("ssh-import"), "从 ~/.ssh/config 导入", func(menu *native.Menu) {
		for _, entry := range snap.SSHConfigEntries {
			if menu.Item(entry.Alias).Chosen() {
				f.importConfig(entry)
			}
		}
	}).Disabled(disabled).Tooltip("读取 Hub 上的配置")
}

func sshCoreFields(c *native.Context, snap state.AppSnapshot, f *sshHostForm, disabled, editing bool) {
	native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
		native.Row(c).FillWidth().AlignItems(native.Center).Justify(native.SpaceBetween).Wrap().Children(func() {
			text(c, "主机地址").FontWeight(550)
			sshConfigImport(c, snap, f, disabled)
		})
		host := native.TextInput(c.Key("host"), &f.Host).FillWidth().MinHeight(36).Label("主机地址").
			Placeholder(cmp.Or(f.SSHConfigAlias, "IP、域名或 user@host:2222")).Disabled(disabled)
		if !host.Focused() && !f.splitAddress() && f.Host != "" {
			muted(c, "请输入 IP、域名或 user@host:端口").TextColor(paletteOf(c).Red)
		}
		if f.SSHConfigAlias != "" {
			muted(c, "SSH 配置 · "+f.SSHConfigAlias).MaxLines(1)
		}
	})
	if snap.SSHConfigError != "" {
		banner(c, snap.SSHConfigError, caution)
	}
	userHint, portHint := "默认使用 Hub 当前用户", "22"
	if f.SSHConfigAlias != "" {
		userHint, portHint = "使用 SSH 配置或 Hub 当前用户", "配置或 22"
	}
	native.Row(c).FillWidth().Gap(theme.Space3).Children(func() {
		native.Box(c).Grow(1).MinWidth(0).Children(func() {
			sshTextInput(c.Key("user"), "用户名", userHint, &f.User, false, disabled)
		})
		native.Box(c).Width(104).Children(func() {
			sshTextInput(c.Key("port"), "端口", portHint, &f.port, false, disabled)
		})
	})
	if _, valid := sshFormPort(f.port); !valid {
		muted(c, "端口应为 1 到 65535 之间的整数").TextColor(paletteOf(c).Red)
	}
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, "认证方式").FontWeight(550)
		native.RadioGroup(c.Key("ssh-auth"), func() {
			native.Radio(c.Key("agent"), &f.AuthType, "agent", "SSH Agent").Disabled(disabled)
			native.Radio(c.Key("key"), &f.AuthType, "key", "私钥文件").Disabled(disabled)
			native.Radio(c.Key("password"), &f.AuthType, "password", "账号密码").Disabled(disabled)
		}).Label("认证方式").Row().Wrap().Gap(theme.Space2)
	})
	switch f.AuthType {
	case "key":
		native.Grid(c).FillWidth().Columns(2).Gap(theme.Space3).Children(func() {
			formText(c.Key("key-path"), "私钥路径（Hub）", &f.KeyPath, disabled)
			sshTextInput(c.Key("passphrase"), "私钥口令", "可选", &f.passphrase, true, disabled || f.clearSecret)
		})
	case "password":
		sshTextInput(c.Key("password-field"), "密码", "", &f.password, true, disabled || f.clearSecret)
	}
	if editing && f.original.HasSecret {
		muted(c, "留空沿用同一账号已保存的凭据")
		native.Checkbox(c.Key("clear-secret"), &f.clearSecret, "清除已保存凭据").Disabled(disabled)
	}
}

func sshTextInput(c *native.Context, label, placeholder string, value *string, masked, disabled bool) {
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, label).FontWeight(550)
		input := native.TextInput(c, value).FillWidth().MinHeight(36).Label(label).Placeholder(placeholder).Disabled(disabled)
		if masked {
			input.Password()
		}
	})
}

func sshAdvancedFields(c *native.Context, snap state.AppSnapshot, f *sshHostForm, disabled bool) {
	native.Column(c).FillWidth().Gap(theme.Space2).Padding(theme.Space2, 0).Children(func() {
		req, _ := f.request(snap)
		native.Grid(c).FillWidth().Columns(2).Gap(theme.Space2).Children(func() {
			sshTextInput(c.Key("name"), "名称", cmp.Or(req.Name, "默认使用主机地址"), &f.Name, false, disabled)
			sshTextInput(c.Key("id"), "节点 ID", cmp.Or(req.ID, "自动生成"), &f.ID, false, disabled || f.original.Config.ID != "")
			formText(c.Key("alias"), "SSH 配置别名", &f.SSHConfigAlias, disabled)
			formText(c.Key("jump"), "跳板机 ProxyJump", &f.ProxyJump, disabled)
		})
		text(c, "连接模式").FontWeight(550)
		native.RadioGroup(c.Key("ssh-mode"), func() {
			native.Radio(c.Key("stdio"), &f.Mode, "stdio", "SSH 穿透（默认）").Disabled(disabled)
			native.Radio(c.Key("direct"), &f.Mode, "direct", "直连 Hub").Disabled(disabled)
		}).Label("连接模式").Row().Wrap().Gap(theme.Space2)
		if f.Mode == "direct" {
			formText(c.Key("direct-url"), "直连 Hub URL", &f.DirectHubURL, disabled)
			formText(c.Key("direct-ca"), "TLS CA 路径（Hub）", &f.DirectTLSCA, disabled)
		}
		formText(c.Key("workspace"), "远端工作目录", &f.WorkspaceRoot, disabled)
		formText(c.Key("host-mirror"), "单机下载镜像 URL", &f.BinaryMirrorURL, disabled)
		formText(c.Key("binary"), "本地二进制路径（Hub）", &f.LocalBinaryPath, disabled)
		formText(c.Key("codex"), "远端 Codex 路径", &f.CodexBin, disabled)
		sshTextInput(c.Key("capabilities"), "能力", "逗号分隔", &f.capabilities, false, disabled)
		sshTextInput(c.Key("plugins"), "插件", "逗号分隔", &f.plugins, false, disabled)
		native.Checkbox(c.Key("auto-connect"), &f.AutoConnect, "自动连接").Disabled(disabled)
	})
}

func (a *App) sshMirrorSection(c *native.Context, snap state.AppSnapshot, f *sshHostForm, disabled bool) {
	settings := snap.SSHSettings
	if f.savedMirror != settings.DefaultBinaryMirrorURL {
		if f.mirror == f.savedMirror {
			f.mirror = settings.DefaultBinaryMirrorURL
		}
		f.savedMirror = settings.DefaultBinaryMirrorURL
	}
	native.Collapsible(c.Key("ssh-mirror"), "全局默认下载镜像", &f.mirrorOpen, func() {
		native.Column(c).FillWidth().Gap(theme.Space2).Padding(theme.Space2, 0).Children(func() {
			muted(c, "当前生效镜像").FontWeight(550)
			muted(c, cmp.Or(settings.EffectiveBinaryMirrorURL, "—")).Font(theme.Mono).Selectable()
			muted(c, "凭据后端 · "+cmp.Or(settings.SecretBackend, "—"))
			formText(c.Key("mirror-url"), "自定义默认镜像 URL", &f.mirror, disabled)
			native.Row(c).Wrap().Gap(theme.Space2).Children(func() {
				if secondary(c, "保存默认镜像", disabled || strings.TrimSpace(f.mirror) == "" || strings.TrimSpace(f.mirror) == f.savedMirror) {
					f.mirror = strings.TrimSpace(f.mirror)
					a.store.SaveSSHDefaultMirror(f.mirror)
				}
				if secondary(c, "恢复默认", disabled || f.savedMirror == "") {
					f.mirror = ""
					a.store.SaveSSHDefaultMirror("")
				}
			})
		})
	}).FillWidth()
}

func sshTestFeedback(c *native.Context, snap state.AppSnapshot, trust *bool) {
	result := snap.SSHTestResult
	if result == nil {
		banner(c, snap.SSHTestError, bad)
		return
	}
	fingerprint := strings.TrimSpace(result.HostKeyType + " " + result.HostKeyFingerprint)
	switch result.HostKeyStatus {
	case "untrusted":
		banner(c, "首次连接，请核对主机指纹", caution)
		text(c, fingerprint).Font(theme.Mono).Selectable()
		native.Checkbox(c.Key("trust-host-key"), trust, "确认并信任此主机指纹")
	case "mismatch":
		banner(c, "主机指纹不匹配。请先核实主机身份。", bad)
		text(c, fingerprint).Font(theme.Mono).Selectable()
	default:
		if !result.OK {
			banner(c, cmp.Or(snap.SSHTestError, result.Error), bad)
			return
		}
		statusPill(c, "连接测试通过", good)
		systemd := "不可用"
		if result.SystemdUserOK {
			systemd = "可用"
		}
		metaStrip(c,
			metaField{"系统 / 架构", result.RemoteOS + " / " + result.RemoteArch},
			metaField{"Banyan 版本", cmp.Or(result.RemoteVersion, "未安装")},
			metaField{"工具", cmp.Or(strings.Join(result.RemoteTools, "、"), "—")},
			metaField{"systemd 用户服务", systemd},
		)
	}
}

func (a *App) sshFormActions(c *native.Context, snap state.AppSnapshot, f *sshHostForm, disabled bool) {
	req, valid := f.request(snap)
	saveDisabled := disabled || !valid || req.ID == "" || snap.SSHTestBusy ||
		(req.Mode == "direct" && req.DirectHubURL == "")
	if result := snap.SSHTestResult; result != nil && f.tested != nil && *f.tested == f.testInput() {
		switch result.HostKeyStatus {
		case "untrusted":
			req.TrustHostKey = f.trust && result.HostKeyAuthorized != ""
			req.HostKeyAuthorized = result.HostKeyAuthorized
			saveDisabled = saveDisabled || !req.TrustHostKey
		case "mismatch":
			saveDisabled = true
		}
	}
	save := func(connect bool) {
		req.ConnectNow, req.SkipConnect = connect, !connect
		a.store.SaveSSHHost(f.original.Config.ID, req, func() {
			if a.window != nil {
				a.window.Update(func() {
					if a.sshForm == f && a.pairOpen {
						a.closeSSHForm()
					}
				})
			}
		})
	}
	native.Row(c).FillWidth().Wrap().Gap(theme.Space2).Justify(native.End).Children(func() {
		if secondary(c, "测试连接", disabled || !valid || snap.SSHTestBusy) {
			input := f.testInput()
			f.tested, f.trust = &input, false
			f.showTestResult = true
			cfg := req.SSHHostConfig
			if req.ClearSecret {
				cfg.SecretRef, cfg.PasswordEnv, cfg.PassphraseEnv = "", "", ""
			}
			a.store.TestSSHHost(sshhost.TestRequest{SSHHostConfig: cfg, Password: req.Password, Passphrase: req.Passphrase})
		}
		native.Box(c).Grow(1).MinWidth(0)
		if secondary(c, "关闭", false) {
			a.closeSSHForm()
			c.Invalidate()
		}
		if secondary(c, "仅保存", saveDisabled) {
			save(false)
		}
		if primary(c, "保存并连接", saveDisabled) {
			save(true)
		}
	})
}

func (a *App) closeSSHForm() {
	a.pairOpen, a.sshForm = false, nil
	a.store.ClearSSHTest()
}

func sshModeLabel(mode string) string {
	if mode == "direct" {
		return "SSH 直连"
	}
	return "SSH 穿透"
}

func sshHostStatus(snap state.AppSnapshot, host sshhost.HostView) (string, tone) {
	if snap.Connection != state.Connected {
		return "等待更新", neutral
	}
	switch host.State {
	case sshhost.Connecting:
		return "连接中", caution
	case sshhost.Probing:
		return "探测中", caution
	case sshhost.Deploying:
		return "部署中", caution
	case sshhost.Reconnecting:
		return "重连中", caution
	case sshhost.Running:
		return "等待上线", caution
	case sshhost.Error:
		return "连接失败", bad
	default:
		return "已断开", neutral
	}
}

func (a *App) sshHostMenu(c *native.Context, snap state.AppSnapshot, host sshhost.HostView) {
	disabled, readOnly := sshDisabled(snap), host.Source == "config"
	id := host.Config.ID
	native.PopoverMenuButton(c.Key("ssh-menu"), "SSH 管理", func(menu *native.Menu) {
		if readOnly {
			menu.Item(sshConfigSource).Disabled(true)
		}
		if menu.Item("编辑配置").Disabled(disabled || readOnly).Chosen() {
			a.openSSHHost(snap, host)
		}
		if menu.Item("断开连接").Disabled(disabled).Chosen() {
			a.store.DisconnectSSHHost(id)
		}
		if menu.Item("重新部署").Disabled(disabled).Chosen() {
			a.store.RedeploySSHHost(id)
		}
		if menu.Item("查看 SSH 日志").Chosen() {
			a.openSSHLog(id)
		}
		if menu.Item("移除云主机").Disabled(disabled || readOnly).Chosen() {
			a.openSSHRemove(id)
		}
	}).MinHeight(30).FontSize(12)
}

func (a *App) sshHostCard(c *native.Context, snap state.AppSnapshot, host sshhost.HostView) {
	cfg, disabled := host.Config, sshDisabled(snap)
	readOnly := host.Source == "config"
	devicePanel(c, false).Children(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDevice).Size(16, 16).Shrink(0).TextColor(paletteOf(c).Forest)
			subheading(c, cmp.Or(cfg.Name, cfg.ID)).Grow(1).MinWidth(0).MaxLines(1)
			badge(c, sshModeLabel(cfg.Mode), good)
		})
		native.Row(c).Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			label, colors := sshHostStatus(snap, host)
			statusPill(c, label, colors)
			if readOnly {
				muted(c, sshConfigSource)
			}
		})
		target := net.JoinHostPort(cmp.Or(cfg.Host, cfg.SSHConfigAlias), strconv.Itoa(cmp.Or(cfg.Port, 22)))
		if cfg.User != "" {
			target = cfg.User + "@" + target
		}
		muted(c, target).Font(theme.Mono).Selectable()
		if host.DeployNote != "" {
			muted(c, host.DeployNote).MaxLines(2)
		}
		if host.LastError != "" {
			banner(c, host.LastError, bad)
		}
		native.Box(c).Grow(1)
		native.Row(c).Wrap().Gap(theme.Space2).Children(func() {
			switch host.State {
			case sshhost.Connecting, sshhost.Probing, sshhost.Deploying, sshhost.Running, sshhost.Reconnecting:
				if secondary(c, "断开", disabled) {
					a.store.DisconnectSSHHost(cfg.ID)
				}
			default:
				if primary(c, "连接", disabled) {
					a.store.ConnectSSHHost(cfg.ID)
				}
			}
			if secondary(c, "编辑", disabled || readOnly) {
				a.openSSHHost(snap, host)
			}
			if secondary(c, "SSH 日志", false) {
				a.openSSHLog(cfg.ID)
			}
			if secondary(c, "移除", disabled || readOnly) {
				a.openSSHRemove(cfg.ID)
			}
		})
	})
}

func (a *App) openSSHLog(id string) {
	a.sshLogOpen, a.sshLogID, a.sshLogPane = true, id, codePane{}
	delete(a.copied, "ssh-log")
}

func (a *App) openSSHRemove(id string) {
	a.sshRemoveOpen, a.sshRemoveID, a.sshCleanupRemote = true, id, false
}

func (a *App) sshHostDialogs(c *native.Context, snap state.AppSnapshot) {
	find := func(id string) (sshhost.HostView, bool) {
		i := slices.IndexFunc(snap.SSHHosts, func(host sshhost.HostView) bool { return host.Config.ID == id })
		if i < 0 {
			return sshhost.HostView{}, false
		}
		return snap.SSHHosts[i], true
	}
	modalDialog(c, "ssh-logs", &a.sshLogOpen, func() {
		host, _ := find(a.sshLogID)
		width, _ := c.Size()
		native.Column(c).Width(min(620, max(0, width-56))).Gap(theme.Space3).Children(func() {
			subheading(c, "SSH 日志 · "+cmp.Or(host.Config.Name, a.sshLogID))
			banner(c, host.LastError, bad)
			if host.DeployNote != "" {
				muted(c, host.DeployNote).Selectable()
			}
			log := strings.Join(host.RecentStderr, "\n")
			if log == "" {
				muted(c, "暂无 SSH 日志")
			} else {
				a.codeBlock(c, &a.sshLogPane, log, codeBlockOptions{
					Key: "ssh-stderr", Title: "SSH 日志输出", Badge: "log", Label: "SSH 日志内容", LineNumbers: true, Height: 340,
					CopyID: "ssh-log", CopyLabel: "复制日志", CopyToast: "已复制 SSH 日志",
				})
			}
			native.Row(c).FillWidth().Justify(native.End).Gap(theme.Space2).Children(func() {
				if secondary(c, "关闭", false) {
					a.sshLogOpen = false
				}
			})
		})
	})
	modalDialog(c, "ssh-remove", &a.sshRemoveOpen, func() {
		host, found := find(a.sshRemoveID)
		width, _ := c.Size()
		native.Column(c).Width(min(440, max(0, width-56))).Gap(theme.Space3).Children(func() {
			subheading(c, "移除 SSH 云主机")
			text(c, fmt.Sprintf("从设备列表移除「%s」？", cmp.Or(host.Config.Name, a.sshRemoveID)))
			native.Checkbox(c.Key("cleanup-remote"), &a.sshCleanupRemote, "同时卸载远端服务并清理远端配置/二进制")
			native.Row(c).FillWidth().Justify(native.End).Gap(theme.Space2).Children(func() {
				if secondary(c, "取消", false) {
					a.sshRemoveOpen = false
				}
				if danger(c, "移除云主机", !found || host.Source == "config" || sshDisabled(snap)) {
					a.store.DeleteSSHHost(a.sshRemoveID, a.sshCleanupRemote)
					a.sshRemoveOpen = false
				}
			})
		})
	})
}
