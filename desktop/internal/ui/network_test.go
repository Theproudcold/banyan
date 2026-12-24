package ui

import (
	"net/netip"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestNetworkSettingsNavigation(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := store.Snapshot()
	snap.Prefs.Mode = host.Host
	snap.Connection = state.Connected
	snap.Nodes = []state.Node{{ID: "worker", Name: "外地电脑", Online: true, Network: protocol.NetworkMetrics{Path: "p2p", RTTMillis: 12.5}}}
	app.navigate(settingsPage, snap)
	app.settings.name = "未保存的设备名"
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, snap)
	}, 1040, 900)
	click(t, tester, "网络与跨网连接")
	requireText(t, tester, "NAT 自动打洞")
	requireText(t, tester, "Bridge 地址")
	requireText(t, tester, "P2P 直连")
	requireText(t, tester, "往返 12.5 ms")
	click(t, tester, "切换NAT 自动打洞")
	if app.settings.network.punch {
		t.Fatal("toggle didn't change the draft")
	}
	click(t, tester, "切换NAT 自动打洞")
	click(t, tester, "添加区域")
	if len(app.settings.network.regions) != 2 {
		t.Fatal("region was not added")
	}
	click(t, tester, "返回设置")
	if !app.confirmOpen {
		t.Fatal("missing discard confirmation")
	}
}

func TestNetworkSettingsRoles(t *testing.T) {
	store, _ := newUIStore(t)
	for _, test := range []struct {
		mode   host.Mode
		pinned bool
		label  string
	}{
		{host.Worker, false, "使用安全邀请连接"},
		{host.Worker, true, "保存网络设置"},
		{host.Control, true, "保存网络设置"},
		{host.Host, false, "如何部署 Bridge"},
	} {
		app := New(store, nil, nil)
		snap := store.Snapshot()
		snap.Prefs.Mode = test.mode
		snap.PinnedHub = test.pinned
		snap.WorkerOnly = test.mode == host.Worker
		app.navigate(settingsPage, snap)
		app.settings.name = "未保存的设备名"
		app.navigate(networkPage, snap)
		tester := native.NewTester(func(c *native.Context) {
			c.SetTheme(app.nativeTheme(false))
			app.shell(c, snap)
		}, 840, 720)
		requireText(t, tester, test.label)
		if !test.pinned && test.mode == host.Worker {
			click(t, tester, "使用安全邀请连接")
			if !app.editingRole || !app.form.showInvite || app.form.mode != host.Worker {
				t.Fatal("unpaired worker did not reach the invite form")
			}
			continue
		}
		click(t, tester, "返回设置")
		if app.page != settingsPage || app.settings.name != "未保存的设备名" {
			t.Fatal("lost settings draft on return")
		}
	}
}

func TestNetworkSidebarAndDiagnostics(t *testing.T) {
	store, _ := newUIStore(t)
	for _, mode := range []host.Mode{host.Host, host.Worker, host.Control} {
		app := New(store, nil, nil)
		snap := store.Snapshot()
		snap.Prefs.Mode = mode
		snap.PinnedHub = mode != host.Host
		snap.WorkerOnly = mode == host.Worker
		snap.Network.Regions = []config.BridgeRegion{{Name: "default", Addr: "bridge.example.com:443"}}
		snap.DiagnosedAt = time.Now()
		snap.Diagnostic = bridge.Diagnostic{Address: "bridge.example.com:443", HubSelf: mode == host.Host, UDP: true, Local: netip.MustParseAddrPort("192.168.1.2:5050"), Mapped: netip.MustParseAddrPort("192.0.2.1:5051"), Failure: "quic_timeout", SameExit: true}
		tester := native.NewTester(func(c *native.Context) {
			c.SetTheme(app.nativeTheme(false))
			app.shell(c, snap)
		}, 840, 720)
		click(t, tester, "网络设置")
		requireText(t, tester, "运行诊断")
		if app.settings.network.publicSTUN {
			t.Fatal("public STUN should be opt-in")
		}
		click(t, tester, "使用公共 STUN")
		if !app.settings.network.publicSTUN || app.settings.network.changed(snap.Network) {
			t.Fatal("STUN option must be independent of saved preferences")
		}
		requireText(t, tester, "192.0.2.1:5051")
		requireText(t, tester, diagnosticMessage("quic_timeout"))
		requireText(t, tester, "NAT 类型  端口已转换")
		click(t, tester, "返回设置")
		if app.page != settingsPage || app.settings.agents == nil {
			t.Fatal("settings not initialized from sidebar")
		}
	}
}

func TestNetworkRegionDraft(t *testing.T) {
	f := newNetworkForm(state.NetworkSettings{Regions: []config.BridgeRegion{{Name: "one", Addr: "one.test:443", Priority: 2}}})
	f.regions = append(f.regions, networkRegion{"two", "two.test:443", "100"})
	if _, err := f.settings(); err == nil {
		t.Fatal("accepted priority above 99")
	}
	f.regions[1].priority = "0"
	n, err := f.settings()
	if err != nil || len(n.Regions) != 2 || n.Regions[0].Priority != 2 {
		t.Fatalf("invalid region edit: %v", err)
	}
}
