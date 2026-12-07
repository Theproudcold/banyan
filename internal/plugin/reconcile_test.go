package plugin

import (
	"strings"
	"sync"
	"testing"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestReconcilePluginProcesses(t *testing.T) {
	host, _ := newFixture(t, nil, nil)
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatal(err)
	}
	first := host.lookup("mock")
	first.mu.Lock()
	proc, timer := first.proc, first.idleTimer
	first.mu.Unlock()
	if proc == nil || timer == nil {
		t.Fatal("expected a running plugin with an idle timer")
	}
	secondCfg := first.cfg
	secondCfg.Name = "second"
	host.Reconcile(config.Config{Plugins: []config.PluginConfig{first.cfg, secondCfg}})
	if host.lookup("mock") != first {
		t.Fatal("unchanged plugin was replaced")
	}
	first.mu.Lock()
	unchanged := first.proc == proc && first.idleTimer == timer
	first.mu.Unlock()
	if !unchanged {
		t.Fatal("unchanged plugin lost its running process or idle timer")
	}
	if _, err := host.Discover(t.Context(), "second"); err != nil {
		t.Fatalf("enabled plugin was not discoverable: %v", err)
	}

	changed := first.cfg.Clone()
	changed.Env["RECONCILE_SETTING"] = "changed"
	host.Reconcile(config.Config{Plugins: []config.PluginConfig{changed}})
	if replacement := host.lookup("mock"); replacement == nil || replacement == first {
		t.Fatal("changed plugin was not replaced")
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("old process is still running")
	}
	first.mu.Lock()
	stopped := first.idleTimer == nil
	first.mu.Unlock()
	if !stopped {
		t.Fatal("old idle timer is still scheduled")
	}
	if _, err := host.Discover(t.Context(), "second"); err == nil {
		t.Fatal("removed plugin was still visible")
	}
	if _, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "echo"}, "reconciled", false); err != nil {
		t.Fatalf("replacement could not launch: %v", err)
	}
}

func TestReconcileConcurrentCallsAndDiscovery(t *testing.T) {
	host, _ := newFixture(t, nil, nil)
	cfg := config.Config{Plugins: []config.PluginConfig{host.lookup("mock").cfg}}
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	start := make(chan struct{})
	group.Go(func() {
		<-start
		for range 8 {
			host.Reconcile(config.Config{})
			host.Reconcile(cfg)
		}
	})
	group.Go(func() {
		<-start
		for range 8 {
			_, _ = host.DiscoverWithRefresh(t.Context(), "mock", true)
		}
	})
	group.Go(func() {
		<-start
		for range 8 {
			_, _ = host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "echo"}, "reconcile-concurrent", false)
		}
	})
	close(start)
	group.Wait()
	host.Reconcile(config.Config{})
	if _, err := host.Discover(t.Context(), "mock"); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("disabled plugin discovery = %v", err)
	}
}
