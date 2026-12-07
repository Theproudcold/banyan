package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestAdminTokenCLI(t *testing.T) {
	cfg := newAdminTestConfig(t)
	const configuredToken = "configured-worker-token-fixture"
	cfg.WorkerTokens = map[string]string{"configured": configuredToken}
	cli := startAdminTestCLI(t, cfg)
	for _, nodeID := range []string{".", "..", "worker +?#% 中文"} {
		issued := adminJSON[hub.IssuedToken](t, cli("token", "issue", "--node-id", nodeID, "--json"))
		if issued.NodeID != nodeID || issued.Token == "" || issued.CreatedAt.IsZero() {
			t.Fatalf("incomplete issuance metadata for %q", nodeID)
		}

		data := cli("token", "list", "--json")
		if bytes.Contains(data, []byte(issued.Token)) || bytes.Contains(data, []byte(configuredToken)) {
			t.Fatal("token list exposed a worker token")
		}
		listed := adminJSON[[]hub.TokenInfo](t, data)
		if len(listed) != 2 || !slices.ContainsFunc(listed, func(info hub.TokenInfo) bool {
			return info.NodeID == nodeID && info.Source == "store" && info.CreatedAt.Equal(issued.CreatedAt)
		}) || !slices.ContainsFunc(listed, func(info hub.TokenInfo) bool {
			return info.NodeID == "configured" && info.Source == "config" && info.CreatedAt.IsZero()
		}) {
			t.Fatalf("unexpected token metadata: %+v", listed)
		}
		text := string(cli("token", "list"))
		if !strings.Contains(text, "Created at (UTC)") || !strings.Contains(text, nodeID) || strings.Contains(text, issued.Token) {
			t.Fatalf("unexpected token table for node %q", nodeID)
		}

		revoked := adminJSON[struct {
			NodeID  string `json:"node_id"`
			Revoked bool   `json:"revoked"`
		}](t, cli("token", "revoke", "--node-id", nodeID, "--json"))
		if revoked.NodeID != nodeID || !revoked.Revoked {
			t.Fatalf("revoke = %+v", revoked)
		}
		if remaining := adminJSON[[]hub.TokenInfo](t, cli("token", "list", "--json")); len(remaining) != 1 || remaining[0].NodeID != "configured" {
			t.Fatalf("tokens after revocation: %+v", remaining)
		}
	}
	if issued := string(cli("token", "issue", "--node-id", "text-issue")); !strings.Contains(issued, "Token (shown once): ") {
		t.Fatal("text issuance is missing the one-time token")
	}
}

func TestAdminWatchdogCLI(t *testing.T) {
	cfg := newAdminTestConfig(t)
	cfg.Watchdog = config.WatchdogConfig{Enabled: new(false), DispatchTimeoutSec: 1}
	store, err := hub.OpenJobStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	const jobID = "1234567890abcdef1234567890abcdef"
	if err := store.Save(protocol.JobRecord{JobResult: protocol.JobResult{JobID: jobID, Status: protocol.Dispatched}, NodeID: "offline-worker",
		CreatedAt: time.Now().Add(-time.Minute), Request: protocol.JobRequest{Kind: protocol.Command}}); err != nil {
		t.Fatal(err)
	}
	cli := startAdminTestCLI(t, cfg)
	status := adminJSON[protocol.WatchdogStatus](t, cli("watchdog", "status", "--json"))
	if status.Enabled || status.Action != protocol.WatchdogActionAlert || status.ScanCount != 0 ||
		len(status.ActiveJobs) != 1 || status.ActiveJobs[0].JobID != jobID ||
		!slices.Contains(status.ActiveJobs[0].Anomalies, protocol.WatchdogDispatchTimeout) {
		t.Fatalf("watchdog status = %+v", status)
	}
	scanned := adminJSON[protocol.WatchdogStatus](t, cli("watchdog", "scan", "--json"))
	if scanned.ScanCount != 1 || scanned.LastScanAt.IsZero() || len(scanned.Alerts) == 0 {
		t.Fatalf("watchdog scan = %+v", scanned)
	}
	var alertID string
	for _, alert := range scanned.Alerts {
		if alert.JobID == jobID && alert.Kind == protocol.WatchdogDispatchTimeout {
			alertID = alert.AlertID
		}
	}
	if alertID == "" {
		t.Fatalf("missing dispatch timeout alert in %+v", scanned.Alerts)
	}
	ack := adminJSON[protocol.WatchdogAlert](t, cli("watchdog", "ack", "--id", alertID, "--json"))
	if !ack.Acknowledged || ack.AlertID != alertID || ack.ActionTaken != protocol.WatchdogActionAlert {
		t.Fatalf("watchdog ack = %+v", ack)
	}
	text := string(cli("watchdog", "status"))
	for _, fragment := range []string{"Enabled: false", "Scans: 1", "Active jobs: 1", jobID, alertID, "dispatch_timeout"} {
		if !strings.Contains(text, fragment) {
			t.Errorf("watchdog status missing %q: %s", fragment, text)
		}
	}
	retry := adminJSON[protocol.WatchdogAlert](t, cli("watchdog", "ack", "--id", alertID, "--action", "retry", "--json"))
	if !retry.Acknowledged || !strings.Contains(retry.Detail, "retry parameters are unavailable") {
		t.Fatalf("watchdog retry = %+v", retry)
	}
}

