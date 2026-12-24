package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func TestBuiltInIconsRender(t *testing.T) {
	icons := []struct {
		name string
		art  *native.SVG
	}{
		{"device", iconDevice}, {"task", iconTask}, {"plugin", iconPlugin}, {"settings", iconSettings},
		{"plus", iconPlus}, {"copy", iconCopy}, {"check", iconCheck}, {"refresh", iconRefresh},
		{"pause", iconPause}, {"play", iconPlay}, {"more", iconMore}, {"terminal", iconTerminal},
		{"pipeline", iconPipeline}, {"codex", iconCodex}, {"desktop", iconDesktop}, {"warning", iconWarning},
		{"search", iconSearch}, {"folder", iconFolder}, {"host", iconHost}, {"worker", iconWorker},
		{"control", iconControl}, {"arrow", iconArrow}, {"sun", iconSun}, {"moon", iconMoon},
		{"orbit", iconOrbit}, {"sparkle", iconSparkle}, {"cursor", iconCursor},
	}
	const cell = 24
	img := native.Render(func(c *native.Context) {
		c.SetTheme(theme.Native())
		native.Row(c).Fill().Background(theme.Page).Children(func() {
			for _, icon := range icons {
				native.Box(c.Key(icon.name)).Size(cell, cell).Shrink(0).Center().Children(func() {
					native.Icon(c, icon.art).Size(16, 16).TextColor(theme.Forest)
				})
			}
		})
	}, cell*len(icons), cell, 1)
	background := img.RGBAAt(0, 0)
	for i, icon := range icons {
		pixels := 0
		for y := 3; y < cell-3; y++ {
			for x := i*cell + 3; x < (i+1)*cell-3; x++ {
				if img.RGBAAt(x, y) != background {
					pixels++
				}
			}
		}
		if pixels < 8 {
			t.Errorf("%s did not draw a visible icon (%d pixels)", icon.name, pixels)
		}
	}
}

const (
	firstFixtureJob  = "00000000000000000000000000000001"
	secondFixtureJob = "00000000000000000000000000000002"
)

func desktopFixture() state.AppSnapshot {
	return state.AppSnapshot{
		Ready: true, Connection: state.Connected,
		Prefs:    host.DesktopConfig{Onboarded: true, Mode: host.Host},
		NodeName: "本地工作站", HubName: "开发主机", HubURL: "http://127.0.0.1:7788",
		Runtime: host.LocalRuntimeStatus{Mode: host.Host, HubRunning: true, WorkerRunning: true, NodeID: "local"},
		Nodes: []state.Node{
			{ID: "runner", Name: "构建设备", OS: "linux", Arch: "amd64", Online: true},
			{ID: "local", Name: "本地工作站", OS: "windows", Arch: "amd64", Online: true},
		},
		Jobs: []state.Job{
			{ID: firstFixtureJob, NodeID: "runner", Kind: protocol.Command, Command: "go test", Status: protocol.Succeeded},
			{ID: secondFixtureJob, NodeID: "local", Kind: protocol.Command, Command: "go build", Status: protocol.Running},
		},
		SelectedJobID: firstFixtureJob,
		SelectedJob: &protocol.JobRecord{
			JobID: firstFixtureJob, NodeID: "runner", Status: protocol.Succeeded,
			Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
		},
		Plugins: []host.PluginState{
			{Name: "playwright", Label: "浏览器插件", Description: "控制浏览器", Tools: []string{"npx"}},
		},
		Doctor: host.DoctorReport{Tools: []host.ToolState{{Name: "npx", Status: host.ToolReady}}},
	}
}

func shellTester(app *App, fixture state.AppSnapshot, width, height int) *native.Tester {
	return native.NewTester(func(c *native.Context) {
		snap := fixture
		current := app.store.Snapshot()
		if current.Prefs.Theme != "" {
			snap.Prefs.Theme = current.Prefs.Theme
		}
		c.SetTheme(app.nativeTheme(resolveDark(c, snap.Prefs.Theme)))
		snap.JobFilter, snap.SessionFilter = current.JobFilter, current.SessionFilter
		app.shell(c, snap)
	}, width, height)
}

func TestAppearanceThemeControls(t *testing.T) {
	store := &state.AppStore{}
	app := New(store, nil, nil)
	app.page = settingsPage
	tester := shellTester(app, desktopFixture(), 1200, 820)
	assertAppearance := func(mode host.ThemeMode, dark bool) {
		t.Helper()
		label := "切换为深色主题"
		if dark {
			label = "切换为浅色主题"
		}
		if got := host.NormalizeTheme(store.Snapshot().Prefs.Theme); got != mode {
			t.Fatalf("mode = %q, want %q", got, mode)
		}
		if shortcut, ok := tester.AccessByRole(native.RoleButton, label); !ok || shortcut.Bounds.W != 30 || shortcut.Bounds.H != 30 {
			t.Fatalf("missing theme shortcut %q: %+v", label, shortcut)
		}
		assertThemePixel(t, tester, 215, 400, theme.For(dark).Page)
		assertThemePixel(t, tester, 2, 400, theme.For(dark).SidebarBg)
	}
	assertAppearance(host.ThemeSystem, false)
	tester.SetDark(true)
	assertAppearance(host.ThemeSystem, true)
	clickControl(t, tester, native.RoleRadio, "浅色")
	assertAppearance(host.ThemeLight, false)
	clickControl(t, tester, native.RoleRadio, "深色")
	assertAppearance(host.ThemeDark, true)
	tester.SetDark(false)
	assertAppearance(host.ThemeDark, true)
	clickControl(t, tester, native.RoleButton, "切换为浅色主题")
	assertAppearance(host.ThemeLight, false)
	clickControl(t, tester, native.RoleButton, "切换为深色主题")
	assertAppearance(host.ThemeDark, true)
	clickControl(t, tester, native.RoleRadio, "跟随系统")
	assertAppearance(host.ThemeSystem, false)
	tester.SetDark(true)
	assertAppearance(host.ThemeSystem, true)
}

func assertThemePixel(t *testing.T, tester *native.Tester, x, y int, want native.Color) {
	t.Helper()
	got := tester.Image().RGBAAt(x, y)
	if got.R != want.R || got.G != want.G || got.B != want.B || got.A != want.A {
		t.Fatalf("pixel at (%d, %d) = %v, want %v", x, y, got, want)
	}
}

func TestDarkSidebarBrandMarkIsTransparent(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Prefs.Theme = host.ThemeDark
	tester := shellTester(app, snap, 1080, 740)
	const size = 34
	for _, corner := range [][2]int{{0, 0}, {size - 3, 0}, {0, size - 3}, {size - 3, size - 3}} {
		for dx := range 3 {
			for dy := range 3 {
				assertThemePixel(t, tester, theme.Space3+corner[0]+dx, theme.Gap+corner[1]+dy, theme.Dark.SidebarBg)
			}
		}
	}
	img := tester.Image()
	greenPixels := 0
	for y := theme.Gap; y < theme.Gap+size; y++ {
		for x := theme.Space3; x < theme.Space3+size; x++ {
			pixel := img.RGBAAt(x, y)
			if pixel.R >= 225 && pixel.G >= 225 && pixel.B >= 225 {
				t.Fatalf("opaque light tile pixel at (%d, %d): %v", x, y, pixel)
			}
			if pixel.G > 90 && pixel.G > pixel.R && pixel.G > pixel.B {
				greenPixels++
			}
		}
	}
	if greenPixels < 150 {
		t.Fatalf("brand mark did not draw enough visible green pixels: %d", greenPixels)
	}
}

func TestModalDialogTheme(t *testing.T) {
	for _, dark := range []bool{false, true} {
		t.Run(fmt.Sprintf("dark=%t", dark), func(t *testing.T) {
			open := true
			colors := theme.NativeFor(dark)
			tester := native.NewTester(func(c *native.Context) {
				c.SetTheme(colors)
				modalDialog(c, "theme-dialog", &open, func() {
					native.Box(c).Size(300, 100)
				})
			}, 640, 440)
			panel, ok := tester.AccessByRole(native.RoleDialog, "")
			if !ok {
				t.Fatal("modal panel is missing")
			}
			p := theme.For(dark)
			x, y := int(panel.Bounds.X+panel.Bounds.W/2), int(panel.Bounds.Y)
			assertThemePixel(t, tester, x, y+theme.Space2, p.ModalBg)
			edge := p.ModalBg
			if dark {
				edge = p.Line
			}
			assertThemePixel(t, tester, x, y, edge)
			tester.Key(0, native.KeyEscape)
			if open {
				t.Fatal("Escape should dismiss the styled modal")
			}
		})
	}
}

func TestAppViewFollowsSystemAppearance(t *testing.T) {
	store := &state.AppStore{}
	app := New(store, nil, nil)
	tester := native.NewTester(app.View, 860, 640)
	assertThemePixel(t, tester, 0, 0, theme.Light.Page)
	tester.SetDark(true)
	assertThemePixel(t, tester, 0, 0, theme.Dark.Page)
	store.SetTheme(host.ThemeLight)
	tester.Frame()
	assertThemePixel(t, tester, 0, 0, theme.Light.Page)
	store.SetTheme(host.ThemeSystem)
	tester.Frame()
	assertThemePixel(t, tester, 0, 0, theme.Dark.Page)
}

func click(t *testing.T, tester *native.Tester, label string) {
	t.Helper()
	if err := tester.Click(label); err != nil {
		t.Fatalf("%v; visible labels: %v", err, tester.Texts())
	}
}

func clickControl(t *testing.T, tester *native.Tester, role native.Role, label string) {
	t.Helper()
	control, ok := tester.AccessByRole(role, label)
	if !ok || control.Bounds.W == 0 || control.Bounds.H == 0 || control.Disabled {
		t.Fatalf("control %q is unavailable: %+v", label, control)
	}
	bounds := control.Bounds
	tester.ClickAt(bounds.X+bounds.W/2, bounds.Y+bounds.H/2)
}

func requireText(t *testing.T, tester *native.Tester, label string) {
	t.Helper()
	if !tester.HasText(label) {
		t.Fatalf("missing %q in %v", label, tester.Texts())
	}
}

func TestAddDeviceMotion(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Runtime.Addresses = []string{snap.HubURL}
	snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		native.Box(c).Fill().Background(theme.Page)
		app.pairDialog(c, snap)
	}, 800, 780)
	dialog := func() native.Rect {
		t.Helper()
		d, ok := tester.AccessByRole(native.RoleDialog, "")
		if !ok {
			t.Fatal("missing add device dialog")
		}
		return d.Bounds
	}
	background := func() uint8 { return tester.Image().RGBAAt(10, 10).R }
	clear := background()
	app.pairOpen = true
	tester.Frame()
	start := dialog()
	tester.Advance(60 * time.Millisecond)
	mid, dimming := dialog(), background()
	tester.Advance(240 * time.Millisecond)
	tester.Frame()
	end, dim := dialog(), background()
	if !(start.Y > mid.Y && mid.Y > end.Y && clear > dimming && dimming > dim) {
		t.Fatalf("expected lift and fade: y %v → %v → %v, backdrop %d → %d → %d", start.Y, mid.Y, end.Y, clear, dimming, dim)
	}

	bounds := func(role native.Role, label string) native.Rect {
		t.Helper()
		control, ok := tester.AccessByRole(role, label)
		if !ok {
			t.Fatalf("missing %q", label)
		}
		return control.Bounds
	}
	sshTab := bounds(native.RoleTab, "SSH 云主机")
	track := bounds(native.RoleRadioGroup, "加入方式")
	checkLayout := func() {
		t.Helper()
		if d := dialog(); d != end {
			t.Fatalf("switching tabs moved the dialog: %v → %v", end, d)
		}
		if tab := bounds(native.RoleTab, "SSH 云主机"); tab != sshTab {
			t.Fatalf("device tab moved: %v → %v", sshTab, tab)
		}
		if app.deviceTab == 0 {
			if row := bounds(native.RoleRadioGroup, "加入方式"); row != track {
				t.Fatalf("join methods moved: %v → %v", track, row)
			}
		}
	}
	clickControl(t, tester, native.RoleRadio, "安全邀请")
	tester.Advance(60 * time.Millisecond)
	checkLayout()
	img := tester.Image()
	y := int(track.Y) + 7
	slider := 0
	for x := int(track.X); x < int(track.X+track.W); x++ {
		p := img.RGBAAt(x, y)
		if p.R == theme.Surface.R && p.G == theme.Surface.G && p.B == theme.Surface.B {
			slider++
		}
	}
	if slider < 20 {
		t.Fatalf("slider left the track: %d pixels", slider)
	}
	for _, label := range []string{"Linux 命令行加入", "桌面端配对", "安全邀请"} {
		clickControl(t, tester, native.RoleRadio, label)
		checkLayout()
		tester.Advance(35 * time.Millisecond)
		checkLayout()
	}
	for _, label := range []string{"SSH 云主机", "局域网配对"} {
		clickControl(t, tester, native.RoleTab, label)
		checkLayout()
		tester.Advance(60 * time.Millisecond)
		checkLayout()
	}
	tester.Advance(300 * time.Millisecond)
	checkLayout()
	requireText(t, tester, "生成一次性邀请")

	tester.Key(0, native.KeyEscape)
	tester.Advance(40 * time.Millisecond)
	if fading := background(); app.pairOpen || fading <= dim || fading >= clear {
		t.Fatalf("Escape should dismiss immediately and fade out: open=%t, backdrop=%d", app.pairOpen, fading)
	}
	tester.Advance(150 * time.Millisecond)
	tester.SetPreferences(native.Preferences{ReduceMotion: true})
	app.pairTab, app.pairOpen = 0, true
	tester.Frame()
	still := dialog()
	tester.Advance(250 * time.Millisecond)
	if still != dialog() {
		t.Fatalf("dialog moved with reduced motion: %v → %v", still, dialog())
	}
}

