package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func disabledBuiltinAgents() map[string]config.AgentConfig {
	agents := (config.Config{}).EffectiveAgents()
	for name, cfg := range agents {
		cfg.Enabled = new(false)
		agents[name] = cfg
	}
	return agents
}

func TestCapabilitySnapshotsAndActiveAgentProtection(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	cfg.Capabilities = []string{"shell", "shell", "custom-static"}
	cfg.Plugins = []config.PluginConfig{
		{Enabled: true, Capabilities: []string{"browser", "shell"}},
		{Capabilities: []string{"ignored"}},
	}
	home := t.TempDir()
	bin := filepath.Join(home, "fixture")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(bin, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Agents["codex"] = config.AgentConfig{
		Bin: bin, HealthArgs: []string{"version"},
		Env: map[string]string{"CODEX_HOME": home, "OPENAI_API_KEY": "", "CODEX_API_KEY": ""},
	}

	var probeCalls int
	deviceState := protocol.DeviceCapabilities{
		DockerReady: true, ADBAuthorized: 1, ADBUnauthorized: 2, GPUAvailable: true, GPUs: []string{"Z", "A"},
	}
	node, err := New(cfg, WithCapabilityProbes(
		func(_ context.Context, path string, args []string, env map[string]string) (string, error) {
			probeCalls++
			if path != bin || !slices.Equal(args, []string{"version"}) || env["CODEX_HOME"] != home {
				t.Errorf("unexpected probe input: %q, %v, %v", path, args, env)
			}
			return "fixture 1.0", nil
		},
		func(context.Context) protocol.DeviceCapabilities { return deviceState },
	))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	initial := node.sampleRegistration()
	want := []string{"shell", "custom-static", "browser", "agent:codex", "codex"}
	found := agentStatus(t, initial.Agents, "codex")
	if found.Status != protocol.AgentReady || !found.Enabled || found.BinPath != bin || found.AuthStatus != protocol.AuthUnknown ||
		initial.Env.Devices != nil || probeCalls != 0 || initial.CapabilityRev == 0 || !slices.Equal(initial.Capabilities, want) {
		t.Fatalf("initial registration = %+v, Codex = %+v", initial, found)
	}

	refresh := func(deep bool) protocol.NodeUpdatePayload {
		t.Helper()
		if err := node.discovery.refresh(t.Context(), deep); err != nil {
			t.Fatal(err)
		}
		return node.discovery.current()
	}
	first := refresh(true)
	if got := agentStatus(t, first.Agents, "codex"); got.Version != "fixture 1.0" ||
		first.CapabilityRev != initial.CapabilityRev+1 || !slices.Equal(first.Capabilities, append(want, "docker", "mobile", "gpu")) ||
		first.Env.Devices.ADBUnauthorized != 2 || !slices.Equal(first.Env.Devices.GPUs, []string{"A", "Z"}) {
		t.Fatalf("deep probe = %+v, Codex = %+v", first, got)
	}
	deviceState.GPUs = []string{"A", "Z"}
	if next := refresh(true); next.CapabilityRev != first.CapabilityRev {
		t.Fatalf("equivalent deep probe changed the revision: %d → %d", first.CapabilityRev, next.CapabilityRev)
	}

	credentials := filepath.Join(home, "auth.json")
	if err := os.WriteFile(credentials, []byte("credential fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	authenticated := refresh(false)
	if got := agentStatus(t, authenticated.Agents, "codex"); got.AuthStatus != protocol.AuthAuthenticated ||
		authenticated.CapabilityRev != first.CapabilityRev+1 {
		t.Fatalf("credential change = %+v, revision %d", got, authenticated.CapabilityRev)
	}
	select {
	case <-node.discovery.probeNow:
	default:
		t.Fatal("credential change did not schedule a deep probe")
	}
	stale := time.Now().Add(-time.Hour)
	if err := os.Chtimes(credentials, stale, stale); err != nil {
		t.Fatal(err)
	}
	if unchanged := refresh(false); unchanged.CapabilityRev != authenticated.CapabilityRev {
		t.Fatal("credential mtime changed the published revision")
	}
	select {
	case <-node.discovery.probeNow:
	default:
		t.Fatal("credential mtime change did not schedule a deep probe")
	}

	node.active["busy"] = activeJob{agent: "codex"}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	protected := refresh(true)
	if got := agentStatus(t, protected.Agents, "codex"); got.Status != protocol.AgentReady ||
		protected.CapabilityRev != authenticated.CapabilityRev || !node.active["busy"].rescan {
		t.Fatalf("active agent lost readiness: %+v", got)
	}
	delete(node.active, "busy")
	missing := refresh(false)
	if got := agentStatus(t, missing.Agents, "codex"); got.Status != protocol.AgentUnavailable || got.Enabled ||
		missing.CapabilityRev != protected.CapabilityRev+1 || slices.Contains(missing.Capabilities, "codex") || slices.Contains(missing.Capabilities, "agent:codex") {
		t.Fatalf("missing agent still advertised: %+v, %v", got, missing.Capabilities)
	}
}

func TestVersionProbeReadiness(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	cfg.Agents["codex"] = config.AgentConfig{}
	cfg.CodexBin = "fixture-codex"
	errs := []error{
		errors.New("unsupported --version"), context.DeadlineExceeded, context.DeadlineExceeded,
		nil, os.ErrPermission, exec.ErrNotFound, nil,
	}
	node, err := New(cfg, func(node *Worker) {
		node.discovery.resolveBin = func(bin string) (string, bool) { return bin, true }
	}, WithCapabilityProbes(func(context.Context, string, []string, map[string]string) (string, error) {
		err := errs[0]
		errs = errs[1:]
		return "fixture 1.0", err
	}, func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	for i, want := range []string{
		protocol.AgentReady, protocol.AgentReady, protocol.AgentDegraded,
		protocol.AgentReady, protocol.AgentUnavailable, protocol.AgentUnavailable, protocol.AgentReady,
	} {
		if err := node.discovery.refresh(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		snapshot := node.discovery.current()
		if got := agentStatus(t, snapshot.Agents, "codex"); got.Status != want ||
			slices.Contains(snapshot.Capabilities, "agent:codex") != (want == protocol.AgentReady) {
			t.Fatalf("probe %d: status %q, capabilities %v, want status %q", i, got.Status, snapshot.Capabilities, want)
		}
	}
}

func TestDiscoveryRefreshAndNodeUpdateOverWebSocket(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	connections := make(chan *ws.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Upgrade(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case connections <- conn:
		default:
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	cfg.HubURL = server.URL
	var mobile atomic.Bool
	node, err := New(cfg, WithCapabilityProbes(nil, func(context.Context) protocol.DeviceCapabilities {
		if mobile.Load() {
			return protocol.DeviceCapabilities{ADBAuthorized: 1}
		}
		return protocol.DeviceCapabilities{}
	}))
	if err != nil {
		t.Fatal(err)
	}
	startWorker(t, node)
	var conn *ws.Conn
	select {
	case conn = <-connections:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not connect")
	}
	t.Cleanup(func() { _ = conn.Close() })

	read := func() protocol.Envelope {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		raw, err := conn.ReadText()
		if err != nil {
			t.Fatal(err)
		}
		var frame protocol.Envelope
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	send := func(kind protocol.MessageType, id string, payload any) {
		t.Helper()
		frame, err := protocol.NewEnvelope(kind, id, cfg.NodeID, payload)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteText(raw); err != nil {
			t.Fatal(err)
		}
	}
	frame := read()
	var registration protocol.NodeInfo
	if frame.Type != protocol.Register || json.Unmarshal(frame.Payload, &registration) != nil || registration.Env.Devices != nil {
		t.Fatalf("registration = %+v %s", frame.Type, frame.Payload)
	}
	send(protocol.RegisterAck, "", protocol.PauseState{})
	var first protocol.NodeUpdatePayload
	for first.CapabilityRev == 0 {
		frame = read()
		if frame.Type == protocol.NodeUpdate && json.Unmarshal(frame.Payload, &first) != nil {
			t.Fatalf("invalid node update: %s", frame.Payload)
		}
	}
	if first.CapabilityRev != registration.CapabilityRev+1 || first.Env.Devices == nil {
		t.Fatalf("registration-triggered update = %+v", first)
	}

	mobile.Store(true)
	send(protocol.RefreshNode, "refresh-test", protocol.RefreshNodeRequest{Deep: true})
	var update protocol.NodeUpdatePayload
	var reply protocol.RefreshNodeResponse
	for update.CapabilityRev == 0 || reply.CapabilityRev == 0 {
		frame = read()
		switch frame.Type {
		case protocol.NodeUpdate:
			if err := json.Unmarshal(frame.Payload, &update); err != nil {
				t.Fatal(err)
			}
		case protocol.RefreshNodeResult:
			if frame.RequestID != "refresh-test" || json.Unmarshal(frame.Payload, &reply) != nil || reply.Error != "" {
				t.Fatalf("refresh reply = %+v: %s", frame, frame.Payload)
			}
		}
	}
	if reply.NodeID != cfg.NodeID || reply.CapabilityRev != first.CapabilityRev+1 || reply.CapabilityRev != update.CapabilityRev ||
		!slices.Equal(reply.Capabilities, []string{"shell", "mobile"}) || !slices.Equal(reply.Capabilities, update.Capabilities) ||
		update.Env.Devices.ADBAuthorized != 1 {
		t.Fatalf("refresh reply = %+v, update = %+v", reply, update)
	}
}

func TestDockerPluginCapabilityGatedByDockerReady(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	cfg.Plugins = []config.PluginConfig{
		{Name: "docker", Enabled: true, Capabilities: []string{"docker"}},
	}
	var ready atomic.Bool
	node, err := New(cfg, WithCapabilityProbes(nil, func(context.Context) protocol.DeviceCapabilities {
		if ready.Load() {
			return protocol.DeviceCapabilities{DockerReady: true}
		}
		return protocol.DeviceCapabilities{DockerReady: false, DockerDetail: "docker info timed out"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	if err := node.discovery.refresh(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got := node.discovery.current(); slices.Contains(got.Capabilities, "docker") {
		t.Fatalf("docker capability advertised while docker_ready=false: %v", got.Capabilities)
	}
	ready.Store(true)
	if err := node.discovery.refresh(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got := node.discovery.current(); !slices.Contains(got.Capabilities, "docker") {
		t.Fatalf("docker capability missing while docker_ready=true: %v", got.Capabilities)
	}
}

func TestADBDeviceCounts(t *testing.T) {
	authorized, unauthorized := adbDeviceCounts("* daemon started successfully\r\nList of devices attached\r\nemulator-5554\tdevice\r\n123 unauthorized\n456 offline\n")
	if authorized != 1 || unauthorized != 1 {
		t.Fatalf("counted %d authorized, %d unauthorized", authorized, unauthorized)
	}
}

func agentStatus(t *testing.T, agents []protocol.AgentStatus, name string) protocol.AgentStatus {
	t.Helper()
	i := slices.IndexFunc(agents, func(status protocol.AgentStatus) bool { return status.Name == name })
	if i < 0 {
		t.Fatalf("missing agent %q in %+v", name, agents)
	}
	return agents[i]
}
