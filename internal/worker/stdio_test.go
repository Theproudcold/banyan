package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/transport"
)

func TestStdioWorkerJobsAndReconnect(t *testing.T) {
	mesh, server, token := newStdioHub(t)
	cfg := stdioWorkerConfig(t)
	first := startStdioWorker(t, mesh, cfg, cfg.NodeID)
	await(t, "stdio worker online", func() bool { return mesh.OnlineNodeCount() == 1 })
	var status hub.Status
	request(t, server, token, http.MethodGet, "/api/status", nil, http.StatusOK, &status)
	if len(status.Nodes) != 1 || status.Nodes[0].NodeID != cfg.NodeID || !status.Nodes[0].Online {
		t.Fatalf("stdio registration: %+v", status.Nodes)
	}
	await(t, "stdio heartbeat", func() bool { return mesh.Status().Nodes[0].LastSeen.After(status.Nodes[0].LastSeen) })

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "finish")
	var job protocol.JobRecord
	request(t, server, token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: executable, Args: []string{"-test.run=^TestStdioJobProcess$"},
		Env:      map[string]string{"BANYAN_STDIO_TEST_GATE": gate},
		Selector: protocol.ScheduleSelector{TargetNode: cfg.NodeID},
	}, http.StatusAccepted, &job)
	streamStdioJob(t, server, token, job.JobID, gate)
	waitJob := func(id string, want string) protocol.JobRecord {
		t.Helper()
		var record protocol.JobRecord
		request(t, server, token, http.MethodGet, "/api/jobs/"+id+"/wait?timeout_sec=10", nil, http.StatusOK, &record)
		if record.Status != want {
			t.Fatalf("job %s = %s (%s), want %s", id, record.Status, record.Summary, want)
		}
		return record
	}
	job = waitJob(job.JobID, protocol.Succeeded)
	var artifact protocol.ReadArtifactResponse
	request(t, server, token, http.MethodGet, "/api/artifacts/"+cfg.NodeID+"/"+job.ArtifactID, nil, http.StatusOK, &artifact)
	if output := strings.Join(artifact.Lines, "\n"); !strings.Contains(output, "stdio live output") ||
		!strings.Contains(output, "stdio job finished") || !strings.Contains(output, "stdio stderr output") {
		t.Fatalf("stdio artifact: %+v", artifact)
	}

	var transfer protocol.JobRecord
	request(t, server, token, http.MethodPost, "/api/jobs/transfer", protocol.TransferRequest{
		TargetDir: cfg.WorkspaceRoot,
		Files:     []protocol.TransferFile{{Path: "transfer.txt", Data: "transferred over stdio"}},
		Selector:  protocol.ScheduleSelector{TargetNode: cfg.NodeID},
	}, http.StatusAccepted, &transfer)
	waitJob(transfer.JobID, protocol.Succeeded)
	if data, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, "transfer.txt")); err != nil || string(data) != "transferred over stdio" {
		t.Fatalf("transferred file = %q, err = %v", data, err)
	}

	startLongJob := func() string {
		var running protocol.JobRecord
		request(t, server, token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
			Command: executable, Args: []string{"-test.run=^TestCancellableJobProcess$"},
			Env:      map[string]string{"BANYAN_TEST_SLEEP": "1"},
			Selector: protocol.ScheduleSelector{TargetNode: cfg.NodeID},
		}, http.StatusAccepted, &running)
		await(t, "job acknowledged as running", func() bool {
			request(t, server, token, http.MethodGet, "/api/jobs/"+running.JobID, nil, http.StatusOK, &running)
			return running.Status == protocol.Running
		})
		return running.JobID
	}
	cancelID := startLongJob()
	request(t, server, token, http.MethodPost, "/api/jobs/"+cancelID+"/cancel", nil, http.StatusOK, nil)
	waitJob(cancelID, protocol.Cancelled)

	orphanID := startLongJob()
	first.cancelHub()
	first.wait(t, nil, context.Canceled)
	if mesh.OnlineNodeCount() != 0 {
		t.Fatal("stdio worker still online after disconnect")
	}
	var orphan protocol.JobRecord
	request(t, server, token, http.MethodGet, "/api/jobs/"+orphanID, nil, http.StatusOK, &orphan)
	if orphan.Status != protocol.Running {
		t.Fatalf("disconnected job = %s, want running until reconciliation", orphan.Status)
	}
	cfg.DataDir = t.TempDir()
	restarted := startStdioWorker(t, mesh, cfg, cfg.NodeID)
	orphan = waitJob(orphanID, protocol.Failed)
	if !strings.Contains(orphan.Summary, "worker restarted") {
		t.Fatalf("job failed without orphan reconciliation: %+v", orphan)
	}
	mesh.Close()
	restarted.wait(t, nil, nil)
	if mesh.OnlineNodeCount() != 0 {
		t.Fatal("stdio worker still online after Hub.Close")
	}
}

