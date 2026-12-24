package hub

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/protocol"
)

func TestSafeRequestLifecycle(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := protocol.JobRecord{JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Dispatched}, Request: protocol.JobRequest{Kind: protocol.Command, Command: "docker", Args: []string{"-e", "POSTGRES_PASSWORD=hidden"}, Stdin: "hidden", Env: map[string]string{"KEY": "hidden"}}}
	path := filepath.Join(dir, "jobs", j.JobID+".json")
	if err = store.Save(j); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("hidden")) || !bytes.Contains(data, []byte("protected_request")) {
		t.Fatal("active request exposed or not recoverable", err)
	}
	store, err = OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	restored, _ := store.Get(j.JobID)
	if restored.Request.Stdin != "hidden" || restored.Request.Args[1] != j.Request.Args[1] {
		t.Fatal("lost replay parameters")
	}
	view := publicJob(restored)
	if view.Request.Stdin != "" || view.Request.Env != nil || strings.Contains(view.Request.Args[1], "hidden") || !strings.Contains(restored.Request.Args[1], "hidden") {
		t.Fatal("unsafe view")
	}
	restored.Status = protocol.Failed
	restored.Summary = "error: command timed out after 3s"
	if err = store.Save(restored); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("hidden")) || bytes.Contains(data, []byte("protected_request")) {
		t.Fatal("secret retained after completion", err)
	}
	if err = store.writeJSON(j.JobID+".json", storedJob{JobRecord: restored}); err != nil {
		t.Fatal(err)
	}
	store, err = OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, apply := range []bool{false, true, false} {
		n, err := store.redactHistory(apply)
		if err != nil || n != []int{1, 1, 0}[i] {
			t.Fatal(i, n, err)
		}
		data, err = os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte("hidden")) != (i == 0) {
			t.Fatal("preview or cleanup failed", err)
		}
	}
}

func TestDeviceLoadAndToolPlacement(t *testing.T) {
	a := protocol.NodeInfo{NodeID: "a", Name: "host", RemoteAddr: "192.168.3.9", OS: "windows", Arch: "amd64", Online: true, Role: protocol.Runner, MaxConcurrentJobs: 1, Metrics: protocol.NodeMetrics{ActiveJobs: 1, GUIBusy: true, InteractiveDesktopOK: true}}
	b := a
	b.NodeID = "b"
	b.Metrics.ActiveJobs = 0
	b.Metrics.GUIBusy = false
	b.MaxConcurrentJobs = 0
	nodes := []protocol.NodeInfo{a, b}
	if _, err := SelectNode(nodes, protocol.ScheduleSelector{TargetNode: "b"}); err == nil {
		t.Fatal("fixed node bypassed device limit")
	}
	nodes[0].MaxConcurrentJobs = 0
	if _, err := selectNode(nodes, protocol.ScheduleSelector{TargetNode: "b"}, true); err == nil {
		t.Fatal("duplicate GUI lease")
	}
	if nodes[1].Metrics.ActiveJobs != 0 {
		t.Fatal("mutated source")
	}
	nodes[0].Env = &protocol.NodeEnvironment{Tools: []string{"go", "javac"}, ToolVersions: map[string]string{"go": "1.26.0", "javac": "21.0.1"}}
	s := protocol.ScheduleSelector{TargetNode: "b", RequireTools: []string{"go>=1.9", "jdk>=17"}}
	if _, err := SelectNode(nodes, s); err == nil || !strings.Contains(err.Error(), "available nodes: a") {
		t.Fatal(err)
	}
	s.TargetNode = ""
	if n, err := SelectNode(nodes, s); err != nil || n.NodeID != "a" {
		t.Fatal(n, err)
	}
	for _, bad := range []string{"go>=1.27", "go=1.20", "go>", "javac>=22", "xyz"} {
		if missingTool(nodes[0].Env, []string{bad}) == "" {
			t.Fatal(bad)
		}
	}
	nodes[1].RemoteAddr = ""
	nodes[0].MaxConcurrentJobs = 1
	if _, err := SelectNode(nodes, protocol.ScheduleSelector{TargetNode: "b"}); err != nil {
		t.Fatal("unrelated registration", err)
	}
}