func TestAdminRouterCLI(t *testing.T) {
	cfg := newAdminTestConfig(t)
	const ref = "github:owner/repo#42 +?&"
	thread := protocol.ThreadSubscription{ThreadRef: ref, Status: protocol.ThreadPaused, Repo: "owner/repo",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	state, err := json.Marshal(struct {
		Threads map[string]protocol.ThreadSubscription `json:"threads"`
	}{Threads: map[string]protocol.ThreadSubscription{ref: thread}})
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(cfg.DataDir, "router")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "threads.json"), state, 0o600); err != nil {
		t.Fatal(err)
	}
	cli := startAdminTestCLI(t, cfg)
	status := adminJSON[protocol.RouterStatus](t, cli("router", "status", "--json"))
	if !status.Enabled || status.TotalThreads != 1 || status.ActiveThreads != 0 {
		t.Fatalf("router status = %+v", status)
	}
	threads := adminJSON[[]protocol.ThreadSubscription](t, cli("router", "threads", "--status", "paused", "--json"))
	if len(threads) != 1 || threads[0].ThreadRef != ref || threads[0].Status != protocol.ThreadPaused {
		t.Fatalf("router paused threads = %+v", threads)
	}
	changed := adminJSON[protocol.ThreadSubscription](t, cli("router", "thread-state", "--ref", ref, "--status", "active", "--json"))
	if changed.ThreadRef != ref || changed.Status != protocol.ThreadActive {
		t.Fatalf("router thread state = %+v", changed)
	}
	if threads := adminJSON[[]protocol.ThreadSubscription](t, cli("router", "threads", "--status", "paused", "--json")); len(threads) != 0 {
		t.Fatalf("router paused threads after change = %+v", threads)
	}
	emit := func() protocol.TriggerRecord {
		return adminJSON[protocol.TriggerRecord](t, cli("router", "emit", "--source", "github", "--event", "issue_comment",
			"--repo", "owner/repo", "--ref", ref, "--subject", "Review it", "--body", "line one\nline two", "--sender", "operator",
			"--dedupe-key", "fixture-42", "--json"))
	}
	record := emit()
	if record.Decision != protocol.DecisionDroppedFast || record.TriggerID == "" || record.Event.ThreadRef != ref ||
		record.Event.Source != "github" || record.Event.EventType != "issue_comment" || record.Event.Repo != "owner/repo" ||
		record.Event.Subject != "Review it" || record.Event.Body != "line one\nline two" ||
		record.Event.Sender != "operator" || record.Event.DedupeKey != "fixture-42" {
		t.Fatalf("router emit = %+v", record)
	}
	duplicate := emit()
	if duplicate.Decision != protocol.DecisionDeduped {
		t.Fatalf("duplicate trigger = %+v", duplicate)
	}
	triggers := adminJSON[[]protocol.TriggerRecord](t, cli("router", "triggers", "--limit", "1", "--json"))
	if len(triggers) != 1 || triggers[0].TriggerID != duplicate.TriggerID {
		t.Fatalf("router triggers = %+v", triggers)
	}
	detail := adminJSON[protocol.ThreadDetail](t, cli("router", "thread", "--ref", ref, "--json"))
	if detail.ThreadRef != ref || detail.Status != protocol.ThreadActive || len(detail.Triggers) != 2 {
		t.Fatalf("router thread detail = %+v", detail)
	}
	cli("router", "thread-state", "--ref", ref, "--status", "closed")
	text := string(cli("router", "emit", "--source", "custom", "--event", "manual", "--ref", ref))
	if !strings.Contains(text, "Decision: paused") || !strings.Contains(text, ref) {
		t.Fatalf("router emit text = %q", text)
	}
}

