package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestWorkerNodeConfigHotUpdate(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agents["codex"] = config.AgentConfig{Bin: executable, Args: []string{"--old"}}
	advanced := config.AgentConfig{
		Adapter: "custom", Bin: executable, Env: map[string]string{"LOCAL_SETTING": "private"},
		ModelFlag: "--model", PromptMode: "stdin", SandboxArgs: map[string][]string{"read-only": {"--safe"}},
		HealthArgs: []string{"--health"},
	}
	cfg.Agents["custom-agent"] = advanced
	cfg.Plugins = []config.PluginConfig{{Name: "custom-plugin", Enabled: true, Command: "missing-fixture-tool", Capabilities: []string{"fixture"}}}
	var saved config.Config
	var saves int
	worker, err := New(cfg, WithConfigSaver(func(next config.Config) error { saved = next; saves++; return nil }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.plugins.Close)
	before := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{})
	if !before.Writable || before.Tools != nil || before.ConfigRevision == 0 || before.CodexBin != executable ||
		!slices.Equal(before.CodexArgs, []string{"--old"}) || before.Agents["custom-agent"].Bin != executable {
		t.Fatalf("initial node settings = %+v", before)
	}
	for _, plugin := range before.Plugins {
		if plugin.Name == "ego-lite" {
			t.Fatal("unconfigured ego-lite was listed")
		}
	}
	nextWorkspace := filepath.Join(t.TempDir(), "new-workspace")
	result := worker.UpdateNodeConfig(t.Context(), protocol.UpdateNodeConfigRequest{
		NodeName: new(" New name "), WorkspaceRoot: &nextWorkspace, MaxConcurrentJobs: new(4),
		WorkstationMaxCPU: new(72.5), WorkstationMinFreeMemMB: new(uint64(2000)),
		CodexBin: new("missing-new-codex"), CodexArgs: new([]string{}),
		Agents:  map[string]protocol.NodeAgentSetting{"custom-agent": {Enabled: new(false), Args: []string{}}},
		Plugins: map[string]bool{"custom-plugin": false, "playwright": true},
	})
	if result.Error != "" || !result.Changed || !result.Reloaded || result.Config == nil || result.Node == nil {
		t.Fatalf("update response = %+v", result)
	}
	node, snapshot := result.Node, result.Config
	if node.Name != "New name" || node.MaxConcurrentJobs != 4 || node.WorkstationMaxCPU != 72.5 || node.WorkstationMinFreeMemMB != 2000 ||
		node.Env.WorkspaceRoot != nextWorkspace || len(node.Plugins) != 1 || node.Plugins[0].Name != "playwright" ||
		!slices.Contains(node.Capabilities, "browser") || slices.Contains(node.Capabilities, "fixture") || slices.Contains(node.Capabilities, "agent:custom-agent") ||
		snapshot.ConfigRevision != before.ConfigRevision+1 || snapshot.CodexArgs == nil || len(snapshot.CodexArgs) != 0 {
		t.Fatalf("reloaded node = %+v, settings = %+v", node, snapshot)
	}
	if _, err := worker.plugins.Discover(t.Context(), "custom-plugin"); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("disabled plugin remained active: %v", err)
	}
	root, _, target, err := worker.resolveTransferTarget("artifact.txt")
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
	resolved, err := filepath.EvalSymlinks(nextWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if target != filepath.Join(resolved, "artifact.txt") {
		t.Fatalf("transfer target = %q", target)
	}
	advanced.Enabled, advanced.Args = new(false), []string{}
	if saves != 1 || !reflect.DeepEqual(saved.Agents["custom-agent"], advanced) ||
		saved.CodexBin != "missing-new-codex" || saved.Agents["codex"].Bin != saved.CodexBin ||
		saved.Agents["codex"].Args == nil || len(saved.Agents["codex"].Args) != 0 {
		t.Fatalf("saved agents = %#v, saves = %d", saved.Agents, saves)
	}
	result = worker.UpdateNodeConfig(t.Context(), protocol.UpdateNodeConfigRequest{
		ReplaceAgents: true,
		Agents:        map[string]protocol.NodeAgentSetting{"custom-agent": {Bin: executable}, "codex": {Bin: executable, Args: []string{"--updated"}}},
		CodexArgs:     new([]string{"--legacy"}),
	})
	if result.Error != "" || saves != 2 || len(saved.Agents) != 2 || saved.Agents["custom-agent"].Enabled != nil ||
		saved.Agents["custom-agent"].Args != nil || saved.Agents["custom-agent"].PromptMode != "stdin" ||
		!slices.Equal(saved.CodexArgs, []string{"--updated"}) || saved.CodexBin != executable {
		t.Fatalf("replaced agents = %#v, update = %+v", saved.Agents, result)
	}
	noChange := worker.UpdateNodeConfig(t.Context(), protocol.UpdateNodeConfigRequest{Plugins: map[string]bool{"playwright": true}})
	if noChange.Error != "" || noChange.Changed || noChange.Reloaded || saves != 2 || noChange.Config.ConfigRevision != result.Config.ConfigRevision {
		t.Fatalf("no-op = %+v, saves = %d", noChange, saves)
	}
}