func TestTaskHealthRows(t *testing.T) {
	store, err := OpenJobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Succeeded}}
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	_, cached := store.healthSnapshot(nil)
	cached[0].Total = 99
	if _, again := store.healthSnapshot(nil); again[0].Total != 1 {
		t.Fatal("cache exposed to callers")
	}
	job.Status = protocol.Failed
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	if _, updated := store.healthSnapshot(nil); updated[0].Failed != 1 {
		t.Fatal("stale cache")
	}
	var jobs []protocol.JobRecord
	for i := 1; i <= 20; i++ {
		j := protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded, DurationMS: int64(i)}}
		if i == 2 {
			j.Status = protocol.Failed
			j.Summary = "command timed out after 3s"
		}
		jobs = append(jobs, j)
	}
	jobs = append(jobs, protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Cancelled}}, protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Running}})
	r := healthRows(jobs)[0]
	if r.Total != 21 || r.Failed != 1 || r.Timeouts != 1 || r.Cancelled != 1 || r.P50MS != 10 || r.P95MS != 19 || r.MainFailure != "timeout" {
		t.Fatal(r)
	}

	// Request.Dir should take priority over Session.Workspace, and nodeAliases should merge duplicate registrations.
	aliasJobs := []protocol.JobRecord{
		{JobResult: protocol.JobResult{Status: protocol.Succeeded, DurationMS: 10}, NodeID: "sub-win", Request: protocol.JobRequest{Dir: `/root/work/kefu-staging`}, Session: &protocol.JobSession{Workspace: `C:\Users\user1\antigravity-acp`}},
		{JobResult: protocol.JobResult{Status: protocol.Succeeded, DurationMS: 20}, NodeID: "DESKTOP-3BT5NOM", Request: protocol.JobRequest{Dir: `/root/work/workspace`}, Session: &protocol.JobSession{Workspace: `E:\work\real-proj`}},
	}
	nodes := map[string]protocol.NodeInfo{
		"sub-win":         {NodeID: "sub-win", Name: "DESKTOP-3BT5NOM", RemoteAddr: "192.168.150.69", OS: "windows", Arch: "amd64", Online: false},
		"DESKTOP-3BT5NOM": {NodeID: "DESKTOP-3BT5NOM", Name: "DESKTOP-3BT5NOM", RemoteAddr: "192.168.150.69", OS: "windows", Arch: "amd64", Online: true},
	}
	aliases := nodeAliasesLocked(nodes)
	rows := healthRowsWithAliases(aliasJobs, aliases)
	var nodeRows []protocol.HealthRow
	projects := map[string]bool{}
	for _, row := range rows {
		if row.Group == "node" {
			nodeRows = append(nodeRows, row)
		}
		if row.Group == "project" {
			projects[row.Name] = true
		}
	}
	if len(nodeRows) != 1 || nodeRows[0].Name != "DESKTOP-3BT5NOM" || nodeRows[0].Total != 2 {
		t.Fatalf("expected merged node row, got %+v (aliases=%v)", nodeRows, aliases)
	}
	if !projects["kefu-staging"] || !projects["real-proj"] {
		t.Fatalf("unexpected projects: %+v", projects)
	}
}

func TestDockerReadySchedulerCheck(t *testing.T) {
	bad := protocol.NodeInfo{
		NodeID: "bad", Online: true, Role: protocol.Runner, Capabilities: []string{"shell", "docker"},
		Env: &protocol.NodeEnvironment{Devices: &protocol.DeviceCapabilities{DockerReady: false, DockerDetail: "docker info timed out"}},
	}
	good := protocol.NodeInfo{
		NodeID: "good", Online: true, Role: protocol.Runner, Capabilities: []string{"shell", "docker"},
		Env: &protocol.NodeEnvironment{Devices: &protocol.DeviceCapabilities{DockerReady: true}},
	}
	sel := protocol.ScheduleSelector{RequireCaps: []string{"docker"}}
	got, err := SelectNode([]protocol.NodeInfo{bad, good}, sel)
	if err != nil || got.NodeID != "good" {
		t.Fatalf("expected good docker node, got %+v err=%v", got, err)
	}
	sel.TargetNode = "bad"
	if _, err := SelectNode([]protocol.NodeInfo{bad, good}, sel); err == nil || !strings.Contains(err.Error(), "docker is unavailable") {
		t.Fatalf("expected docker is unavailable error, got %v", err)
	}
}