func TestAddDeviceSSHForm(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.SSHConfigEntries = []sshconn.SSHConfigEntry{{
		Alias: "builder", HostName: "build.example", Port: 2222, User: "deploy",
		IdentityFiles: []string{"/keys/build"}, ProxyJump: "gateway",
	}}
	snap.SSHSettings = sshhost.Settings{EffectiveBinaryMirrorURL: "https://mirror.example/banyan", SecretBackend: "test-store"}
	app.pairOpen = true
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, snap)
	}, 1080, 950)
	requireText(t, tester, "局域网配对")
	clickControl(t, tester, native.RoleTab, "SSH 云主机")
	for _, label := range []string{"主机地址", "用户名", "端口", "SSH Agent", "私钥文件", "账号密码", "高级设置", "测试连接", "仅保存", "保存并连接"} {
		requireText(t, tester, label)
	}
	for _, label := range []string{"节点 ID", "名称", "SSH 配置别名", "全局默认下载镜像"} {
		if _, ok := tester.Find(label); ok {
			t.Fatalf("advanced field %q is visible on the initial form", label)
		}
	}
	click(t, tester, "从 ~/.ssh/config 导入")
	click(t, tester, "builder")
	form := app.sshForm
	if form.SSHConfigAlias != "builder" || form.Host != "build.example" || form.port != "2222" ||
		form.User != "deploy" || form.KeyPath != "/keys/build" || form.ProxyJump != "gateway" {
		t.Fatalf("import did not fill the form: %+v", form)
	}
	requireText(t, tester, "私钥口令")
	if req, valid := form.request(snap); !valid || req.ID != "ssh-builder" || req.Name != "builder" || req.AuthType != "key" {
		t.Fatalf("imported host should be ready to save: %+v", req)
	}
	if save, ok := tester.AccessByRole(native.RoleButton, "保存并连接"); !ok || save.Disabled {
		t.Fatal("import should not require entering a node ID")
	}
	host, ok := tester.Find("主机地址")
	if !ok {
		t.Fatal("missing SSH form")
	}
	click(t, tester, "高级设置")
	tester.Advance(300 * time.Millisecond)
	tester.Scroll(host.X+10, host.Y+10, 0, 1600)
	click(t, tester, "全局默认下载镜像")
	for _, label := range []string{"https://mirror.example/banyan", "凭据后端 · test-store", "保存默认镜像", "恢复默认"} {
		requireText(t, tester, label)
	}
}

func TestSSHQuickAddress(t *testing.T) {
	snap := desktopFixture()
	app := New(&state.AppStore{}, nil, nil)
	form := newSSHHostForm(snap, sshhost.HostView{})
	app.pairOpen, app.deviceTab, app.sshForm = true, 1, form
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, snap)
	}, 800, 650)
	if _, ok := tester.Find("从 ~/.ssh/config 导入"); ok {
		t.Fatal("empty SSH config should not add a menu")
	}
	clickControl(t, tester, native.RoleTextField, "主机地址")
	tester.Type("deploy@build.example:2222")
	before, valid := form.request(snap)
	if !valid || before.Host != "build.example" || before.User != "deploy" || before.Port != 2222 ||
		before.ID != "ssh-build.example" || before.Name != "build.example" || form.Host != "deploy@build.example:2222" {
		t.Fatalf("quick address before blur: %+v", before)
	}
	if save, ok := tester.AccessByRole(native.RoleButton, "保存并连接"); !ok || save.Disabled {
		t.Fatal("quick address should enable saving before focus leaves the field")
	}
	input := form.testInput()
	clickControl(t, tester, native.RoleTextField, "用户名")
	if form.Host != before.Host || form.User != before.User || form.port != "2222" || input != form.testInput() {
		t.Fatal("leaving the address should split it without changing the test target")
	}
	form.port = "65536"
	tester.Frame()
	requireText(t, tester, "端口应为 1 到 65535 之间的整数")
	if test, ok := tester.AccessByRole(native.RoleButton, "测试连接"); !ok || !test.Disabled {
		t.Fatal("invalid port should disable testing")
	}
}

func TestSSHHostFormDefaults(t *testing.T) {
	snap := desktopFixture()
	snap.Nodes = append(snap.Nodes, state.Node{ID: "ssh-build"})
	snap.SSHHosts = []sshhost.HostView{{Config: config.SSHHostConfig{ID: "ssh-build-2"}}}
	f := newSSHHostForm(snap, sshhost.HostView{})
	f.Host = "build"
	if req, ok := f.request(snap); !ok || req.ID != "ssh-build-3" || req.Port != 0 || req.User != "" {
		t.Fatalf("automatic ID or SSH defaults: %+v", req)
	}
	f.Host = "deploy@[2001:db8::1]:2200"
	if req, ok := f.request(snap); !ok || req.Host != "2001:db8::1" || req.Port != 2200 || req.ID != "ssh-2001-db8-1" {
		t.Fatalf("IPv6 address: %+v", req)
	}
	f.ID, f.Name, f.Host, f.SSHConfigAlias = "custom", "构建机", "", "build"
	if req, ok := f.request(snap); !ok || req.ID != "custom" || req.Name != "构建机" || req.Host != "" {
		t.Fatalf("alias-only connection with overrides: %+v", req)
	}
	f.SSHConfigAlias = ""
	for _, address := range []string{"", "host:0", "host:65536", "user@", "@host", "user:password@host", "ssh host", "host:bad", "[::1", "[host:22]:2200", "user@host@other:22"} {
		f.Host = address
		if _, ok := f.request(snap); ok {
			t.Errorf("accepted invalid address %q", address)
		}
	}
}

func TestSSHQuickAddressEdit(t *testing.T) {
	cfg := config.SSHHostConfig{ID: "stable", Host: "[::1]", User: "deploy", SecretRef: "saved", HostKeyFingerprint: "known"}
	f := newSSHHostForm(desktopFixture(), sshhost.HostView{Config: cfg})
	if req, ok := f.request(state.AppSnapshot{}); !ok || req.SecretRef != "saved" || req.HostKeyFingerprint != "known" {
		t.Fatal("opening an existing IPv6 host should retain its credentials and fingerprint")
	}
	f.Host = "new@other.example:2200"
	if req, ok := f.request(state.AppSnapshot{}); !ok || req.ID != "stable" || req.SecretRef != "" || req.HostKeyFingerprint != "" {
		t.Fatal("changing the destination should preserve the ID and discard credentials and trust")
	}
}

func TestSSHTestHostKeyFeedback(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	form := newSSHHostForm(snap, sshhost.HostView{})
	form.ID, form.Host = "cloud", "build.example"
	input := form.testInput()
	form.tested = &input
	form.showTestResult = true
	snap.SSHTestResult = &sshhost.TestResult{
		HostKeyStatus: "untrusted", HostKeyType: "ssh-ed25519", HostKeyFingerprint: "SHA256:sample", HostKeyAuthorized: "test-key",
	}
	app.pairOpen, app.deviceTab, app.sshForm = true, 1, form
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, snap)
	}, 1080, 900)
	requireText(t, tester, "首次连接，请核对主机指纹")
	tester.Advance(300 * time.Millisecond)
	requireText(t, tester, "ssh-ed25519 SHA256:sample")
	if button, ok := tester.AccessByRole(native.RoleButton, "保存并连接"); !ok || !button.Disabled {
		t.Fatal("an unconfirmed host key must block save and connect")
	}
	clickControl(t, tester, native.RoleCheckBox, "确认并信任此主机指纹")
	if button, ok := tester.AccessByRole(native.RoleButton, "保存并连接"); !ok || button.Disabled {
		t.Fatal("confirmed host key should allow save and connect")
	}
	snap.SSHTestResult.HostKeyStatus = "mismatch"
	tester.Frame()
	requireText(t, tester, "主机指纹不匹配。请先核实主机身份。")
	if _, ok := tester.AccessByRole(native.RoleCheckBox, "确认并信任此主机指纹"); ok {
		t.Fatal("a mismatched host key cannot be trusted from the form")
	}
	if button, ok := tester.AccessByRole(native.RoleButton, "仅保存"); !ok || !button.Disabled {
		t.Fatal("a mismatched host key must block saving")
	}
}

func TestSSHDeviceCardsAndDialogs(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Nodes = append(snap.Nodes, state.Node{ID: "offline", Name: "旧注册记录"})
	snap.SSHHosts = []sshhost.HostView{
		{Config: config.SSHHostConfig{ID: "runner", Mode: "direct"}, State: sshhost.Running, Source: "config"},
		{Config: config.SSHHostConfig{ID: "offline", Name: "云端构建", Host: "build.example", User: "deploy"},
			State: sshhost.Reconnecting, DeployNote: "正在重试", LastError: "连接超时", RecentStderr: []string{"retrying SSH"}},
	}
	tester := shellTester(app, snap, 1080, 900)
	for _, label := range []string{"SSH 直连", "重连中", "连接超时"} {
		requireText(t, tester, label)
	}
	if tester.HasText("旧注册记录") {
		t.Fatal("offline SSH host should occupy a single card")
	}
	click(t, tester, "构建设备")
	click(t, tester, "SSH 管理")
	requireText(t, tester, "来自 banyan.json")
	for _, label := range []string{"编辑配置", "移除云主机"} {
		if item, ok := tester.AccessByRole(native.RoleMenuItem, label); !ok || !item.Disabled {
			t.Fatalf("config-managed host action %q should be disabled", label)
		}
	}
	tester.Key(0, native.KeyEscape)
	click(t, tester, "关闭")
	click(t, tester, "云端构建")
	for _, label := range []string{"SSH 穿透", "deploy@build.example:22", "正在重试", "断开"} {
		requireText(t, tester, label)
	}
	click(t, tester, "SSH 日志")
	if log, ok := tester.AccessByRole(native.RoleTextField, "SSH 日志内容"); !ok || !log.ReadOnly {
		t.Fatal("SSH log should be available in a read-only editor")
	}
	click(t, tester, "复制日志")
	if got := tester.Clipboard(); got != "retrying SSH" {
		t.Fatalf("copied log = %q", got)
	}
	click(t, tester, "关闭")
	click(t, tester, "云端构建")
	click(t, tester, "移除")
	requireText(t, tester, "移除 SSH 云主机")
	requireText(t, tester, "同时卸载远端服务并清理远端配置/二进制")
	click(t, tester, "取消")
	click(t, tester, "云端构建")
	click(t, tester, "编辑")
	requireText(t, tester, "编辑 SSH 云主机")
	click(t, tester, "高级设置")
	tester.Advance(300 * time.Millisecond)
	if id, ok := tester.AccessByRole(native.RoleTextField, "节点 ID"); !ok || !id.Disabled {
		t.Fatal("the node ID must be locked when editing an SSH host")
	}
}

func TestSmoothSegmented(t *testing.T) {
	selected, disabled := 0, false
	var changes []int
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(theme.Native())
		native.Column(c).Fill().Background(theme.Page).Padding(8).Children(func() {
			if smoothSegmented(c, "test-segments", &selected, "Task type", disabled, "One", "Two", "Long third option").Changed() {
				changes = append(changes, selected)
			}
		})
	}, 400, 72)

	if _, ok := tester.AccessByRole(native.RoleRadioGroup, "Task type"); !ok {
		t.Fatal("segmented control lost its radio group label")
	}
	assertIndicatorSlides(t, tester, native.RoleRadio, theme.Surface, 4)
	third, _ := tester.AccessByRole(native.RoleRadio, "Long third option")
	if selected != 2 || !third.Checked {
		t.Fatalf("click selected %d, third segment checked: %t", selected, third.Checked)
	}
	tester.Key(0, native.KeyLeft)
	if selected != 1 || !tester.Focused("Two") {
		t.Fatalf("left arrow selected %d, second segment focused: %t", selected, tester.Focused("Two"))
	}

	disabled = true
	tester.Frame()
	first, ok := tester.AccessByRole(native.RoleRadio, "One")
	if !ok || !first.Disabled {
		t.Fatal("disabled state did not reach the segments")
	}
	tester.ClickAt(first.Bounds.X+first.Bounds.W/2, first.Bounds.Y+first.Bounds.H/2)
	tester.Key(0, native.KeyTab)
	tester.Key(0, native.KeyRight)
	if selected != 1 || !slices.Equal(changes, []int{2, 1}) || tester.Focused("Two") || tester.Focused("One") || tester.Focused("Long third option") {
		t.Fatalf("disabled control took input or Changed reported the wrong choices: %v", changes)
	}
}

func TestSmoothTabs(t *testing.T) {
	selected := 0
	var changes []int
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(theme.Native())
		native.Column(c).Fill().Background(theme.Page).Padding(8).Children(func() {
			if smoothTabs(c, "test-tabs", &selected, "One", "Two", "Long third option").FillWidth().Changed() {
				changes = append(changes, selected)
			}
		})
	}, 400, 72)

	if _, ok := tester.AccessByRole(native.RoleTabList, ""); !ok {
		t.Fatal("missing tab list")
	}
	assertIndicatorSlides(t, tester, native.RoleTab, theme.Forest, -1)
	third, _ := tester.AccessByRole(native.RoleTab, "Long third option")
	if selected != 2 || !third.Selected {
		t.Fatalf("click selected %d, third tab selected for assistive technology: %t", selected, third.Selected)
	}
	tester.Key(0, native.KeyLeft)
	if selected != 1 || !tester.Focused("Two") {
		t.Fatalf("left arrow selected %d, second tab focused: %t", selected, tester.Focused("Two"))
	}
	tester.Key(0, native.KeyHome)
	if selected != 0 || !tester.Focused("One") || !slices.Equal(changes, []int{2, 1, 0}) {
		t.Fatalf("Home selected %d, first tab focused: %t, Changed: %v", selected, tester.Focused("One"), changes)
	}
}