func TestStdioWorkerIdentityAndCancellation(t *testing.T) {
	for _, expected := range []string{"", "wrong-node"} {
		t.Run("expected="+expected, func(t *testing.T) {
			mesh, _, _ := newStdioHub(t)
			pair := startStdioWorker(t, mesh, stdioWorkerConfig(t), expected)
			waitStdioExit(t, pair.hubDone, "Hub session")
			if pair.hubErr == nil || mesh.OnlineNodeCount() != 0 {
				t.Fatalf("worker with unexpected ID accepted: %v", pair.hubErr)
			}
		})
	}
	t.Run("cancel worker", func(t *testing.T) {
		mesh, _, _ := newStdioHub(t)
		cfg := stdioWorkerConfig(t)
		pair := startStdioWorker(t, mesh, cfg, cfg.NodeID)
		await(t, "stdio worker online", func() bool { return mesh.OnlineNodeCount() == 1 })
		pair.cancelWorker()
		pair.wait(t, context.Canceled, nil)
		if mesh.OnlineNodeCount() != 0 {
			t.Fatal("stdio worker still online after cancellation")
		}
	})
}

func TestStdioJobProcess(t *testing.T) {
	gate := os.Getenv("BANYAN_STDIO_TEST_GATE")
	if gate == "" {
		return
	}
	fmt.Println("stdio live output")
	fmt.Fprintln(os.Stderr, "stdio stderr output")
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(gate); err == nil {
			fmt.Println("stdio job finished")
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("gate did not open")
}

func streamStdioJob(t *testing.T, server *httptest.Server, token, id, gate string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/jobs/"+id+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("invalid log stream response: %s (%s)", res.Status, res.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(res.Body)
	var live, done bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "stdio live output") && !live {
			live = true
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		done = done || line == "event: done"
	}
	if err := scanner.Err(); err != nil || !live || !done {
		t.Fatalf("stdio log stream live=%t done=%t err=%v", live, done, err)
	}
}

func newStdioHub(t *testing.T) (*hub.Hub, *httptest.Server, string) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "stdio-admin", t.TempDir()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	return mesh, server, cfg.Token
}

func stdioWorkerConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.HubURL = "", ""
	cfg.NodeID, cfg.Role, cfg.HeartbeatIntervalMS = "ssh-worker", protocol.Server, 100
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	return cfg
}

type stdioWorkerPair struct {
	cancelHub, cancelWorker context.CancelFunc
	hubDone, workerDone     chan struct{}
	hubErr, workerErr       error
}

func startStdioWorker(t *testing.T, mesh *hub.Hub, cfg config.Config, expected string) *stdioWorkerPair {
	t.Helper()
	node, err := NewStdio(cfg, WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	hubIn, workerOut := io.Pipe()
	workerIn, hubOut := io.Pipe()
	hubCtx, cancelHub := context.WithCancel(t.Context())
	workerCtx, cancelWorker := context.WithCancel(t.Context())
	pair := &stdioWorkerPair{
		cancelHub: cancelHub, cancelWorker: cancelWorker,
		hubDone: make(chan struct{}), workerDone: make(chan struct{}),
	}
	closeHubStreams := func() error { return errors.Join(hubIn.Close(), hubOut.Close()) }
	go func() {
		defer close(pair.hubDone)
		conn, err := transport.AcceptStdio(hubCtx, hubIn, hubOut, closeHubStreams)
		if err == nil {
			err = mesh.AttachTrustedWorker(hubCtx, conn, expected, "")
		}
		pair.hubErr = err
	}()
	go func() {
		defer close(pair.workerDone)
		pair.workerErr = node.RunStdio(workerCtx, workerIn, workerOut)
	}()
	t.Cleanup(func() {
		cancelHub()
		cancelWorker()
		_ = closeHubStreams()
		waitStdioExit(t, pair.workerDone, "worker session")
		waitStdioExit(t, pair.hubDone, "Hub session")
	})
	return pair
}

func (pair *stdioWorkerPair) wait(t *testing.T, workerErr, hubErr error) {
	t.Helper()
	waitStdioExit(t, pair.workerDone, "worker session")
	waitStdioExit(t, pair.hubDone, "Hub session")
	if !errors.Is(pair.workerErr, workerErr) || !errors.Is(pair.hubErr, hubErr) {
		t.Fatalf("worker returned %v (want %v), Hub returned %v (want %v)",
			pair.workerErr, workerErr, pair.hubErr, hubErr)
	}
}

func waitStdioExit(t *testing.T, done <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not exit", name)
	}
}
