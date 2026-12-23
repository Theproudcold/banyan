package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestCLINodeConfigE2E(t *testing.T) {
	const (
		nodeID      = "cli-config-worker"
		adminToken  = "cli-config-e2e-admin"
		workerToken = "cli-config-e2e-worker"
		preset      = "chrome-devtools"
		fixture     = "mobile-adb"
		updatedName = "Updated CLI worker"
		updatedJobs = 4
		updatedCPU  = 72.0
	)
	dir := t.TempDir()
	exe := filepath.Join(dir, "banyan.exe")
	buildCtx, cancelBuild := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", exe, "./cmd/banyan")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Banyan: %v\n%s", err, output)
	}

	hubCfg := config.Defaults()
	hubCfg.ListenAddr, hubCfg.Token = "127.0.0.1:0", adminToken
	hubCfg.DataDir = filepath.Join(dir, "hub-data")
	hubCfg.WorkerTokens = map[string]string{nodeID: workerToken}
	hubPath := filepath.Join(dir, "hub.json")
	if err := hubCfg.SaveNew(hubPath); err != nil {
		t.Fatal(err)
	}
	hubLog := filepath.Join(dir, "hub.log")
	startNodeConfigProcess(t, exe, hubLog, "hub", "--config", hubPath)
	var hubURL string
	dashboard := regexp.MustCompile(`\(dashboard (http://127\.0\.0\.1:[0-9]+)/\)`)
	waitNodeConfigCLI(t, "Hub listening address", func() bool {
		raw, _ := os.ReadFile(hubLog)
		if match := dashboard.FindSubmatch(raw); match != nil {
			hubURL = string(match[1])
		}
		return hubURL != ""
	})

	workerCfg := config.Defaults()
	workerCfg.NodeID, workerCfg.NodeName, workerCfg.Role = nodeID, "Original CLI worker", protocol.Runner
	workerCfg.HubURL, workerCfg.Token = hubURL, workerToken
	workerCfg.DataDir, workerCfg.WorkspaceRoot = filepath.Join(dir, "worker-data"), filepath.Join(dir, "workspace")
	workerCfg.MaxConcurrentJobs = 1
	workerCfg.Agents = map[string]config.AgentConfig{"claude": {Bin: "fixture-claude", Args: []string{"--original"}}}
	presets := config.PresetPlugins(runtime.GOOS)
	index := slices.IndexFunc(presets, func(p config.PluginConfig) bool { return p.Name == fixture })
	if index < 0 {
		t.Fatalf("missing %s plugin preset", fixture)
	}
	seededPlugin := presets[index]
	seededPlugin.Enabled = true
	workerCfg.Plugins = []config.PluginConfig{seededPlugin}
	workerPath := filepath.Join(dir, "worker.json")
	if err := workerCfg.SaveNew(workerPath); err != nil {
		t.Fatal(err)
	}
	readDocument := func() map[string]json.RawMessage {
		t.Helper()
		raw, err := os.ReadFile(workerPath)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]json.RawMessage
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	document := readDocument()
	document["future_extension"] = json.RawMessage(`{"nested":[true,{"number":9007199254740993}],"mode":"keep"}`)
	raw, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	original := readDocument()
	stopWorker := startNodeConfigProcess(t, exe, filepath.Join(dir, "worker.log"), "worker", "--config", workerPath)

	client := &http.Client{Timeout: 10 * time.Second}
	request := func(method, path, token string, body []byte, want int, result any) error {
		req, err := http.NewRequestWithContext(t.Context(), method, hubURL+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			message, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("%s %s returned %d, want %d: %s", method, path, resp.StatusCode, want, message)
		}
		if result != nil {
			return json.NewDecoder(resp.Body).Decode(result)
		}
		return nil
	}
	getNode := func() (protocol.NodeInfo, error) {
		var status hub.Status
		err := request(http.MethodGet, "/api/status", adminToken, nil, http.StatusOK, &status)
		for _, node := range status.Nodes {
			if node.NodeID == nodeID {
				return node, err
			}
		}
		return protocol.NodeInfo{}, err
	}
	waitOnline := func(description string, online bool) {
		t.Helper()
		waitNodeConfigCLI(t, description, func() bool {
			node, err := getNode()
			return err == nil && node.NodeID == nodeID && node.Online == online
		})
	}
	waitOnline("worker registration", true)
	path := "/api/nodes/" + nodeID + "/config"
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var body []byte
		if method == http.MethodPut {
			body = []byte(`{"node_name":"Forbidden update"}`)
		}
		if err := request(method, path, workerToken, body, http.StatusForbidden, nil); err != nil {
			t.Fatal(err)
		}
	}
	getConfig := func() protocol.NodeConfigSnapshot {
		t.Helper()
		var snap protocol.NodeConfigSnapshot
		if err := request(http.MethodGet, path+"?tools=0", adminToken, nil, http.StatusOK, &snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}
	pluginEnabled := func(snap protocol.NodeConfigSnapshot, name string, enabled bool) bool {
		return slices.ContainsFunc(snap.Plugins, func(p protocol.NodePluginSetting) bool {
			return p.Name == name && p.Enabled == enabled
		})
	}
	before := getConfig()
	if before.NodeID != nodeID || !before.Writable || before.Tools != nil || before.NodeName != workerCfg.NodeName ||
		before.WorkspaceRoot != workerCfg.WorkspaceRoot || before.MaxConcurrentJobs != workerCfg.MaxConcurrentJobs ||
		before.WorkstationMaxCPU != workerCfg.WorkstationMaxCPU || before.WorkstationMinFreeMemMB != workerCfg.WorkstationMinFreeMemMB ||
		!pluginEnabled(before, fixture, true) || !pluginEnabled(before, preset, false) ||
		before.Agents["claude"].Bin != "fixture-claude" || !slices.Equal(before.Agents["claude"].Args, []string{"--original"}) {
		t.Fatalf("initial worker config = %+v", before)
	}

	claude := protocol.NodeAgentSetting{Enabled: new(false), Bin: "updated-claude", Args: []string{"--updated"}}
	patch, err := json.Marshal(protocol.UpdateNodeConfigRequest{
		NodeName: new(updatedName), MaxConcurrentJobs: new(updatedJobs), WorkstationMaxCPU: new(updatedCPU),
		Plugins: map[string]bool{preset: true}, Agents: map[string]protocol.NodeAgentSetting{"claude": claude},
	})
	if err != nil {
		t.Fatal(err)
	}
	var update protocol.UpdateNodeConfigResponse
	if err := request(http.MethodPut, path, adminToken, patch, http.StatusOK, &update); err != nil {
		t.Fatal(err)
	}
	if !update.Changed || !update.Reloaded || update.NodeID != nodeID || update.Node == nil || update.Config == nil ||
		update.Config.ConfigRevision <= before.ConfigRevision {
		t.Fatalf("PUT worker config = %+v", update)
	}
	assertConfig := func(phase string, snap protocol.NodeConfigSnapshot) {
		t.Helper()
		if snap.NodeID != nodeID || !snap.Writable || snap.Tools != nil || snap.NodeName != updatedName ||
			snap.MaxConcurrentJobs != updatedJobs || snap.WorkstationMaxCPU != updatedCPU ||
			!pluginEnabled(snap, preset, true) || !pluginEnabled(snap, fixture, true) || !reflect.DeepEqual(snap.Agents["claude"], claude) {
			t.Fatalf("%s config = %+v", phase, snap)
		}
	}
	assertNode := func(phase string, node protocol.NodeInfo) {
		t.Helper()
		if node.NodeID != nodeID || node.Name != updatedName || node.MaxConcurrentJobs != updatedJobs || node.WorkstationMaxCPU != updatedCPU ||
			!slices.Contains(node.Capabilities, preset) || !slices.ContainsFunc(node.Plugins, func(p protocol.PluginSummary) bool { return p.Name == preset }) ||
			!slices.ContainsFunc(node.Agents, func(a protocol.AgentStatus) bool { return a.Name == "claude" && !a.Enabled }) {
			t.Fatalf("%s node = %+v", phase, node)
		}
	}
	assertStatus := func(phase string) {
		t.Helper()
		node, err := getNode()
		if err != nil || !node.Online {
			t.Fatalf("%s status: online=%t, err=%v", phase, node.Online, err)
		}
		assertNode(phase, node)
	}
	assertConfig("PUT response", *update.Config)
	assertNode("PUT response", *update.Node)
	assertStatus("immediately after PUT")

	persisted, err := config.Load(workerPath)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.NodeName != updatedName || persisted.MaxConcurrentJobs != updatedJobs || persisted.WorkstationMaxCPU != updatedCPU ||
		!slices.ContainsFunc(persisted.Plugins, func(p config.PluginConfig) bool { return p.Name == preset && p.Enabled }) ||
		persisted.Agents["claude"].Enabled == nil || *persisted.Agents["claude"].Enabled ||
		persisted.Agents["claude"].Bin != claude.Bin || !slices.Equal(persisted.Agents["claude"].Args, claude.Args) {
		t.Fatal("worker settings were not persisted")
	}
	after := readDocument()
	for _, key := range []string{"token", "hub_url", "future_extension"} {
		if !bytes.Equal(original[key], after[key]) {
			t.Errorf("worker config changed unmanaged field %q", key)
		}
	}

	stopWorker()
	waitOnline("original worker process disconnects", false)
	startNodeConfigProcess(t, exe, filepath.Join(dir, "worker-restart.log"), "worker", "--config", workerPath)
	waitOnline("restarted worker process registers", true)
	assertStatus("after worker restart")
	assertConfig("after worker restart", getConfig())
}

func startNodeConfigProcess(t *testing.T, exe, logPath string, args ...string) func() {
	t.Helper()
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(exe, args...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Env = append(os.Environ(), "BANYAN_HUB_URL=", "BANYAN_TOKEN=", "BANYAN_TLS_CA=")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", args[0], err)
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			raw, _ := os.ReadFile(logPath)
			t.Logf("%s:\n%s", filepath.Base(logPath), raw)
		}
	})
	return stop
}

func waitNodeConfigCLI(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