func assertIndicatorSlides(t *testing.T, tester *native.Tester, role native.Role, color native.Color, yOffset int) {
	t.Helper()
	first, ok := tester.AccessByRole(role, "One")
	if !ok {
		t.Fatal("missing first control")
	}
	y := int(first.Bounds.Y) + yOffset
	if yOffset < 0 {
		y += int(first.Bounds.H)
	}
	span := func() (left, right int) {
		img := tester.Image()
		left = img.Bounds().Max.X
		for x := 0; x < img.Bounds().Max.X; x++ {
			if p := img.RGBAAt(x, y); p.R == color.R && p.G == color.G && p.B == color.B && p.A == color.A {
				left, right = min(left, x), x+1
			}
		}
		return left, right
	}
	start, startRight := span()
	if start < int(first.Bounds.X) || startRight > int(first.Bounds.X+first.Bounds.W)+1 || start >= startRight {
		t.Fatalf("initial indicator [%d, %d) lies outside the first control %v", start, startRight, first.Bounds)
	}
	click(t, tester, "Long third option")
	if left, right := span(); left != start || right != startRight {
		t.Fatalf("indicator did not start from its matched predecessor: [%d, %d), want [%d, %d)", left, right, start, startRight)
	}
	if role == native.RoleRadio {
		// The new segment paints the slider over the old segment's area at the start.
		// Its predecessor's label should remain visible over that moving surface.
		img := tester.Image()
		ink := 0
		for py := int(first.Bounds.Y) + 6; py < int(first.Bounds.Y+first.Bounds.H)-6; py++ {
			for px := start + 6; px < startRight-6; px++ {
				if p := img.RGBAAt(px, py); p.R < 100 && p.G < 120 && p.B < 100 {
					ink++
				}
			}
		}
		if ink == 0 {
			t.Fatal("moving slider painted over the previous segment's label")
		}
	}
	tester.Advance(50 * time.Millisecond)
	mid, _ := span()
	tester.Advance(time.Second)
	end, endRight := span()
	third, ok := tester.AccessByRole(role, "Long third option")
	if !ok {
		t.Fatal("missing third control")
	}
	if end < int(third.Bounds.X) || endRight > int(third.Bounds.X+third.Bounds.W)+1 || !(start < mid && mid < end) {
		t.Fatalf("indicator did not slide into %v: start %d, intermediate %d, end [%d, %d)", third.Bounds, start, mid, end, endRight)
	}
	if endRight-end <= startRight-start {
		t.Fatal("indicator did not grow to fit the longer label")
	}
}

func TestUnifiedTitleBarClearance(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	windows := native.TitleBar{Height: 32, Right: 138, Bottom: 32}
	shell := shellTester(app, desktopFixture(), 1200, 820)
	shell.SetTitleBar(windows)
	if bounds, ok := shell.Find("添加设备"); !ok || bounds.Y < 32 {
		t.Errorf("Windows add device button: found = %t, Y = %v, want Y >= 32", ok, bounds.Y)
	}
	if bounds, ok := shell.Find("banyan"); !ok || bounds.Y >= 32 {
		t.Errorf("Windows sidebar brand: found = %t, Y = %v, want Y < 32", ok, bounds.Y)
	}

	onboarding := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.onboarding(c, state.AppSnapshot{Ready: true})
	}, 900, 740)
	onboarding.SetTitleBar(windows)
	if bounds, ok := onboarding.Find("banyan"); !ok || bounds.Y < 32 {
		t.Errorf("Windows onboarding brand: found = %t, Y = %v, want Y >= 32", ok, bounds.Y)
	}

	shell.SetTitleBar(native.TitleBar{Height: 38, Left: 78, Bottom: 28})
	if bounds, ok := shell.Find("banyan"); !ok || bounds.Y < 38 {
		t.Errorf("macOS sidebar brand: found = %t, Y = %v, want Y >= 38", ok, bounds.Y)
	}
}

func TestOnboardingRoleCard(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.form.mode = host.Worker
	snap := state.AppSnapshot{Ready: true, NodeName: "本地工作站", ListenAddr: "0.0.0.0:7788", Discovering: true}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.onboarding(c, snap)
	}, 1280, 740)
	requireText(t, tester, "正在查找局域网中的主机")
	for _, role := range []string{"主机模式", "副机模式", "远程控制"} {
		requireText(t, tester, role)
	}
	var rowY float32
	for i, description := range []string{
		"在这台电脑调度并执行任务", "加入已有主机，分担任务执行", "连接已有主机，管理设备与任务",
	} {
		bounds, ok := tester.Find(description)
		if !ok || bounds.W < 150 || bounds.H <= 0 || bounds.H > 48 {
			t.Errorf("role description %q: found = %t, bounds = %+v, want compact card description", description, ok, bounds)
		}
		if i == 0 {
			rowY = bounds.Y
		} else if bounds.Y < rowY-2 || bounds.Y > rowY+2 {
			t.Errorf("role description %q Y = %v, want horizontal row near %v", description, bounds.Y, rowY)
		}
	}
	clickControl(t, tester, native.RoleRadio, "访问密钥")
	requireText(t, tester, "访问密钥")
	clickControl(t, tester, native.RoleRadio, "配对码")
	requireText(t, tester, "6 位配对码")
	// Click the description, away from the role title and badge.
	click(t, tester, "在这台电脑调度并执行任务")
	if app.form.mode != host.Host || app.form.name != snap.NodeName {
		t.Fatalf("role card did not select the host: %+v", app.form)
	}
	requireText(t, tester, "启动主机")
	if tester.HasText("0.0.0.0:7788") {
		t.Fatal("listen address should start collapsed")
	}
	click(t, tester, "高级网络与中继设置")
	requireText(t, tester, "监听地址")
}

func TestDeviceIdentity(t *testing.T) {
	snap := desktopFixture()
	snap.Nodes[0].RemoteAddr = "192.0.2.10"
	app := New(&state.AppStore{}, nil, nil)
	tester := shellTester(app, snap, 1200, 820)
	for _, label := range []string{"主机模式", "主机已连接", "开发主机", "127.0.0.1:7788", "本机"} {
		requireText(t, tester, label)
	}
	click(t, tester, "构建设备")
	requireText(t, tester, "副机")
	requireText(t, tester, "runner · 192.0.2.10")
}

func TestControlRoleSwitch(t *testing.T) {
	for _, address := range []string{"http://localhost:7788", "https://hub.example:7788"} {
		t.Run(address, func(t *testing.T) {
			snap := desktopFixture()
			snap.Prefs.Mode, snap.HubURL = host.Control, address
			app := New(&state.AppStore{}, nil, nil)
			tester := shellTester(app, snap, 1200, 820)
			requireText(t, tester, "远程控制")
			requireText(t, tester, "主机已连接")
			clickControl(t, tester, native.RoleButton, "远程控制")
			if !app.editingRole || app.form.mode != host.Control || app.form.address != address {
				t.Fatal("sidebar role button did not open the current connection for editing")
			}
		})
	}
}

func TestHostOnlySidebarAndServices(t *testing.T) {
	for _, external := range []bool{false, true} {
		snap := desktopFixture()
		snap.Prefs.LocalWorker = false
		snap.Runtime.ExternalHub, snap.Runtime.WorkerRunning = external, false
		app := New(&state.AppStore{}, nil, nil)
		tester := shellTester(app, snap, 1200, 820)
		requireText(t, tester, "主机模式")
		requireText(t, tester, "切换")
		requireText(t, tester, "仅调度 · 未启用本机接单")
		if external {
			requireText(t, tester, "已连本机主机")
			requireText(t, tester, "本机 Hub 运行中（外部服务）")
		} else {
			requireText(t, tester, "主机已连接")
			requireText(t, tester, "主机运行中")
		}
		clickControl(t, tester, native.RoleButton, "主机模式")
		if !app.editingRole || app.form.mode != host.Host || app.form.localWorker {
			t.Fatal("sidebar mode button did not open the current Host preferences")
		}
	}
}

func TestDeviceActions(t *testing.T) {
	for _, label := range []string{"查看任务", "派发任务"} {
		t.Run(label, func(t *testing.T) {
			store := &state.AppStore{}
			app := New(store, nil, nil)
			tester := shellTester(app, desktopFixture(), 1200, 820)
			// The fixture lists the remote device first. The first action
			// on screen belongs to the promoted local device.
			if label == "查看任务" {
				click(t, tester, "本地工作站")
			}
			click(t, tester, label)
			if app.page != jobsPage || store.Snapshot().TaskViewMode != state.TaskViewJobs {
				t.Fatalf("device action did not open the job list: %q, %q", app.page, store.Snapshot().TaskViewMode)
			}
			if label == "查看任务" {
				if filter := store.Snapshot().JobFilter; filter.NodeID != "local" || filter.Status != "" {
					t.Fatalf("wrong device filter: %+v", filter)
				}
			} else {
				requireText(t, tester, "目标设备")
				if !app.tasks.form.open || app.tasks.form.target != "local" {
					t.Fatalf("new task target = %q, open = %t", app.tasks.form.target, app.tasks.form.open)
				}
			}
		})
	}

	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Nodes = snap.Nodes[:1]
	snap.Runtime.WorkerRunning = false
	tester := shellTester(app, snap, 840, 740)
	click(t, tester, "本机管理")
	if menu := tester.Menu(); len(menu) != 3 || menu[1] != "启动本机执行" {
		t.Fatalf("local service fallback menu: %v", menu)
	}
}

func TestNodeCapabilityBadgesAndRefresh(t *testing.T) {
	store := &state.AppStore{}
	app := New(store, nil, nil)
	snap := desktopFixture()
	node := &snap.Nodes[0]
	node.Agents = []protocol.AgentStatus{
		{Name: "claude", Status: protocol.AgentReady},
		{Name: "gemini", Status: protocol.AgentDegraded},
		{Name: "kimi", Status: protocol.AgentUnavailable},
	}
	node.Devices = &protocol.DeviceCapabilities{GPUAvailable: true, DockerReady: true, ADBAuthorized: 2}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.nodeCard(c, snap, *node, false, nil, false, nil)
	}, 600, 580)
	for _, label := range []string{"claude", "gemini · 未就绪", "GPU", "Docker", "ADB · 2 台", "刷新能力"} {
		requireText(t, tester, label)
	}
	if tester.HasText("kimi") {
		t.Fatal("unavailable agent badge was rendered")
	}
	click(t, tester, "刷新能力")
	if notice := store.Snapshot().Notice; notice.Message != "请先连接主机" || !notice.Error {
		t.Fatalf("refresh button did not call the store: %+v", notice)
	}
	snap.RefreshingNodes = map[string]bool{node.ID: true}
	tester.Frame()
	if button, ok := tester.AccessByRole(native.RoleButton, "正在刷新…"); !ok || !button.Disabled {
		t.Fatalf("refresh button did not show its disabled busy state: %+v", button)
	}
	snap.RefreshingNodes = nil
	node.Online = false
	tester.Frame()
	if button, ok := tester.AccessByRole(native.RoleButton, "刷新能力"); !ok || !button.Disabled || tester.HasText("GPU") {
		t.Fatalf("offline capability controls: %+v, visible labels %v", button, tester.Texts())
	}
}

func TestRemoteAgentTaskSubmission(t *testing.T) {
	online := []protocol.NodeInfo{
		{NodeID: "other", Name: "通用设备", Online: true, Agents: []protocol.AgentStatus{{Name: "codex", Status: protocol.AgentReady}}},
		{NodeID: "runner", Name: "构建设备", Online: true, Agents: []protocol.AgentStatus{
			{Name: "claude", Status: protocol.AgentReady}, {Name: "aider", Status: protocol.AgentReady},
			{Name: "gemini", Status: protocol.AgentDegraded},
		}},
	}
	received := make(chan protocol.RemoteAgentRequest, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: online})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("[]")) })
	mux.HandleFunc("POST /api/jobs/agent", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RemoteAgentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode Agent submission: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- req
		_ = json.NewEncoder(w).Encode(protocol.JobRecord{JobResult: protocol.JobResult{
			JobID: firstFixtureJob, Status: protocol.Succeeded, Agent: req.Agent, Model: req.Model,
		}, Request: protocol.JobRequest{Kind: protocol.RemoteAgent}})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	store, _ := newUIStore(t)
	store.Connect(state.ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test-token"})
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Connection == state.Connected && len(s.Nodes) == 2 })
	app := New(store, nil, nil)
	snap := store.Snapshot()
	app.openTask(snap, "")
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.newTaskDialog(c, snap)
	}, 1100, 1000)
	if app.tasks.form.kind != protocol.RemoteAgent || app.tasks.form.agent != "codex" {
		t.Fatalf("initial form = %+v", app.tasks.form)
	}
	clickControl(t, tester, native.RolePopUpButton, "目标设备")
	click(t, tester, "构建设备")
	if app.tasks.form.target != "runner" || app.tasks.form.agent != "claude" {
		t.Fatalf("form did not select the first ready Agent on the target: %+v", app.tasks.form)
	}
	clickControl(t, tester, native.RolePopUpButton, "Agent")
	requireText(t, tester, "gemini · 未就绪")
	click(t, tester, "aider")
	click(t, tester, "更多选项")
	tester.Advance(300 * time.Millisecond)
	clickControl(t, tester, native.RoleTextField, "模型（可选）")
	tester.Type("test-model")
	clickControl(t, tester, native.RoleTextField, "主机上的仓库路径")
	tester.Type("repo")
	click(t, tester, "带上未提交改动")
	clickControl(t, tester, native.RoleTextField, "任务说明")
	tester.Type("执行测试")
	click(t, tester, "提交任务")
	select {
	case got := <-received:
		if got.Agent != "aider" || got.Model != "test-model" || !got.IncludeOverlay || got.RepoPath != "repo" ||
			got.Prompt != "执行测试" || got.TimeoutSec != 600 || got.Sandbox != "workspace-write" || got.Selector.TargetNode != "runner" {
			t.Fatalf("unexpected Agent request: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Agent request not sent: %+v", app.tasks.form)
	}
}