func TestAdminTLSConnectionPrecedence(t *testing.T) {
	cfg := newAdminTestConfig(t)
	mesh := newAdminTestHub(t, cfg)
	server := httptest.NewTLSServer(mesh)
	t.Cleanup(server.Close)
	caPath := filepath.Join(t.TempDir(), "admin-ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caPath, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.HubURL, cfg.TLSCA = "wss"+strings.TrimPrefix(server.URL, "https")+"/ws/worker", caPath
	validConfig := opsConfig(t, cfg)
	badCfg := cfg
	badCfg.HubURL, badCfg.Token, badCfg.TLSCA = "invalid", "wrong-token", caPath+".missing"
	badConfig := opsConfig(t, badCfg)
	for _, test := range []struct {
		name, configPath string
		env, flags       []string
	}{
		{name: "config", configPath: validConfig},
		{name: "env", configPath: badConfig,
			env: []string{"BANYAN_HUB_URL=" + cfg.HubURL, "BANYAN_TOKEN=" + cfg.Token, "BANYAN_TLS_CA=" + cfg.TLSCA}},
		{name: "flags", configPath: badConfig,
			env:   []string{"BANYAN_HUB_URL=" + badCfg.HubURL, "BANYAN_TOKEN=" + badCfg.Token, "BANYAN_TLS_CA=" + badCfg.TLSCA},
			flags: []string{"--hub-url", cfg.HubURL, "--token", cfg.Token, "--tls-ca", cfg.TLSCA}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"token", "list", "--json", "--config", test.configPath}, test.flags...)
			if tokens := adminJSON[[]hub.TokenInfo](t, opsCLI(t, "", test.env, 0, args...)); tokens == nil || len(tokens) != 0 {
				t.Fatalf("empty token list = %+v", tokens)
			}
		})
	}
}

func TestAdminRejectsCrossOriginRedirect(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	opsCLI(t, t.TempDir(), nil, 1, "router", "emit", "--source", "custom", "--event", "manual",
		"--hub-url", server.URL, "--token", "admin-redirect-fixture", "--json")
	if hits.Load() != 0 {
		t.Fatal("CLI followed a cross-origin redirect")
	}
}

func TestAdminHelpAndFlagValidation(t *testing.T) {
	for _, command := range []struct {
		name    string
		actions []string
		run     func(context.Context, []string, io.Writer, io.Writer) error
	}{
		{"token", []string{"list", "issue", "revoke"}, runToken},
		{"watchdog", []string{"status", "scan", "ack"}, runWatchdog},
		{"router", []string{"status", "threads", "thread", "thread-state", "triggers", "emit"}, runRouter},
	} {
		help := string(opsCLI(t, "", nil, 0, command.name, "--help"))
		for _, action := range command.actions {
			if !strings.Contains(help, action) {
				t.Errorf("%s help missing %q", command.name, action)
			}
			var output bytes.Buffer
			err := command.run(t.Context(), []string{action, "--help"}, io.Discard, &output)
			if !errors.Is(err, flag.ErrHelp) || !strings.Contains(output.String(), "-json") || !strings.Contains(output.String(), "-tls-ca") {
				t.Errorf("%s %s help = %s (%v)", command.name, action, &output, err)
			}
		}
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"token", "issue"}, "--node-id is required"},
		{[]string{"watchdog", "ack", "--action", "cancel"}, "--id is required"},
		{[]string{"watchdog", "ack", "--id", "alert", "--action", "delete"}, "--action must be empty, cancel, or retry"},
		{[]string{"router", "thread"}, "--ref is required"},
		{[]string{"router", "thread-state", "--ref", "test"}, "--status must be active, paused, or closed"},
		{[]string{"router", "threads", "--status", "unknown"}, "--status must be active, paused, or closed"},
		{[]string{"router", "triggers", "--limit", "0"}, "must be a positive integer"},
		{[]string{"router", "emit", "--source", "custom"}, "--source and --event are required"},
	} {
		output, err := cliProcess(t, test.args).CombinedOutput()
		if err == nil || !bytes.Contains(output, []byte(test.want)) {
			t.Errorf("%v output = %s (%v), want %q", test.args, output, err, test.want)
		}
	}
}

func newAdminTestConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "admin-cli-fixture", t.TempDir()
	cfg.Watchdog.Enabled = new(false)
	return cfg
}

func newAdminTestHub(t *testing.T, cfg config.Config) *hub.Hub {
	t.Helper()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	return mesh
}

func startAdminTestCLI(t *testing.T, cfg config.Config) func(...string) []byte {
	t.Helper()
	server := httptest.NewServer(newAdminTestHub(t, cfg))
	t.Cleanup(server.Close)
	cfg.HubURL = server.URL
	configPath := opsConfig(t, cfg)
	return func(args ...string) []byte {
		t.Helper()
		return opsCLI(t, "", nil, 0, append(args, "--config", configPath)...)
	}
}

func adminJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("decode CLI JSON: %v", err)
	}
	return value
}