func TestWatchdogActivityAndRecovery(t *testing.T) {
	now := time.Now()
	h := &Hub{watchdog: &watchdogState{status: protocol.WatchdogStatus{StallTimeoutSec: 300, RepeatErrorThreshold: 5}}, nodes: map[string]protocol.NodeInfo{"n": {Online: true}}, jobTelemetry: map[string]jobTelemetry{}, inflight: map[string]map[string]bool{"n": {"job": false}}, now: func() time.Time { return now }}
	j := protocol.JobRecord{JobResult: protocol.JobResult{JobID: "job", Status: protocol.Running}, NodeID: "n", StartedAt: now.Add(-time.Hour)}
	check := func(stalled bool) {
		t.Helper()
		health, a := h.watchdogHealth(now, j)
		if (len(a) > 0) != stalled {
			t.Fatal(health, a)
		}
	}
	check(true)
	// Plain commands (empty Workload) should also avoid stalled alerts while CPU progresses.
	h.activityLocked("n", &protocol.JobActivity{"job": {Running: true, Progress: 5}})
	check(false)
	now = now.Add(301 * time.Second)
	check(true)
	j.Request.Workload = "build"
	h.activityLocked("n", &protocol.JobActivity{"job": {Running: true, Progress: 10}})
	check(false)
	now = now.Add(901 * time.Second)
	check(true)
	j.Request.Workload = "service"
	j.Request.HealthPort = 1234
	h.activityLocked("n", &protocol.JobActivity{"job": {Running: true, PortReady: true}})
	check(false)
	h.activityLocked("n", nil)
	check(true)
	j.Request.StallTimeoutSec = 7200
	check(false)
	key := watchdogKey{"job", protocol.WatchdogStalled}
	evicted := watchdogKey{"evicted", protocol.WatchdogStalled}
	cancelled := watchdogKey{"cancelled", protocol.WatchdogStalled}
	h.watchdog.alerts = map[watchdogKey]protocol.WatchdogAlert{
		key:       {JobID: "job"},
		evicted:   {JobID: "evicted"},
		cancelled: {JobID: "cancelled"},
	}
	resolveCleared(h.watchdog, now, nil)
	for _, k := range []watchdogKey{key, evicted, cancelled} {
		if h.watchdog.alerts[k].ResolvedAt.IsZero() || h.watchdog.alerts[k].Acknowledged {
			t.Fatalf("alert %v not resolved properly: %+v", k, h.watchdog.alerts[k])
		}
	}
}

func TestPerNodePluginGUIScheduling(t *testing.T) {
	nodes := []protocol.NodeInfo{
		{
			NodeID: "win-gui", OS: "windows", Role: protocol.Runner, Online: true,
			Plugins: []protocol.PluginSummary{{Name: "chrome-devtools", GUIExclusive: true, Capabilities: []string{"browser", "chrome-devtools"}}},
			Metrics: protocol.NodeMetrics{InteractiveDesktopOK: false},
		},
		{
			NodeID: "linux-headless", OS: "linux", Role: protocol.Server, Online: true,
			Plugins: []protocol.PluginSummary{{Name: "chrome-devtools", GUIExclusive: false, Capabilities: []string{"chrome-devtools"}}},
			Metrics: protocol.NodeMetrics{InteractiveDesktopOK: false},
		},
	}
	got, err := SelectNode(nodes, protocol.ScheduleSelector{RequirePlugin: "chrome-devtools"})
	if err != nil || got.NodeID != "linux-headless" {
		t.Fatalf("auto chrome-devtools = %q, %v; want linux-headless", got.NodeID, err)
	}
	got, err = SelectNode(nodes, protocol.ScheduleSelector{RequirePlugin: "chrome-devtools", TargetNode: "linux-headless"})
	if err != nil || got.NodeID != "linux-headless" {
		t.Fatalf("targeted linux chrome-devtools = %q, %v", got.NodeID, err)
	}
	if _, err := SelectNode(nodes, protocol.ScheduleSelector{RequirePlugin: "chrome-devtools", TargetNode: "win-gui"}); err == nil {
		t.Fatal("windows GUI chrome-devtools should require an interactive desktop")
	}
}