func TestAgentJobTitles(t *testing.T) {
	const want = "远程 Agent · claude · sonnet"
	if got := jobListTitle(state.Job{Kind: protocol.RemoteAgent, Agent: "claude", Model: "sonnet"}); got != want {
		t.Fatalf("job list title = %q", got)
	}
	job := protocol.JobRecord{Request: protocol.JobRequest{Kind: protocol.RemoteAgent},
		JobResult: protocol.JobResult{Agent: "claude", Model: "sonnet"}}
	if got := sessionCallTitle(job); got != want {
		t.Fatalf("session call title = %q", got)
	}
	if got := jobKind(protocol.RemoteCodex); got != "远程 Codex" {
		t.Fatalf("legacy Codex title = %q", got)
	}
}

func TestCodeBlockCacheAndScrolling(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	var pane codePane
	short := "echo ready"
	content := short
	opts := codeBlockOptions{Title: "终端", MaxHeight: 96, CopyID: "test-code", CopyText: "override"}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.codeBlock(c, &pane, content, opts)
	}, 420, 320)
	first := pane.editor
	if !first.FitContent || first.LineNumbers != editor.LineNumbersOff || first.ViewportHeight() >= 96 {
		t.Fatalf("short block should fit its text: viewport %v", first.ViewportHeight())
	}
	tester.Frame()
	if pane.editor != first {
		t.Fatal("an unchanged code block rebuilt its editor")
	}
	clickControl(t, tester, native.RoleButton, "复制")
	if tester.Clipboard() != opts.CopyText {
		t.Fatalf("copy override = %q", tester.Clipboard())
	}
	tester.Advance(1500 * time.Millisecond)
	var copied bool
	opts.OnCopy = func() { copied = true }
	clickControl(t, tester, native.RoleButton, "复制")
	if !copied || tester.Clipboard() != "override" {
		t.Fatal("custom copy did not take precedence")
	}

	opts.Language, opts.LineNumbers = editor.LanguageFor("sample.sh"), true
	tester.Frame()
	styled := pane.editor
	if styled == first || styled.LineNumbers != editor.LineNumbersOn || styled.Buffer.Language() != opts.Language {
		t.Fatal("editor did not adopt new language and line-number settings")
	}
	opts.Height = 72
	tester.Frame()
	fixed := pane.editor
	if fixed == styled || fixed.FitContent || fixed.ViewportHeight() != 72 {
		t.Fatal("explicit height did not select the fixed viewport")
	}
	content = strings.Repeat(strings.Repeat("x", 100)+"\n", 20) + "last line"
	opts.Height = 0
	tester.Frame()
	preview := pane.editor
	if preview != fixed || preview.FitContent || preview.ViewportHeight() != 96 {
		t.Fatalf("long block should reuse editor and cap its viewport at 96, got reused=%v viewport=%v", preview == fixed, preview.ViewportHeight())
	}
	box, ok := tester.AccessByRole(native.RoleTextField, opts.Title)
	if !ok {
		t.Fatal("preview is missing its fallback title label")
	}
	tester.Wheel(box.Bounds.X+20, box.Bounds.Y+20, 0, 2000)
	last, found := preview.Rect(len(content))
	if preview.ScrollY() <= 0 || !found || float32(preview.ViewportHeight())-(last.Y+last.H) < codeTrackWidth-1 {
		t.Fatalf("last row should scroll into view above the horizontal track: scroll=%v, row=%+v", preview.ScrollY(), last)
	}
}

func TestCodeBlockIncrementalAppendPreservesScroll(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	var pane codePane
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "line %02d\n", i)
	}
	content := b.String()
	opts := codeBlockOptions{Title: "实时日志", Height: 96, FollowEnd: true}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.codeBlock(c, &pane, content, opts)
	}, 420, 320)
	first := pane.editor
	if first.ScrollY() <= 0 {
		t.Fatalf("expected FollowEnd initial scroll, got %v", first.ScrollY())
	}
	// Scroll upward away from bottom; appending should keep editor.State and scroll position.
	first.SetScrollY(0)
	tester.Frame()
	scrolledUp := first.ScrollY()
	content += "line 30\nline 31\n"
	tester.Frame()
	if pane.editor != first {
		t.Fatal("incremental append rebuilt editor.State")
	}
	if !strings.HasSuffix(pane.editor.Buffer.String(), "line 31\n") {
		t.Fatalf("incremental append lost content: tail=%q", pane.editor.Buffer.String())
	}
	if pane.editor.ScrollY() != scrolledUp {
		t.Fatalf("append forced scroll while user scrolled up: got %v want %v", pane.editor.ScrollY(), scrolledUp)
	}
}

func jobCodeBlockFixture() state.AppSnapshot {
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewJobs
	job := snap.SelectedJob
	job.CreatedAt = time.Date(2026, time.December, 4, 9, 42, 17, 0, time.Local)
	job.StartedAt = job.CreatedAt
	snap.Jobs[0].CreatedAt, snap.Jobs[1].CreatedAt = job.CreatedAt, job.CreatedAt.Add(time.Minute)
	job.DurationMS = 2400
	job.RawBytes, job.ReturnedBytes, job.SavedBytes = 2048, 128, 1920
	job.Summary = "$ go test ./...\nok  \texample.org/banyan/worker\nok  \texample.org/banyan/config\nAll checks passed."
	job.ArtifactID, job.DiffArtifactID = "fixture-log", "fixture-diff"
	job.ChangedFiles = []string{"internal/worker/worker.go"}
	snap.Diff = state.TextArtifact{ID: job.DiffArtifactID, Offset: 1, Limit: 200, Inline: true, Text: `diff --git a/internal/worker/worker.go b/internal/worker/worker.go
--- a/internal/worker/worker.go
+++ b/internal/worker/worker.go
@@ -44,5 +44,9 @@ func (w *Worker) Run() error {
     if err := w.workspace.Prepare(); err != nil {
         return err
     }
-    return w.connect()
+    w.logger.Info("starting worker")
+    if err := w.connectWithRetry(); err != nil {
+        return fmt.Errorf("connect worker: %w", err)
+    }
+    return nil
 }`}
	snap.Log = state.TextArtifact{ID: job.ArtifactID, Offset: 1, Limit: 80, Total: 13, Text: `09:42:17  Worker connected to development hub
09:42:17  Workspace ready: /work/banyan
09:42:17  Loaded job configuration
09:42:18  Setting up command environment
09:42:18  Running go test ./...
09:42:18  Discovering test packages
09:42:19  ok  example.org/banyan/worker
09:42:19  ok  example.org/banyan/config
09:42:19  ok  example.org/banyan/protocol
09:42:19  stdout collection complete
09:42:19  Task finished with exit code 0
09:42:19  Output artifact saved
09:42:19  Result sent to hub`}
	return snap
}

func TestCodeBlockThemePixels(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	var pane codePane
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(c.Theme().Dark))
		app.codeBlock(c, &pane, "echo ready", codeBlockOptions{Title: "终端", CopyID: "theme-copy"})
	}, 420, 320)
	assertBackground := func(want native.Color) {
		t.Helper()
		preview, ok := tester.AccessByRole(native.RoleTextField, "终端")
		if !ok {
			t.Fatal("missing code preview")
		}
		assertThemePixel(t, tester, int(preview.Bounds.X+preview.Bounds.W-10), int(preview.Bounds.Y+8), want)
		if pane.editor.Theme.Background != want {
			t.Fatalf("editor background = %v, want %v", pane.editor.Theme.Background, want)
		}
	}
	assertBackground(native.Hex("#F5F3EC"))
	lightEditor := pane.editor
	tester.SetDark(true)
	assertBackground(native.Hex("#141719"))
	if lightEditor == pane.editor {
		t.Fatal("switching to dark did not rebuild the code editor")
	}
	tester.SetDark(false)
	assertBackground(native.Hex("#F5F3EC"))
}

func TestJobDetailCodeBlocks(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = jobsPage
	snap := jobCodeBlockFixture()
	tester := shellTester(app, snap, 1200, 820)
	for _, tc := range []struct {
		tab, title, label, button, content string
		pane                               *codePane
		copyText                           bool
	}{
		{"摘要", "输出摘要", "输出摘要", "复制输出", snap.SelectedJob.Summary, &app.tasks.summaryEditor, true},
		{"变更 Diff", "变更补丁", "补丁", "复制补丁", snap.Diff.Text, &app.tasks.diffEditor, false},
		{"完整日志", "日志输出", "日志", "复制当前页", snap.Log.Text, &app.tasks.logEditor, true},
	} {
		clickControl(t, tester, native.RoleTab, tc.tab)
		tester.Advance(150 * time.Millisecond)
		requireText(t, tester, tc.title)
		view, ok := tester.AccessByRole(native.RoleTextField, tc.label)
		if !ok || !view.ReadOnly || tc.pane.editor == nil || tc.pane.editor.Buffer.String() != tc.content {
			t.Fatalf("invalid %s code block: %+v", tc.tab, view)
		}
		foreground := tc.pane.editor.Theme
		if foreground.Background != theme.Light.CodeBg || (tc.tab != "摘要") != (tc.pane.editor.LineNumbers == editor.LineNumbersOn) {
			t.Fatalf("unexpected background or line numbers for %s", tc.tab)
		}
		copies := 0
		for _, control := range tester.AccessAll() {
			if control.Role == native.RoleButton && control.Name == tc.button && !control.Disabled && control.Bounds.Y < view.Bounds.Y {
				copies++
			}
		}
		if copies != 1 {
			t.Fatalf("%s should have one copy action above its editor, got %d", tc.tab, copies)
		}
		if tc.copyText {
			clickControl(t, tester, native.RoleButton, tc.button)
			if got := tester.Clipboard(); got != tc.content {
				t.Fatalf("%s copied %q", tc.tab, got)
			}
		}
	}
	patch := app.tasks.diffEditor.editor
	if patch.Buffer.Language() != &patchLanguage || patch.Theme.Tokens[editor.TokenMeta].Color != theme.Light.CodeDiffMeta ||
		patch.Theme.Tokens[editor.TokenInserted].Color != theme.Light.CodeInserted || patch.Theme.Tokens[editor.TokenDeleted].Color != theme.Light.CodeDeleted {
		t.Fatal("diff code block has incorrect hunk, insertion or deletion highlighting")
	}
}

func TestSessionOutputCodeBlock(t *testing.T) {
	for _, expanded := range []bool{false, true} {
		t.Run(fmt.Sprintf("execution expanded %t", expanded), func(t *testing.T) {
			app := New(&state.AppStore{}, nil, nil)
			snap := jobCodeBlockFixture()
			job := *snap.SelectedJob
			session := &protocol.SessionDetail{Jobs: []protocol.JobRecord{job}}
			app.tasks.executionID = job.JobID
			tester := native.NewTester(func(c *native.Context) {
				c.SetTheme(app.nativeTheme(false))
				native.Column(c).FillWidth().Children(func() {
					if expanded {
						app.sessionExecution(c, snap, session.Jobs)
					} else {
						app.sessionOverview(c, snap, session)
					}
				})
			}, 940, 1080)
			clickControl(t, tester, native.RoleButton, "复制输出")
			if got := tester.Clipboard(); got != job.Summary {
				t.Fatalf("copied session output = %q", got)
			}
			if expanded {
				requireText(t, tester, "完整日志")
			}
		})
	}
}

func TestPairingCopyFeedback(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.HubURL = "http://192.168.150.18:7788"
	snap.Runtime.Addresses = []string{snap.HubURL}
	snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen = true
	tester := shellTester(app, snap, 1080, 780)
	requireText(t, tester, "剩余")
	requireText(t, tester, "6 位配对码")
	click(t, tester, "217483")
	if tester.Clipboard() != snap.Pair.Code {
		t.Fatal("clicking the pairing code did not copy it")
	}
	requireText(t, tester, "已复制")
	tester.Advance(1499 * time.Millisecond)
	requireText(t, tester, "已复制")
	tester.Advance(2 * time.Millisecond)
	if _, found := tester.Find("已复制"); found {
		t.Fatal("copy feedback did not expire")
	}
	address, found := tester.Find(snap.HubURL)
	copyAddress, ok := tester.AccessByRole(native.RoleButton, "复制地址")
	button := copyAddress.Bounds
	if !found || !ok || button.W < 70 || button.W > 120 || button.X < address.X+address.W ||
		address.Y+address.H/2 < button.Y || address.Y+address.H/2 > button.Y+button.H {
		t.Fatalf("address and copy button should share one row: address=%+v, button=%+v", address, button)
	}
	clickControl(t, tester, native.RoleButton, "复制地址")
	if got := tester.Clipboard(); got != snap.HubURL {
		t.Fatalf("copied address = %q, want %q", got, snap.HubURL)
	}
	if app.toast != "已复制主机地址" {
		t.Fatalf("address copy toast = %q", app.toast)
	}
	clickControl(t, tester, native.RoleRadio, "Linux 命令行加入")
	requireText(t, tester, "剩余")
	if tester.HasText("6 位配对码") {
		t.Fatal("Linux tab should only show the command for a single address")
	}
	if _, ok := tester.Find("主机地址"); ok {
		t.Fatal("Linux tab duplicated the single host address")
	}
	clickControl(t, tester, native.RoleButton, "复制加入命令")
	if got, want := tester.Clipboard(), linuxJoin(snap.HubURL, snap.Pair.Code); got != want {
		t.Fatalf("copied command = %q, want %q", got, want)
	}
	if _, ok := tester.AccessByRole(native.RoleButton, "已复制"); !ok {
		t.Fatal("command copy did not show inline feedback")
	}
	tester.Advance(1499 * time.Millisecond)
	if _, ok := tester.AccessByRole(native.RoleButton, "已复制"); !ok {
		t.Fatal("command copy feedback ended before 1.5 seconds")
	}
	tester.Advance(2 * time.Millisecond)
	if _, ok := tester.AccessByRole(native.RoleButton, "复制加入命令"); !ok {
		t.Fatal("command copy feedback did not expire")
	}
}