func TestWorkerNodeConfigValidationAndSaveFailure(t *testing.T) {
	cfg := integrationConfig(t)
	var saves int
	worker, err := New(cfg, WithConfigSaver(func(config.Config) error { saves++; return errors.New("disk full") }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.plugins.Close)
	before := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{})
	invalidRoot := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(invalidRoot, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		want  string
		patch protocol.UpdateNodeConfigRequest
	}{
		{"node_name", protocol.UpdateNodeConfigRequest{NodeName: new(" ")}},
		{"workspace_root", protocol.UpdateNodeConfigRequest{WorkspaceRoot: new("")}},
		{"workspace_root", protocol.UpdateNodeConfigRequest{WorkspaceRoot: &invalidRoot}},
		{"max_concurrent_jobs", protocol.UpdateNodeConfigRequest{MaxConcurrentJobs: new(-1)}},
		{"workstation_max_cpu", protocol.UpdateNodeConfigRequest{WorkstationMaxCPU: new(math.NaN())}},
		{"workstation_max_cpu", protocol.UpdateNodeConfigRequest{WorkstationMaxCPU: new(100.01)}},
		{"workstation_max_cpu", protocol.UpdateNodeConfigRequest{WorkstationMaxCPU: new(-0.01)}},
		{"unknown plugin", protocol.UpdateNodeConfigRequest{Plugins: map[string]bool{"ego-lite": true}}},
		{"unknown plugin", protocol.UpdateNodeConfigRequest{Plugins: map[string]bool{"invalid": false}}},
	} {
		result := worker.UpdateNodeConfig(t.Context(), test.patch)
		if result.Changed || result.Reloaded || !strings.Contains(result.Error, test.want) || saves != 0 {
			t.Errorf("patch %+v = %+v, saves = %d", test.patch, result, saves)
		}
	}
	result := worker.UpdateNodeConfig(t.Context(), protocol.UpdateNodeConfigRequest{
		NodeName: new("will not save"), WorkspaceRoot: new(t.TempDir()), Plugins: map[string]bool{"docker": true},
	})
	if result.Changed || result.Reloaded || !strings.Contains(result.Error, "disk full") || saves != 1 {
		t.Fatalf("failed save = %+v, saves = %d", result, saves)
	}
	if actual := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{}); !reflect.DeepEqual(actual, before) {
		t.Fatalf("failed update changed configuration: %+v", actual)
	}
	if _, err := worker.plugins.Discover(t.Context(), "docker"); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("failed update altered host plugins: %v", err)
	}
}

func TestWorkerNodeConfigPublishesAfterSave(t *testing.T) {
	cfg := integrationConfig(t)
	saving, finish := make(chan struct{}), make(chan struct{})
	worker, err := New(cfg, WithConfigSaver(func(config.Config) error {
		close(saving)
		<-finish
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.plugins.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	defer release()
	done := make(chan protocol.UpdateNodeConfigResponse, 1)
	go func() {
		done <- worker.UpdateNodeConfig(ctx, protocol.UpdateNodeConfigRequest{NodeName: new("Saved name")})
	}()
	select {
	case <-saving:
	case <-time.After(5 * time.Second):
		t.Fatal("save did not start")
	}
	before := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{})
	if before.NodeName != cfg.NodeName {
		t.Fatalf("settings changed during save: %+v", before)
	}
	cancel()
	release()
	select {
	case result := <-done:
		if result.Error != "" || !result.Reloaded || result.Config.NodeName != "Saved name" ||
			result.Config.ConfigRevision != before.ConfigRevision+1 {
			t.Fatalf("saved settings were not applied: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("update did not finish after saving")
	}
}

func TestWorkerNodeConfigConcurrentAccess(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.NodeName = "node-0"
	cfg.Agents = disabledBuiltinAgents()
	cfg.Plugins = []config.PluginConfig{{Name: "ego-lite", Command: "@self"}}
	worker, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.plugins.Close)
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := 1; i <= 12; i++ {
		group.Go(func() {
			<-start
			update := worker.UpdateNodeConfig(t.Context(), protocol.UpdateNodeConfigRequest{
				NodeName: new(fmt.Sprintf("node-%d", i)), MaxConcurrentJobs: &i,
				Plugins: map[string]bool{"ego-lite": i%2 == 0},
			})
			if update.Error != "" || !update.Reloaded || update.Config.Writable || update.Node.MaxConcurrentJobs != i {
				t.Errorf("update %d = %+v", i, update)
			}
		})
	}
	group.Go(func() {
		<-start
		for range 20 {
			if err := worker.discovery.refresh(t.Context(), false); err != nil {
				t.Error(err)
			}
			config := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{})
			if config.NodeName != fmt.Sprintf("node-%d", config.MaxConcurrentJobs) {
				t.Errorf("inconsistent config snapshot: %+v", config)
			}
			info := worker.sampleRegistration()
			if info.Name != fmt.Sprintf("node-%d", info.MaxConcurrentJobs) {
				t.Errorf("inconsistent registration: %+v", info)
			}
		}
	})
	close(start)
	group.Wait()
	final := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{})
	if final.ConfigRevision != 13 {
		t.Fatalf("configuration revision = %d, want 13", final.ConfigRevision)
	}
}

func TestWorkerNodeConfigListsRequestedTools(t *testing.T) {
	cfg := integrationConfig(t)
	missing := filepath.Join(t.TempDir(), "missing-tool")
	cfg.CodexBin = missing
	cfg.Plugins = []config.PluginConfig{{Name: "custom-plugin", Command: missing}}
	worker, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.plugins.Close)
	tools := worker.GetNodeConfig(t.Context(), protocol.GetNodeConfigRequest{IncludeTools: true}).Tools
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
		if (tool.Name == "codex" || tool.Name == missing) && tool.Status != "missing" {
			t.Errorf("expected a missing tool: %+v", tool)
		}
	}
	if !slices.Equal(names, []string{"npx", "uvx", "adb", "docker", "codex", "ego-browser", missing}) {
		t.Fatalf("tools = %v", names)
	}
}
