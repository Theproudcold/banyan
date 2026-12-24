package state

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"banyan/desktop/internal/host"
	"banyan/internal/bridge"
	"banyan/internal/config"
)

func TestNetworkSettingsValidationAndAliases(t *testing.T) {
	core := config.Defaults()
	core.BridgeAddr = "east.test:443"
	core.BridgeRegions = []config.BridgeRegion{{Name: "west", Addr: "west.test:443", Priority: 1}, {Name: "east", Addr: core.BridgeAddr}}
	draft := networkSettings(core)
	if len(draft.Regions) != 2 || draft.Regions[0].Name != "east" {
		t.Fatal("address alias duplicated")
	}
	draft.DisablePunch = true
	updated, err := draft.apply(core)
	if err != nil || !updated.DisablePunch || !slices.Equal(updated.BridgeRegions, core.BridgeRegions) || updated.BridgeAddr != core.BridgeAddr {
		t.Fatalf("unrelated settings changed: %v", err)
	}
	draft.Regions[1].Addr = draft.Regions[0].Addr
	if _, err := draft.apply(core); err == nil {
		t.Fatal("duplicate address accepted")
	}
	draft.Regions = nil
	updated, err = draft.apply(core)
	if err != nil || updated.BridgeAddr != "" || len(updated.BridgeRegions) != 0 {
		t.Fatal("relay removal left a legacy route")
	}
	snap := AppSnapshot{Prefs: host.DesktopConfig{Mode: host.Worker}, HubPin: "reported by status"}
	if snap.NetworkReadOnlyReason() == "" {
		t.Fatal("unpaired worker can edit cross-network settings")
	}
	snap.PinnedHub = true
	if snap.NetworkReadOnlyReason() != "" {
		t.Fatal("paired worker cannot edit its routes")
	}
	snap.Prefs.Mode = host.Host
	snap.Runtime.ExternalHub = true
	if snap.NetworkReadOnlyReason() == "" {
		t.Fatal("external Hub appeared editable")
	}
}

func TestNetworkProbeAndSave(t *testing.T) {
	paths := testConfigPaths(t)
	dir := filepath.Dir(paths.Core)
	core := config.Defaults()
	core.DataDir, core.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "workspace")
	core.NodeName, core.Token = "network-test", config.GenerateToken()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	core.ListenAddr = l.Addr().String()
	l.Close()
	if err = paths.Save(core, host.DesktopConfig{SchemaVersion: 1, Mode: host.Host, Onboarded: true}); err != nil {
		t.Fatal(err)
	}
	store := New(paths, nil)
	defer store.Close()
	snap := waitConnected(t, store)
	relay, err := bridge.NewRelay([]string{snap.HubPin}, 20, 12, 4)
	if err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	cert := fixture.TLS.Certificates[0]
	fixture.Close()
	ca := filepath.Join(dir, "relay.pem")
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = relay.EnablePunch(ln); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- relay.Serve(ctx, ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	n := NetworkSettings{CA: ca, DisablePunch: true, Regions: []config.BridgeRegion{{Name: "east", Addr: ln.Addr().String()}}}
	store.TestBridges(n)
	tested := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && len(s.NetworkProbe.Results) == 1 })
	result := tested.NetworkProbe.Results[0]
	if result.Error != "" || !result.Punch || result.Millis <= 0 || len(tested.Network.Regions) != 0 {
		t.Fatalf("unexpected probe: %+v", result)
	}
	store.SaveNetwork(n)
	saved := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && (s.BridgeReady || s.Notice.Error) })
	if saved.Notice.Error || !saved.Network.DisablePunch || !slices.Equal(saved.Network.Regions, n.Regions) {
		t.Fatalf("failed to apply: %+v", saved.Notice)
	}
	if saved.ConnectionPath != "lan" {
		t.Fatalf("local management path = %q", saved.ConnectionPath)
	}
	got, prefs, err := paths.Load()
	if err != nil || prefs.Mode != host.Host || got.Token != core.Token || got.BridgeCA != ca || got.BridgeAddr != ln.Addr().String() || !got.DisablePunch {
		t.Fatalf("network configuration did not persist: %v", err)
	}
	before, err := os.ReadFile(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	n.CA = filepath.Join(dir, "missing.pem")
	store.SaveNetwork(n)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Error })
	assertFileBytes(t, paths.Core, before)
	n.CA = ca
	n.DisablePunch = false
	store.SaveNetwork(n)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && s.BridgeReady && !s.Network.DisablePunch })
	before, err = os.ReadFile(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	store.DiagnoseNetwork(false)
	doneProbe := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && !s.DiagnosedAt.IsZero() })
	if !doneProbe.Diagnostic.HubSelf || !doneProbe.Diagnostic.UDP || doneProbe.Diagnostic.Failure != "" || !doneProbe.Diagnostic.Mapped.IsValid() {
		t.Fatalf("network diagnosis: %+v", doneProbe.Diagnostic)
	}
	assertFileBytes(t, paths.Core, before)
}