func TestLinuxJoinContinuations(t *testing.T) {
	command := linuxJoin("http://192.168.150.18:7788/", "217483")
	for line := range strings.SplitSeq(command, "\n") {
		if len(line) > 51 {
			t.Errorf("joining command has a line longer than 51 characters: %q", line)
		}
	}
	logical := strings.ReplaceAll(command, "\\\n    ", "")
	for _, want := range []string{
		`hub='http://192.168.150.18:7788'`, `code='217483'`,
		`banyan init --preset linux-server --hub-url "$hub" --pair-code "$code" ${ca:+--tls-ca "$ca"} || exit`,
	} {
		if !strings.Contains(logical, want) {
			t.Errorf("joining command missing %q", want)
		}
	}
}

func TestLinuxPairingRequiresWorkerCode(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Pair = hub.PairCode{Scope: hub.PairScopeAdmin, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen, app.pairScope = true, hub.PairScopeAdmin
	tester := shellTester(app, snap, 1080, 780)
	requireText(t, tester, "控制端接入（完整管理权限）")
	requireText(t, tester, snap.Pair.Code)
	clickControl(t, tester, native.RoleRadio, "Linux 命令行加入")
	if _, ok := tester.AccessByRole(native.RoleButton, "复制加入命令"); ok {
		t.Fatal("Linux pairing displayed a command for an admin code")
	}
	requireText(t, tester, "生成有效配对码后可复制加入命令")
}

func TestWorkerOnlyViewHidesAdminActions(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Prefs.Mode, snap.WorkerOnly = host.Worker, true
	snap.Nodes = snap.Nodes[:1]
	app.page = jobsPage
	tester := shellTester(app, snap, 1080, 780)
	requireText(t, tester, "仅执行权限")
	requireText(t, tester, snap.Nodes[0].Name)
	for _, label := range []string{"任务", "添加设备", "全部暂停", "派发任务", "刷新能力", "暂停接单"} {
		if _, ok := tester.AccessByRole(native.RoleButton, label); ok {
			t.Errorf("worker view exposes %q", label)
		}
	}
}

func TestPairingDialogLayout(t *testing.T) {
	const address = "http://192.168.150.18:7788"
	for _, tc := range []struct {
		name, address string
		width         int
		wantOverflow  bool
	}{
		{"normal", address, 1080, false},
		{"narrow", "http://banyan-workstation-01.studio.local.test:7788", 424, true},
		{"long address", "https://" + strings.Repeat("long-hostname.", 6) + "example.test:7788", 1080, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := New(&state.AppStore{}, nil, nil)
			snap := desktopFixture()
			snap.HubURL = tc.address
			snap.Runtime.Addresses = []string{snap.HubURL}
			snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
			app.pairOpen, app.pairTab = true, 1
			tester := native.NewTester(func(c *native.Context) {
				c.SetTheme(app.nativeTheme(false))
				app.pairDialog(c, snap)
			}, tc.width, 780)
			title, hasTitle := tester.Find("添加设备")
			terminal, hasPreview := tester.AccessByRole(native.RoleTextField, "加入命令预览")
			preview := terminal.Bounds
			heading, hasHeading := tester.Find("Linux 终端")
			if !hasTitle || !hasPreview || !terminal.ReadOnly || !hasHeading || preview.X != title.X+theme.Space3+1 {
				t.Fatalf("command card should start at the title with standard inner padding: title=%+v, heading=%+v, preview=%+v", title, heading, preview)
			}
			wantWidth := float32(min(540, max(360, tc.width-64))) - 2*(theme.Space3+1)
			if preview.W != wantWidth || title.X < 0 || preview.X+preview.W > float32(tc.width) {
				t.Fatalf("preview width = %v, want %v within window %d", preview, wantWidth, tc.width)
			}
			track, hasTrack := tester.AccessByRole(native.RoleRadioGroup, "加入方式")
			desktopLabel, linuxLabel := "桌面端配对", "Linux 命令行加入"
			if tc.width == 424 {
				desktopLabel, linuxLabel = "桌面配对", "Linux 命令行"
			}
			desktopTab, hasDesktop := tester.AccessByRole(native.RoleRadio, desktopLabel)
			linuxTab, hasLinuxTab := tester.AccessByRole(native.RoleRadio, linuxLabel)
			inviteTab, hasInvite := tester.AccessByRole(native.RoleRadio, "安全邀请")
			if !hasTrack || !hasDesktop || !hasLinuxTab || !hasInvite || track.Bounds.X != title.X ||
				linuxTab.Bounds.X < desktopTab.Bounds.X+desktopTab.Bounds.W ||
				inviteTab.Bounds.X < linuxTab.Bounds.X+linuxTab.Bounds.W ||
				inviteTab.Bounds.X+inviteTab.Bounds.W > track.Bounds.X+track.Bounds.W ||
				track.Bounds.X+track.Bounds.W-(inviteTab.Bounds.X+inviteTab.Bounds.W) > 4 || track.Bounds.W >= preview.W {
				t.Fatalf("segmented track should fit all three join methods: track=%+v, last segment=%+v", track.Bounds, inviteTab.Bounds)
			}
			copyCommand, ok := tester.AccessByRole(native.RoleButton, "复制加入命令")
			button := copyCommand.Bounds
			if !ok || button.W < 100 || button.W > 135 || button.H != 30 || button.Y+button.H >= preview.Y ||
				button.X < heading.X+heading.W || heading.Y < button.Y || heading.Y+heading.H > button.Y+button.H ||
				button.X+button.W != preview.X+preview.W {
				t.Fatalf("command copy should sit at the right of the heading: heading=%+v, button=%+v", heading, button)
			}
			barPixel := tester.Image().RGBAAt(int(button.X)-8, int(button.Y+button.H/2))
			header := theme.Light.CodeHeader
			if barPixel.R != header.R || barPixel.G != header.G || barPixel.B != header.B {
				t.Fatalf("copy button should be inside the code header: got %v", barPixel)
			}
			command := linuxJoin(snap.HubURL, snap.Pair.Code)
			pane := app.pairCommandPane.editor
			if pane.Buffer.Language() == nil || pane.Buffer.String() != command {
				t.Fatal("terminal should use Shell syntax and show the full clipboard command")
			}
			// Access bounds are clipped to the scroll viewport. Check the full
			// editor layout and scroll the form to expose its bottom track.
			last, visible := pane.Rect(len(command))
			margin := float32(pane.ViewportHeight()) - last.Y - last.H
			if !visible || margin < codeTrackWidth-1 || margin > codeTrackWidth+1 {
				t.Fatalf("last line should sit immediately above the scrollbar area: last=%+v, margin=%v", last, margin)
			}
			tester.Scroll(heading.X+5, heading.Y+5, 0, 800)
			tester.Move(5, 5)
			tester.Advance(300 * time.Millisecond)
			tester.Frame()
			terminal, _ = tester.AccessByRole(native.RoleTextField, "加入命令预览")
			preview = terminal.Bounds
			var end, widestEnd int
			var widestX float32
			for line := range strings.SplitSeq(command, "\n") {
				end += len(line)
				caret, visible := pane.Rect(end)
				if !visible {
					t.Fatalf("invalid preview line %q, caret=%+v", line, caret)
				}
				if caret.X > widestX {
					widestEnd, widestX = end, caret.X
				}
				end++
			}
			if (widestX > preview.W) != tc.wantOverflow {
				t.Fatalf("widest line ends at %v, preview width %v, want overflow %v", widestX, preview.W, tc.wantOverflow)
			}

			// Check actual thumb pixels only inside the reserved track at the bottom.
			hasThumb := func() bool {
				img := tester.Image()
				bg := theme.Light.CodeBg
				for y := int(preview.Y+preview.H) - codeTrackWidth + 1; y < int(preview.Y+preview.H)-1; y++ {
					for x := int(preview.X) + theme.Space3; x < int(preview.X+preview.W)-theme.Space3; x++ {
						pixel := img.RGBAAt(x, y)
						if pixel.R != bg.R || pixel.G != bg.G || pixel.B != bg.B {
							return true
						}
					}
				}
				return false
			}
			if hasThumb() {
				t.Fatal("the horizontal scrollbar should stay hidden until hover")
			}
			x, y := preview.X+preview.W/2, preview.Y+preview.H/2
			tester.Move(x, y)
			if hasThumb() != tc.wantOverflow {
				t.Fatalf("horizontal scrollbar on hover, want visible %v", tc.wantOverflow)
			}
			tester.Wheel(x, y, 1000, 0)
			tester.Advance(200 * time.Millisecond)
			scrolled, _ := pane.Rect(widestEnd)
			if scrolled.X > preview.W || (scrolled.X < widestX) != tc.wantOverflow || pane.ScrollY() != 0 {
				t.Fatalf("horizontal scroll should reveal the end of the longest line: before=%v, after=%+v", widestX, scrolled)
			}
			if app.pairCommandPane.editor != pane {
				t.Fatal("rendering and scrolling should retain the command editor")
			}
		})
	}
}

func TestPairingMultipleAddresses(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	const first, second = "http://192.168.1.18:7788", "http://10.0.0.18:7788"
	snap.Runtime.Addresses = []string{first, second}
	snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen, app.pairAddress = true, "http://old-address:7788"
	tester := shellTester(app, snap, 1080, 780)
	requireText(t, tester, "2 个可用地址")
	clickControl(t, tester, native.RoleButton, "复制地址")
	if tester.Clipboard() != first {
		t.Fatalf("stale address was not normalized to %q", first)
	}
	clickControl(t, tester, native.RolePopUpButton, "主机地址")
	click(t, tester, second)
	clickControl(t, tester, native.RoleButton, "复制地址")
	if tester.Clipboard() != second {
		t.Fatalf("desktop copy did not use %q", second)
	}
	clickControl(t, tester, native.RoleRadio, "Linux 命令行加入")
	clickControl(t, tester, native.RoleButton, "复制加入命令")
	if tester.Clipboard() != linuxJoin(second, snap.Pair.Code) {
		t.Fatal("Linux command did not use the address selected on the desktop tab")
	}
	clickControl(t, tester, native.RolePopUpButton, "主机地址")
	click(t, tester, first)
	clickControl(t, tester, native.RoleButton, "复制加入命令")
	if tester.Clipboard() != linuxJoin(first, snap.Pair.Code) {
		t.Fatal("Linux command did not update after switching the address")
	}
	clickControl(t, tester, native.RoleRadio, "桌面端配对")
	clickControl(t, tester, native.RoleButton, "复制地址")
	if tester.Clipboard() != first {
		t.Fatal("desktop address did not update after switching on the Linux tab")
	}
}

func TestPairingExpiredAndGenerating(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen = true
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, snap)
	}, 1080, 780)
	warning := "当前监听地址不可从局域网访问，请检查主机的监听地址"
	requireText(t, tester, warning)
	requireText(t, tester, "剩余")
	before, _ := tester.AccessByRole(native.RoleDialog, "")
	tester.Advance(time.Minute + time.Second)
	requireText(t, tester, "配对码已过期")
	after, _ := tester.AccessByRole(native.RoleDialog, "")
	if before.Bounds.H == 0 || before.Bounds.H != after.Bounds.H {
		t.Fatalf("dialog height changed on expiry: %v → %v", before.Bounds.H, after.Bounds.H)
	}
	if _, ok := tester.AccessByRole(native.RoleButton, "复制配对码"); ok {
		t.Fatal("expired code is still copyable")
	}
	if button, ok := tester.AccessByRole(native.RoleButton, "重新生成"); !ok || button.Disabled {
		t.Fatal("expired code has no enabled recovery button")
	}
	clickControl(t, tester, native.RoleRadio, "Linux 命令行加入")
	requireText(t, tester, "配对码已过期")
	requireText(t, tester, "生成有效配对码后可复制加入命令")
	requireText(t, tester, warning)
	if _, ok := tester.AccessByRole(native.RoleButton, "复制加入命令"); ok {
		t.Fatal("command with an expired code is still copyable")
	}
	snap.Busy, snap.Pair = true, hub.PairCode{}
	tester.Frame()
	requireText(t, tester, "正在生成…")
	requireText(t, tester, "正在生成加入命令…")
	clickControl(t, tester, native.RoleRadio, "桌面端配对")
	requireText(t, tester, "正在生成配对码…")
	snap.Busy = false
	snap.Notice = state.Notice{Error: true, Message: "生成失败"}
	tester.Frame()
	requireText(t, tester, "生成失败")
	requireText(t, tester, "暂未生成可用配对码")
}

func TestPairingRegeneratesExpiredCode(t *testing.T) {
	expired := hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(-time.Minute)}
	fresh := hub.PairCode{Scope: hub.PairScopeWorker, Code: "618359", ExpiresAt: time.Now().Add(time.Minute)}
	responses := make(chan hub.PairCode, 2)
	responses <- expired
	responses <- fresh
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("[]")) })
	mux.HandleFunc("POST /api/pair/create", func(w http.ResponseWriter, r *http.Request) {
		select {
		case pair := <-responses:
			_ = json.NewEncoder(w).Encode(pair)
		default:
			t.Error("unexpected pairing request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	store, _ := newUIStore(t)
	store.Connect(state.ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test-token"})
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Connection == state.Connected && !s.Busy })
	app := New(store, nil, nil)
	app.pairTab = 1
	app.openPair(store.Snapshot())
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Pair.Code == expired.Code && !s.Busy })
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, store.Snapshot())
	}, 1080, 780)
	if desktop, ok := tester.AccessByRole(native.RoleRadio, "桌面端配对"); !ok || !desktop.Checked {
		t.Fatal("opening the dialog did not reset to the desktop tab")
	}
	clickControl(t, tester, native.RoleButton, "重新生成")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Pair.Code == fresh.Code && !s.Busy })
	tester.Frame()
	requireText(t, tester, fresh.Code)
	requireText(t, tester, "剩余")
}

func TestTaskNavigationBadge(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = jobsPage
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewSessions
	idle := shellTester(app, snap, 1200, 820)
	if labels := idle.Texts(); slices.Contains(labels, "0") || !slices.Contains(labels, "2") {
		t.Fatalf("idle task and online device badges: %v", labels)
	}
	snap.Nodes[0].Metrics.ActiveJobs = 3
	running := shellTester(app, snap, 1200, 820)
	if labels := running.Texts(); !slices.Contains(labels, "3") || !slices.Contains(labels, "2") {
		t.Fatalf("active task and online device badges: %v", labels)
	}
}

func TestCommandSummaryFormattingAndSearch(t *testing.T) {
	commands := []struct {
		args []string
		want string
	}{
		{[]string{"/c", " echo\tsession-auto-ok\n\x00 "}, "cmd /c echo session-auto-ok"},
		{[]string{"/c", "echo " + strings.Repeat("验", 100)}, "cmd /c echo " + strings.Repeat("验", 67) + "…"},
		{nil, "cmd"},
	}
	for _, tc := range commands {
		job := protocol.JobRecord{Request: protocol.JobRequest{Kind: protocol.Command, Command: "cmd", Args: tc.args}}
		if got := state.JobCommandSummary(job); got != tc.want {
			t.Errorf("command summary = %q, want %q", got, tc.want)
		}
		if got := sessionCallTitle(job); got != tc.want {
			t.Errorf("execution title = %q, want %q", got, tc.want)
		}
	}
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewJobs
	snap.Jobs = []state.Job{
		{ID: firstFixtureJob, NodeID: "runner", Kind: protocol.Command, Command: "cmd", CommandSummary: commands[0].want, Status: protocol.Succeeded},
		{ID: secondFixtureJob, NodeID: "runner", Kind: protocol.Command, Command: "cmd", CommandSummary: "cmd /c echo other-workspace-ok", Status: protocol.Succeeded},
	}
	app := New(&state.AppStore{}, nil, nil)
	app.page = jobsPage
	tester := shellTester(app, snap, 1200, 820)
	requireText(t, tester, "cmd /c echo session-auto-ok，已完成")
	requireText(t, tester, "cmd /c echo other-workspace-ok，已完成")
	click(t, tester, "搜索任务")
	tester.Type("session-auto-ok")
	requireText(t, tester, "cmd /c echo session-auto-ok，已完成")
	if tester.HasText("cmd /c echo other-workspace-ok") {
		t.Fatal("argument search left a nonmatching command visible")
	}
}

func TestJobsSplitTabsAndSearch(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	tester := shellTester(app, desktopFixture(), 1200, 820)
	tester.Key(native.Cmd, native.Key2)
	if app.page != jobsPage || app.tasks.splitWidth != 300 {
		t.Fatalf("keyboard navigation or initial split failed: %q, %.0f", app.page, app.tasks.splitWidth)
	}
	divider, ok := tester.Find("Divider")
	if !ok {
		t.Fatalf("splitter not rendered: %v", tester.Texts())
	}
	x, y := divider.X+divider.W/2, divider.Y+divider.H/2
	idle := tester.Image().RGBAAt(int(x), int(y))
	if idle.R != theme.Page.R || idle.G != theme.Page.G || idle.B != theme.Page.B {
		t.Fatalf("idle divider = %v, want the page background", idle)
	}
	tester.Move(x, y)
	if hover := tester.Image().RGBAAt(int(x), int(y)); hover == idle {
		t.Fatal("no divider line appeared on hover")
	}
	tester.Press(x, y)
	tester.Move(x+200, y)
	tester.Release(x+200, y)
	if app.tasks.splitWidth != 440 {
		t.Fatalf("splitter width after drag = %v, want 440", app.tasks.splitWidth)
	}
	divider, _ = tester.Find("Divider")
	x = divider.X + divider.W/2
	tester.ClickAt(x, y)
	tester.ClickAt(x, y)
	if app.tasks.splitWidth != 300 {
		t.Fatalf("splitter width after reset = %v, want 300", app.tasks.splitWidth)
	}
	click(t, tester, "变更 Diff")
	requireText(t, tester, "这项任务没有变更补丁")
	click(t, tester, "完整日志")
	requireText(t, tester, "这项任务暂无完整日志")
	click(t, tester, "截图原图")
	requireText(t, tester, "这项任务没有截图")
	click(t, tester, "摘要")
	requireText(t, tester, "退出码")

	click(t, tester, "go test，已完成")
	tester.Key(0, native.KeyDown)
	if id, focused := store.Snapshot().SelectedJobID, tester.Focused("go build，运行中"); id != secondFixtureJob || !focused {
		t.Fatalf("down arrow: selected %q, next row focused: %t", id, focused)
	}
	tester.Key(0, native.KeyUp)
	if id, focused := store.Snapshot().SelectedJobID, tester.Focused("go test，已完成"); id != firstFixtureJob || !focused {
		t.Fatalf("up arrow: selected %q, previous row focused: %t", id, focused)
	}

	click(t, tester, "搜索任务")
	tester.Type("本地工作站")
	requireText(t, tester, "go build，运行中")
	if tester.HasText("go test，已完成") {
		t.Fatal("device-name search left a nonmatching row visible")
	}
	tester.SetSize(860, 740)
	click(t, tester, "返回列表")
	if app.tasks.narrowDetail {
		t.Fatal("narrow detail did not return to task list")
	}
	tester.Key(native.Cmd, native.KeyN)
	requireText(t, tester, "目标设备")
}

func TestNarrowTaskBackButtonStaysVisibleOnScroll(t *testing.T) {
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewJobs
	snap.SelectedJob.Summary = strings.Repeat("任务输出内容\n", 100)
	app := New(&state.AppStore{}, nil, nil)
	app.page = jobsPage
	tester := shellTester(app, snap, 886, 700)
	back, ok := tester.AccessByRole(native.RoleButton, "返回列表")
	detail, hasDetail := tester.Find("退出码")
	if !ok || back.Offscreen || !hasDetail || back.Bounds.Y+back.Bounds.H > detail.Y || back.Bounds.W >= float32(150) {
		t.Fatalf("expected a compact back button above the detail: button %+v, detail %v", back, detail)
	}

	tester.Scroll(detail.X+10, detail.Y+60, 0, 400)
	tester.Advance(400 * time.Millisecond)
	scrolled, found := tester.Find("退出码")
	if !found || scrolled.Y >= detail.Y {
		t.Fatalf("detail did not scroll: before %v, after %v", detail, scrolled)
	}
	after, ok := tester.AccessByRole(native.RoleButton, "返回列表")
	if !ok || after.Offscreen || after.Bounds != back.Bounds {
		t.Fatalf("back button moved or disappeared: before %+v, after %+v", back, after)
	}
	click(t, tester, "返回列表")
	requireText(t, tester, "go test，已完成")
}

func TestSelectedTaskTitlesRenderDark(t *testing.T) {
	const listTitle = "Selected task title"
	const callTitle = "Expanded call title"
	app := New(&state.AppStore{}, nil, nil)
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Succeeded},
		Request:   protocol.JobRequest{Kind: protocol.Command, Command: callTitle},
	}
	app.tasks.executionID = job.JobID
	snap := state.AppSnapshot{SelectedJobID: job.JobID, SelectedJob: &job}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		native.Column(c).Fill().Background(theme.Page).Padding(10).Gap(8).Children(func() {
			taskListEntry(c, listTitle+"，已完成", true).Children(func() {
				text(c, listTitle).FontWeight(650)
			})
			app.sessionExecution(c, snap, []protocol.JobRecord{job})
		})
	}, 640, 420)
	for _, title := range []string{listTitle, callTitle} {
		t.Run(title, func(t *testing.T) {
			bounds, ok := tester.Find(title)
			if !ok {
				t.Fatalf("missing title %q", title)
			}
			row, ok := tester.Find(title + "，已完成")
			if !ok {
				t.Fatalf("missing selected row for %q", title)
			}
			x, y := row.X+row.W/2, row.Y+row.H/2
			assertColors := func(interaction string) {
				t.Helper()
				img := tester.Image()
				background := img.RGBAAt(int(row.X+row.W-8), int(y))
				if bg := theme.SageTint; background.R != bg.R || background.G != bg.G || background.B != bg.B {
					t.Errorf("%s background = %v, want %v", interaction, background, bg)
				}
				darkPixels := 0
				for py := int(bounds.Y); py < int(bounds.Y+bounds.H); py++ {
					for px := int(bounds.X); px < int(bounds.X+bounds.W); px++ {
						if pixel := img.RGBAAt(px, py); pixel.R < 65 && pixel.G < 110 && pixel.B < 85 {
							darkPixels++
						}
					}
				}
				if darkPixels < 10 {
					t.Errorf("%s title has only %d dark pixels on its selected background", interaction, darkPixels)
				}
			}
			tester.Move(1, 1)
			assertColors("selected")
			tester.Move(x, y)
			assertColors("hovered")
			tester.Press(x, y)
			assertColors("pressed")
			tester.Release(x, y)
		})
	}
}

func TestPaginatedTasksFitWindow(t *testing.T) {
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewSessions
	snap.SessionsTotal = 142
	for i := range state.SessionsPerPage {
		snap.Sessions = append(snap.Sessions, protocol.SessionSummary{
			SessionID: fmt.Sprint(i), Title: fmt.Sprintf("分页会话 %02d", i), Status: protocol.Succeeded, JobCount: 1,
		})
	}
	snap.Sessions[0].ImageCount = 1
	snap.SelectedSessionID = snap.Sessions[0].SessionID
	snap.SelectedSession = &protocol.SessionDetail{SessionSummary: snap.Sessions[0]}

	for _, size := range [][2]int{{1024, 700}, {1200, 820}, {1400, 950}} {
		width, height := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
			app := New(&state.AppStore{}, nil, nil)
			app.page = jobsPage
			tester := shellTester(app, snap, width, height)
			tester.SetTitleBar(native.TitleBar{Height: 32, Right: 138, Bottom: 32})
			find := func(label string) native.Rect {
				t.Helper()
				rect, ok := tester.Find(label)
				if !ok {
					t.Fatalf("missing %q", label)
				}
				return rect
			}
			search, split, pager := find("搜索任务"), find("Divider"), find("第 1 页 · 共 142 项")
			if search.Y < 32 || search.Y+search.H > split.Y || split.Y+split.H > float32(height) ||
				pager.Y+pager.H > split.Y+split.H || split.W != 6 {
				t.Fatalf("toolbar %v, splitter %v, pager %v outside the task layout", search, split, pager)
			}
			first := find("分页会话 00，已完成")
			second := find("分页会话 01，已完成")
			visible, ok := tester.AccessByRole(native.RoleButton, "分页会话 00，已完成")
			artifact := find("1 张截图")
			if !ok || visible.Offscreen || visible.Bounds != first || first.Y != split.Y ||
				first.H <= second.H || artifact.Y+artifact.H > first.Y+first.H {
				t.Fatalf("first row %v, visible %v, second %v, artifact %v", first, visible.Bounds, second, artifact)
			}
			x, y := split.X-10, split.Y+32
			tester.Move(x, y)
			img := tester.Image()
			page := img.RGBAAt(width-1, int(split.Y))
			for py := int(split.Y); py < height; py++ {
				for px := width - 8; px < width; px++ {
					if img.RGBAAt(px, py) != page {
						t.Fatalf("unexpected paint at the outer scroll edge (%d, %d)", px, py)
					}
				}
			}
			if img.RGBAAt(int(x), int(y)) == page ||
				img.RGBAAt(int(split.X+split.W/2), int(y)) != page ||
				first.X+first.W > split.X-14 {
				t.Fatalf("left scrollbar does not have its own gutter next to the inactive splitter")
			}
			tester.Scroll(first.X+20, y, 0, 320)
			tester.Advance(400 * time.Millisecond)
			if find("搜索任务") != search || find("Divider") != split ||
				find("第 1 页 · 共 142 项") != pager || find("分页会话 01，已完成").Y >= second.Y {
				t.Fatal("scrolling the left list did not keep the toolbar, pager and split fixed")
			}
		})
	}
}

func TestSessionTitleTrimsLegacyClientPrefix(t *testing.T) {
	for _, tc := range []struct {
		title, want string
		explicit    bool
	}{
		{"Antigravity · lanmesh", "lanmesh", false},
		{"Antigravity · command", "命令任务", false},
		{"lanmesh", "lanmesh", false},
		{"Antigravity · 发布验收", "Antigravity · 发布验收", true},
	} {
		session := protocol.SessionSummary{
			Title: tc.title, ClientName: "Antigravity", Explicit: tc.explicit,
			Origin: protocol.OriginMCP, LatestKind: protocol.Command,
		}
		if got := sessionTitle(session); got != tc.want {
			t.Errorf("session title = %q, want %q", got, tc.want)
		}
		if got := sessionSource(session); got != "Antigravity" {
			t.Errorf("session source = %q, want Antigravity", got)
		}
	}
}

func TestSessionTaskView(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewSessions
	now := time.Now()
	summary := protocol.SessionSummary{
		SessionID: "build", Title: "构建工作区", Origin: protocol.OriginDesktop, ClientName: "banyan-desktop",
		Status: protocol.Running, JobCount: 2, ActiveCount: 1, FailedCount: 1, DiffCount: 1,
		Workspace: "/work/build", NodeIDs: []string{"runner"}, CreatedAt: now, UpdatedAt: now,
	}
	failure := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, ErrorHighlights: []string{"测试失败"}},
		NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
	}
	running := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: secondFixtureJob, Status: protocol.Running, ChangedFiles: []string{"build.go"}},
		NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go build"},
	}
	snap.Sessions = []protocol.SessionSummary{summary}
	snap.SelectedSessionID = summary.SessionID
	snap.SelectedSession = &protocol.SessionDetail{SessionSummary: summary, Jobs: []protocol.JobRecord{failure, running}}
	snap.SelectedJob = &failure
	app.page = jobsPage
	tester := shellTester(app, snap, 1400, 950)
	requireText(t, tester, "构建工作区")
	requireText(t, tester, "变更 Diff (1)")
	requireText(t, tester, "测试失败")
	click(t, tester, "查看失败明细")
	requireText(t, tester, "退出码")
	requireText(t, tester, "完整日志")
	click(t, tester, "截图原图")
	requireText(t, tester, "本会话暂无截图")

	click(t, tester, "已完成")
	if filter := store.Snapshot().SessionFilter; filter.Status != protocol.Succeeded {
		t.Fatalf("quick status did not filter sessions: %+v", filter)
	}
	click(t, tester, "更多状态")
	if err := tester.ChooseMenuItem("已取消"); err != nil {
		t.Fatal(err)
	}
	if filter := store.Snapshot().SessionFilter; filter.Status != protocol.Cancelled {
		t.Fatalf("extra status did not filter sessions: %+v", filter)
	}
	click(t, tester, "全部")
	if filter := store.Snapshot().SessionFilter; filter.Status != "" {
		t.Fatalf("quick status did not clear the extra filter: %+v", filter)
	}
	click(t, tester, "搜索任务")
	tester.Type("构建设备")
	requireText(t, tester, "构建工作区，运行中")
	tester.Key(native.Cmd, native.KeyA)
	tester.Type("没有匹配的设备")
	requireText(t, tester, "没有符合条件的会话")

	click(t, tester, "停止会话")
	if !app.confirmOpen || app.confirmBody != "将取消会话中仍在进行的调用。" || app.confirmAction == nil {
		t.Fatal("stop session did not open confirmation")
	}
}

func TestThreeTierJobAndSessionOutcomes(t *testing.T) {
	now := time.Now()
	t.Run("non-zero job", func(t *testing.T) {
		store, _ := newUIStore(t)
		app := New(store, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.TaskViewMode = state.TaskViewJobs
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, FailureKind: protocol.FailureExitCode, ExitCode: 1},
			NodeID:    "runner", DeliveryPath: "bridge", DeliveryRegion: "east",
			Request:   protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
			CreatedAt: now, UpdatedAt: now,
		}
		snap.Jobs = []state.Job{{ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status, FailureKind: job.FailureKind, ExitCode: job.ExitCode, Command: job.Request.Command, CreatedAt: now, Terminal: true}}
		snap.SelectedJobID = job.JobID
		snap.SelectedJob = &job
		tester := shellTester(app, snap, 1400, 950)
		requireText(t, tester, "退出码 1")
		requireText(t, tester, "已送达并回传（加密中继 · east）")
		requireText(t, tester, "非 0 退出（退出码 1）")
		if tester.HasText("链路中断") {
			t.Fatal("non-zero exit was rendered as 链路中断")
		}
	})
	t.Run("timeout job", func(t *testing.T) {
		store, _ := newUIStore(t)
		app := New(store, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.TaskViewMode = state.TaskViewJobs
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, FailureKind: protocol.FailureTimeout, ExitCode: -1},
			NodeID:    "runner", DeliveryPath: "bridge", DeliveryRegion: "east",
			Request:   protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
			CreatedAt: now, UpdatedAt: now,
		}
		snap.Jobs = []state.Job{{ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status, FailureKind: job.FailureKind, ExitCode: job.ExitCode, Command: job.Request.Command, CreatedAt: now, Terminal: true}}
		snap.SelectedJobID = job.JobID
		snap.SelectedJob = &job
		tester := shellTester(app, snap, 1400, 950)
		requireText(t, tester, "执行超时")
		requireText(t, tester, "已送达并回传（加密中继 · east）")
		if tester.HasText("链路中断") || tester.HasText("-1") {
			t.Fatal("timeout rendered as 链路中断 or exposed -1")
		}
	})
	t.Run("exec error job", func(t *testing.T) {
		store, _ := newUIStore(t)
		app := New(store, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.TaskViewMode = state.TaskViewJobs
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, FailureKind: protocol.FailureExecError, ExitCode: -1},
			NodeID:    "runner", DeliveryPath: "lan",
			Request:   protocol.JobRequest{Kind: protocol.Command, Command: "missing-bin"},
			CreatedAt: now, UpdatedAt: now,
		}
		snap.Jobs = []state.Job{{ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status, FailureKind: job.FailureKind, ExitCode: job.ExitCode, Command: job.Request.Command, CreatedAt: now, Terminal: true}}
		snap.SelectedJobID = job.JobID
		snap.SelectedJob = &job
		tester := shellTester(app, snap, 1400, 950)
		requireText(t, tester, "远端无法启动")
		requireText(t, tester, "已送达并回传（局域网直连）")
		if tester.HasText("链路中断") {
			t.Fatal("exec error rendered as 链路中断")
		}
	})
	t.Run("transport failed job", func(t *testing.T) {
		store, _ := newUIStore(t)
		app := New(store, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.TaskViewMode = state.TaskViewJobs
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, FailureKind: protocol.FailureTransport, ExitCode: -1},
			NodeID:    "runner", DeliveryPath: "bridge", DeliveryRegion: "east",
			Request:   protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
			CreatedAt: now, UpdatedAt: now,
		}
		snap.Jobs = []state.Job{{ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status, FailureKind: job.FailureKind, ExitCode: job.ExitCode, Command: job.Request.Command, CreatedAt: now, Terminal: true}}
		snap.SelectedJobID = job.JobID
		snap.SelectedJob = &job
		tester := shellTester(app, snap, 1400, 950)
		requireText(t, tester, "链路中断")
		requireText(t, tester, "链路中断 · 未收到回执（加密中继 · east）")
		if tester.HasText("-1") {
			t.Fatal("negative exit code -1 should be hidden")
		}
	})
	t.Run("recovered session", func(t *testing.T) {
		store, _ := newUIStore(t)
		app := New(store, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.TaskViewMode = state.TaskViewSessions
		summary := protocol.SessionSummary{
			SessionID: "recovered", Title: "修复测试", Origin: protocol.OriginDesktop,
			Status: protocol.Succeeded, JobCount: 2, FailedCount: 1, NonZeroCount: 1,
			NodeIDs: []string{"runner"}, CreatedAt: now, UpdatedAt: now,
		}
		passed := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: secondFixtureJob, Status: protocol.Succeeded, ExitCode: 0},
			NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
		}
		failed := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, FailureKind: protocol.FailureExitCode, ExitCode: 1, ErrorHighlights: []string{"FAIL pkg"}},
			NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
		}
		snap.Sessions = []protocol.SessionSummary{summary}
		snap.SelectedSessionID = summary.SessionID
		snap.SelectedSession = &protocol.SessionDetail{SessionSummary: summary, Jobs: []protocol.JobRecord{passed, failed}}
		tester := shellTester(app, snap, 1400, 950)
		requireText(t, tester, "已完成")
		requireText(t, tester, "含 1 次非 0 退出")
		requireText(t, tester, "远端执行异常")
	})
}

func TestPluginPendingChanges(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = pluginsPage
	tester := shellTester(app, desktopFixture(), 1120, 820)
	requireText(t, tester, "npx · 可用")
	if tester.HasText("已修改") {
		t.Fatal("plugin change bar displayed before editing")
	}
	click(t, tester, "启用浏览器插件")
	if !app.integrations.toggles["playwright"] {
		t.Fatal("plugin switch did not stage a change")
	}
	requireText(t, tester, "已修改 1 项插件")
	requireText(t, tester, "应用并重载")
	click(t, tester, "还原")
	if len(app.integrations.toggles) != 0 || tester.HasText("已修改") {
		t.Fatal("reset did not clear the plugin change bar")
	}
}

func integrationSnippetFixture() state.AppSnapshot {
	snap := desktopFixture()
	snap.MCP = map[host.MCPClient]state.MCPState{
		host.Codex: {
			MCPClientStatus: host.MCPClientStatus{
				Path:   "C:/Users/demo/.codex/really long custom configuration directory/another directory/config.toml",
				Exists: true, Detected: true, Configured: true, Matches: true,
			},
			CLI: "codex mcp add banyan -- banyan --mcp --config banyan.json",
			Snippet: `[mcp_servers.banyan]
command = 'banyan'
args = ['--mcp', '--config', 'banyan.json']`,
		},
		host.Antigravity: {
			MCPClientStatus: host.MCPClientStatus{Path: "C:/Users/demo/.gemini/antigravity/mcp_config.json", Exists: true, Detected: true},
			Snippet: `{
  "mcpServers": {
    "banyan": {
      "command": "banyan",
      "args": ["--mcp", "--config", "banyan.json"]
    }
  }
}`,
		},
	}
	return snap
}

func TestMCPConfigurationSnippetCodeBlocks(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := integrationSnippetFixture()
	tester := mcpIntegrationTester(app, func() state.AppSnapshot { return snap }, 660, 1000)
	for _, tc := range []struct {
		client     host.MCPClient
		label, ext string
	}{
		{host.Codex, "Codex", "toml"},
		{host.Antigravity, "Antigravity", "json"},
	} {
		entry := snap.MCP[tc.client]
		pathLabel := tc.label + " 配置文件路径"
		if _, ok := tester.AccessByRole(native.RoleTextField, pathLabel); ok {
			t.Fatalf("%s path editor opened before clicking", tc.label)
		}
		clickMCPDetail(t, tester, tc.label, "配置")
		requireText(t, tester, tc.ext)
		if view, ok := tester.AccessByRole(native.RoleTextField, pathLabel); !ok || view.Value != entry.Path {
			t.Fatalf("missing complete path: %+v", view)
		}
		snippetLabel := tc.label + " 配置片段"
		if view, ok := tester.AccessByRole(native.RoleTextField, snippetLabel); !ok || !view.ReadOnly {
			t.Fatalf("missing read-only config preview: %+v", view)
		}
		assertLanguage := func(extension string) {
			t.Helper()
			pane := app.integrations.paths[tc.client].snippetPane.editor
			if lang := editor.LanguageFor("config." + extension); pane == nil || lang == nil || pane.Buffer.Language() != lang {
				t.Fatalf("missing %s highlighting", extension)
			}
		}
		assertLanguage(tc.ext)
		clickControl(t, tester, native.RoleButton, "复制配置")
		if tester.Clipboard() != entry.Snippet || app.toast != "接入配置已复制" {
			t.Fatal("copy did not preserve the full snippet")
		}
		if entry.CLI != "" {
			click(t, tester, "CLI 命令")
			requireText(t, tester, "sh")
			if preview, ok := tester.AccessByRole(native.RoleTextField, "Codex CLI 命令"); !ok || !preview.ReadOnly {
				t.Fatalf("CLI preview unavailable: %+v", preview)
			}
			assertLanguage("sh")
			clickControl(t, tester, native.RoleButton, "复制命令")
			if tester.Clipboard() != entry.CLI {
				t.Fatal("clipboard differs from CLI command")
			}
			clickControl(t, tester, native.RoleTextField, pathLabel)
			tester.Key(native.Cmd, native.KeyA)
			tester.Type("C:/custom/config.toml")
			requireText(t, tester, "路径已修改")
			requireText(t, tester, "写入新路径")
			click(t, tester, "还原")
			if view, _ := tester.AccessByRole(native.RoleTextField, pathLabel); view.Value != entry.Path || tester.HasText("路径已修改") {
				t.Fatalf("reset did not restore selected path: %+v", view)
			}
		}
	}
	if _, ok := tester.AccessByRole(native.RoleTextField, "Codex 配置文件路径"); ok {
		t.Fatal("opening another client left the Codex editor visible")
	}
	clickMCPDetail(t, tester, "Antigravity", "收起")
	if _, ok := tester.AccessByRole(native.RoleTextField, "Antigravity 配置片段"); ok {
		t.Fatal("collapsing left the preview visible")
	}
}

func mcpIntegrationTester(app *App, snapshot func() state.AppSnapshot, width, height int) *native.Tester {
	return native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.mcpIntegrations(c, snapshot())
		app.confirmDialog(c)
	}, width, height)
}

func clickMCPDetail(t *testing.T, tester *native.Tester, tool, label string) {
	t.Helper()
	row, ok := tester.Find(tool)
	if ok {
		y := row.Y + row.H/2
		for _, control := range tester.AccessAll() {
			b := control.Bounds
			if control.Role == native.RoleButton && control.Name == label && b.W > 0 && y >= b.Y && y <= b.Y+b.H {
				tester.ClickAt(b.X+b.W/2, b.Y+b.H/2)
				tester.Advance(180 * time.Millisecond)
				return
			}
		}
	}
	t.Fatalf("missing %q for %s in %v", label, tool, tester.Texts())
}

func TestMCPIntegrationCardsAndAgentDoctor(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = pluginsPage
	snap := desktopFixture()
	snap.Doctor.Agents = []protocol.AgentStatus{
		{Name: "claude", Status: protocol.AgentReady, AuthStatus: protocol.AuthAuthenticated},
		{Name: "gemini", Status: protocol.AgentDegraded, Detail: "版本检查超时"},
	}
	tester := shellTester(app, snap, 1250, 1250)
	requireText(t, tester, "AI 客户端接入")
	requireText(t, tester, "尚未接入")
	if tester.HasText("更多支持的工具") {
		t.Fatal("all tools should be visible when none are detected")
	}
	for _, label := range []string{"Antigravity", "Codex", "Claude Code", "Gemini CLI", "Cursor"} {
		requireText(t, tester, label)
	}
	click(t, tester, "运行环境详情 · 1/1 就绪")
	for _, label := range []string{"claude", "已检测到凭据", "gemini", "未就绪", "版本检查超时"} {
		requireText(t, tester, label)
	}
}

func TestMCPIntegrationSortingAndMoreTools(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := integrationSnippetFixture()
	snap.MCP[host.ClaudeCode] = state.MCPState{MCPClientStatus: host.MCPClientStatus{Error: "配置损坏", Detected: true}}
	snap.MCP[host.GeminiCLI] = state.MCPState{MCPClientStatus: host.MCPClientStatus{
		Path: "settings.json", Configured: true, Detected: true, MismatchReason: "启动参数待更新",
	}}
	tester := mcpIntegrationTester(app, func() state.AppSnapshot { return snap }, 800, 800)
	lastY := float32(-1)
	for _, tool := range []string{"Gemini CLI", "Claude Code", "Codex", "Antigravity"} {
		row, ok := tester.Find(tool)
		if !ok || row.Y <= lastY {
			t.Fatalf("unexpected position for %q: %+v, previous Y %v", tool, row, lastY)
		}
		lastY = row.Y
	}
	requireText(t, tester, "1 项需更新")
	requireText(t, tester, "启动参数待更新 · settings.json")
	requireText(t, tester, "配置异常")
	if tester.HasText("Cursor") || tester.HasText("全部更新") {
		t.Fatal("undetected row or batch button shown early")
	}
	click(t, tester, "更多支持的工具（1）")
	requireText(t, tester, "Cursor")
	click(t, tester, "更多支持的工具（1）")
	if tester.HasText("Cursor") {
		t.Fatal("undetected row remained after collapse")
	}
	entry := snap.MCP[host.Codex]
	entry.Matches = false
	snap.MCP[host.Codex] = entry
	tester.Frame()
	requireText(t, tester, "2 项需更新")
	requireText(t, tester, "全部更新")
}

func TestMCPIntegrationCollapsedWriteFeedback(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := integrationSnippetFixture()
	entry := snap.MCP[host.Codex]
	entry.Install = host.MCPInstallResult{Path: entry.Path, BackupPath: entry.Path + ".banyan.bak"}
	snap.MCP[host.Codex] = entry
	tester := mcpIntegrationTester(app, func() state.AppSnapshot { return snap }, 800, 800)

	const written = "已写入配置，重启 Codex 后生效"
	requireText(t, tester, written)
	if tester.HasText("已自动备份：" + host.ShortenHomePath(entry.Install.BackupPath)) {
		t.Fatal("backup path shown in collapsed row")
	}

	entry.Busy = true
	snap.MCP[host.Codex] = entry
	tester.Frame()
	if tester.HasText(written) {
		t.Fatal("previous write result shown while the client is busy")
	}
	if button, ok := tester.AccessByRole(native.RoleButton, "刷新"); !ok || !button.Disabled {
		t.Fatalf("refresh button should be disabled while a client is busy: %+v", button)
	}

	entry.Busy, entry.InstallError = false, "无法写入 Codex 配置"
	snap.MCP[host.Codex] = entry
	tester.Frame()
	requireText(t, tester, entry.InstallError)
	if tester.HasText(written) {
		t.Fatal("success shown alongside the write error")
	}
	if button, ok := tester.AccessByRole(native.RoleButton, "刷新"); !ok || button.Disabled {
		t.Fatalf("refresh button should be enabled when clients are idle: %+v", button)
	}
}

func TestMCPGenericConfigAndChannelFeedback(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := integrationSnippetFixture()
	config, err := host.BuildGenericMCPConfig("C:/Banyan Data/config.json", "C:/Banyan/banyan.exe")
	if err != nil {
		t.Fatal(err)
	}
	snap.MCPChannel = state.MCPChannelState{Command: config.Command, Args: config.Args, Snippet: config.Snippet}
	tester := mcpIntegrationTester(app, func() state.AppSnapshot { return snap }, 520, 1100)
	if tester.HasText("通用 MCP 配置") || tester.HasText("MCP 通道已连通") {
		t.Fatal("generic panel or feedback shown before interaction")
	}
	click(t, tester, "通用配置")
	tester.Advance(180 * time.Millisecond)
	requireText(t, tester, "适用于 Windsurf、Cline、Cherry Studio 等支持 MCP Stdio 的客户端")
	if preview, ok := tester.AccessByRole(native.RoleTextField, "通用 MCP 配置"); !ok || !preview.ReadOnly {
		t.Fatalf("generic preview unavailable: %+v", preview)
	}
	clickControl(t, tester, native.RoleButton, "复制配置")
	if tester.Clipboard() != config.Snippet {
		t.Fatal("generic snippet was different from clipboard")
	}
	clickControl(t, tester, native.RoleButton, "复制 Command")
	if tester.Clipboard() != config.Command {
		t.Fatal("generic command was different from clipboard")
	}
	clickControl(t, tester, native.RoleButton, "复制 Args")
	args, _ := json.Marshal(config.Args)
	if tester.Clipboard() != string(args) {
		t.Fatal("generic arguments were different from clipboard")
	}
	click(t, tester, "通用配置")
	if tester.HasText("通用 MCP 配置") {
		t.Fatal("generic panel stayed open")
	}
	snap.MCPChannel.Busy = true
	tester.Frame()
	if button, ok := tester.AccessByRole(native.RoleButton, "测试 MCP"); !ok || !button.Disabled {
		t.Fatalf("global test did not disable while running: %+v", button)
	}
	snap.MCPChannel.Busy = false
	snap.MCPChannel.Test = host.MCPTestResult{Stage: host.MCPReady, OnlineNodes: 3}
	tester.Frame()
	requireText(t, tester, "MCP 通道已连通 · 3 台设备在线")
	snap.MCPChannel.Test = host.MCPTestResult{Stage: host.MCPConnect}
	snap.MCPChannel.Error = "主机未响应"
	tester.Frame()
	requireText(t, tester, "主机连接失败：主机未响应")
}

func TestMCPIntegrationChannelActionAndUninstall(t *testing.T) {
	store, paths := newUIStore(t)
	app := New(store, nil, nil)
	target := filepath.Join(filepath.Dir(paths.Core), "cursor.json")
	store.InstallMCP(host.Cursor, target)
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.MCP[host.Cursor].Matches })
	tester := mcpIntegrationTester(app, store.Snapshot, 760, 1000)
	requireText(t, tester, "已接入 1/5")
	clickControl(t, tester, native.RoleButton, "测试 MCP")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.MCPChannel.Test.Stage != "" })
	tester.Frame()
	requireText(t, tester, store.Snapshot().MCPChannel.Test.Stage)
	clickMCPDetail(t, tester, "Cursor", "配置")
	requireText(t, tester, "已写入配置，重启 Cursor 后生效")
	click(t, tester, "移除接入")
	requireText(t, tester, "移除 Cursor 接入")
	if !store.Snapshot().MCP[host.Cursor].Matches {
		t.Fatal("removal ran before confirmation")
	}
	click(t, tester, "返回")
	click(t, tester, "移除接入")
	clickControl(t, tester, native.RoleButton, "移除接入")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.MCP[host.Cursor].Removed })
	tester.Frame()
	requireText(t, tester, "已从配置文件移除 Banyan")
	requireText(t, tester, "已自动备份："+host.ShortenHomePath(target+".banyan.bak"))
}

func newUIStore(t *testing.T) (*state.AppStore, host.Paths) {
	t.Helper()
	dir := t.TempDir()
	paths, err := host.ConfigPaths(filepath.Join(dir, "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	core := config.Defaults()
	core.WorkspaceRoot, core.DataDir = dir, filepath.Join(dir, "data")
	if err := paths.Save(core, host.DesktopConfig{SchemaVersion: 1}); err != nil {
		t.Fatal(err)
	}
	store := state.New(paths, nil)
	t.Cleanup(store.Close)
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Ready && !s.Busy })
	return store, paths
}

func awaitSnapshot(t *testing.T, store *state.AppStore, check func(state.AppSnapshot) bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !check(store.Snapshot()) {
		select {
		case <-store.Changes():
		case <-deadline.C:
			t.Fatalf("store did not publish the expected state: %+v", store.Snapshot().Notice)
		}
	}
}

func TestSettingsSaveDesktopPreferences(t *testing.T) {
	store, paths := newUIStore(t)
	before, err := os.ReadFile(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	login := make(chan bool, 1)
	app := New(store, nil, func(value bool) error { login <- value; return nil })
	app.page, app.settings = settingsPage, newSettingsForm(store.Snapshot())
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, store.Snapshot())
	}, 1040, 1000)
	requireText(t, tester, "保存执行设置")
	click(t, tester, "高级执行设置")
	requireText(t, tester, "多 Agent 配置")
	click(t, tester, "切换登录后启动")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Prefs.StartOnLogin && !s.Busy })
	select {
	case enabled := <-login:
		if !enabled {
			t.Fatal("login callback received the wrong preference")
		}
	default:
		t.Fatal("login callback was not invoked")
	}
	prefs, err := paths.LoadDesktop()
	if err != nil || !prefs.StartOnLogin {
		t.Fatalf("desktop preference not saved: %v, %v", prefs, err)
	}
	after, err := os.ReadFile(paths.Core)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("desktop preference changed the core config: %v", err)
	}
}

func TestSettingsSaveMultipleAgents(t *testing.T) {
	store, paths := newUIStore(t)
	initial := store.Snapshot()
	initial.Settings.Agents = map[string]config.AgentConfig{
		"custom-cli": {Adapter: "custom", Bin: "custom-tool", Env: map[string]string{"KEEP": "unchanged"}},
	}
	store.SaveSettings(state.FullSettings{CoreSettings: initial.Settings})
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return !s.Busy && s.Settings.Agents["custom-cli"].Bin == "custom-tool" })
	app := New(store, nil, nil)
	app.page, app.settings = settingsPage, newSettingsForm(store.Snapshot())
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, store.Snapshot())
	}, 1250, 1760)
	click(t, tester, "高级执行设置")
	tester.Advance(time.Second)
	requireText(t, tester, "多 Agent 配置")
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	requireText(t, tester, "custom-cli")
	click(t, tester, "claude")
	clickControl(t, tester, native.RoleTextField, "可执行文件（留空使用默认）")
	tester.Type("claude-tool")
	clickControl(t, tester, native.RolePopUpButton, "启用方式")
	click(t, tester, "禁用")
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	click(t, tester, "gemini")
	clickControl(t, tester, native.RoleTextField, "默认参数（每行一项）")
	tester.Type("--gemini-flag")
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	click(t, tester, "claude")
	if edited := app.settings.agents["claude"]; edited.bin != "claude-tool" || edited.mode != "disabled" {
		t.Fatalf("switching Agents lost edits: %+v", edited)
	}
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	click(t, tester, "codex")
	clickControl(t, tester, native.RoleTextField, "可执行文件（留空使用默认）")
	tester.Key(native.Cmd, native.KeyA)
	tester.Type("codex-tool")
	clickControl(t, tester, native.RoleTextField, "默认参数（每行一项）")
	tester.Type("--codex-flag")
	click(t, tester, "保存执行设置")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return !s.Busy && s.Settings.CodexBin == "codex-tool" })
	core, _, err := paths.Load()
	claude, gemini, codex := core.Agents["claude"], core.Agents["gemini"], core.Agents["codex"]
	if err != nil || claude.Bin != "claude-tool" || claude.Enabled == nil || *claude.Enabled ||
		!slices.Equal(gemini.Args, []string{"--gemini-flag"}) || core.Agents["custom-cli"].Env["KEEP"] != "unchanged" ||
		core.CodexBin != "codex-tool" || codex.Bin != core.CodexBin ||
		!slices.Equal(core.CodexArgs, []string{"--codex-flag"}) || !slices.Equal(codex.Args, core.CodexArgs) {
		t.Fatalf("saved Agent settings = %+v, Codex = %q %v: %v", core.Agents, core.CodexBin, core.CodexArgs, err)
	}
}

func TestSettingsEditAndSaveOffloadPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store, paths := newUIStore(t)
	app := New(store, nil, nil)
	app.page, app.settings = settingsPage, newSettingsForm(store.Snapshot())
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, store.Snapshot())
	}, 1040, 2300)
	for _, label := range []string{"任务自动分流", "智能自动", "副机优先", "仅手动",
		"同步分流规则到已接入的 AI 客户端", "自定义分流规则", "保存分流策略"} {
		requireText(t, tester, label)
	}
	if radio, ok := tester.AccessByRole(native.RoleRadio, "智能自动"); !ok || !radio.Checked ||
		!app.settings.offload.ShouldSyncClientRules() {
		t.Fatal("legacy config should render automatic mode and enable client sync")
	}
	if tester.HasText("默认节点策略") {
		t.Fatal("custom rules should start collapsed")
	}
	clickControl(t, tester, native.RoleRadio, "副机优先")
	click(t, tester, "切换同步分流规则到已接入的 AI 客户端")
	click(t, tester, "自定义分流规则")
	tester.Advance(time.Second)
	for _, label := range []string{"默认节点策略", "重构建与测试", "Docker 容器", "浏览器与 GUI 自动化",
		"并行隔离编码", "轻量只读命令", "补充自定义规则（可选）"} {
		requireText(t, tester, label)
	}
	clickControl(t, tester, native.RolePopUpButton, "默认节点策略")
	click(t, tester, "最低负载")
	clickControl(t, tester, native.RolePopUpButton, "Docker 容器")
	click(t, tester, "留在本机")
	clickControl(t, tester, native.RoleTextField, "补充自定义规则（可选）")
	tester.Type("先核对副机的工作目录。")
	click(t, tester, "保存分流策略")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool {
		return !s.Busy && s.Notice.Message != ""
	})
	saved := store.Snapshot()
	if saved.Notice.Error || saved.Settings.Offload.Mode != config.OffloadAggressive ||
		saved.Settings.Offload.ShouldSyncClientRules() || saved.Settings.Offload.DefaultStrategy != protocol.LeastLoaded ||
		saved.Settings.Offload.Categories.Docker != config.OffloadActionLocal ||
		saved.Settings.Offload.CustomRules != "先核对副机的工作目录。" {
		t.Fatalf("offload selection was not saved: %+v, %+v", saved.Settings.Offload, saved.Notice)
	}
	tester.Frame()
	requireText(t, tester, saved.Notice.Message)
	clickControl(t, tester, native.RoleRadio, "仅手动")
	click(t, tester, "保存执行设置")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return !s.Busy && s.Notice.Message == "设置已保存" })
	tester.Frame()
	if radio, ok := tester.AccessByRole(native.RoleRadio, "仅手动"); !ok || !radio.Checked {
		t.Fatal("saving execution settings cleared the unsaved policy draft")
	}
	core, _, err := paths.Load()
	if err != nil || core.Offload.Mode != config.OffloadAggressive || core.Offload.ShouldSyncClientRules() ||
		core.Offload.CustomRules != saved.Settings.Offload.CustomRules {
		t.Fatalf("execution settings overwrote saved policy: %+v, %v", core.Offload, err)
	}
}
