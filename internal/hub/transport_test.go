package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"banyan/internal/protocol"
	"banyan/internal/worker"
	"banyan/internal/ws"
)

func TestBinaryTransferOverWebSocket(t *testing.T) {
	h, s, cfg := newFetchHub(t)
	cfg.HubURL, cfg.NodeID = s.URL, "binary-worker"
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	w, err := worker.New(cfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	waitUntil(t, "registration", func() bool { return h.IsNodeOnline(cfg.NodeID) })
	blob := bytes.Repeat([]byte{255, 1, 2, 0}, 256<<10)
	encoded := base64.StdEncoding.EncodeToString(blob)
	request := protocol.TransferRequest{TargetDir: ".", Files: []protocol.TransferFile{{Path: "binary.dat", Encoding: "base64", Data: encoded}}}
	var job protocol.JobRecord
	apiRequest(t, s, cfg.Token, http.MethodPost, "/api/jobs/transfer", request, http.StatusAccepted, &job)
	waitUntil(t, "transfer", func() bool { record, ok := h.store.Get(job.JobID); return ok && record.Terminal() })
	if record, _ := h.store.Get(job.JobID); record.Status != protocol.Succeeded {
		t.Fatal(record.Summary)
	}
	var result protocol.FetchFilesResponse
	apiRequest(t, s, cfg.Token, http.MethodPost, fetchRoute, protocol.FetchFilesRequest{SourceDir: ".", Mode: "read", Path: "binary.dat", Raw: true}, http.StatusOK, &result)
	if result.Data != encoded {
		t.Fatalf("round trip returned %d bytes", len(result.Data))
	}
	n := h.Status().Nodes[0]
	if n.TransportStats == nil || n.TransportStats.SentChunks < 4 || n.ChunkSize != protocol.DefaultChunkSize {
		t.Fatalf("transfer stats: %+v", n.TransportStats)
	}
}

func TestIncompatibleAndLegacyRegistrations(t *testing.T) {
	h, s, cfg := newFetchHub(t)
	c := dialTokenWorker(t, s, cfg.Token)
	n := protocol.NodeInfo{NodeID: "future", Role: protocol.Runner, Negotiation: protocol.Negotiation{ProtocolVersion: 2, MinProtocolVersion: 2}}
	sendTestWorker(t, c, protocol.Register, "", n.NodeID, n)
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	_, err := c.ReadText()
	var ce *ws.CloseError
	if !errors.As(err, &ce) || ce.Code != ws.CloseIncompatible || h.IsNodeOnline(n.NodeID) {
		t.Fatalf("bad negotiation: %v", err)
	}
	n.Negotiation = protocol.Negotiation{}
	old := dialTokenWorker(t, s, cfg.Token)
	sendTestWorker(t, old, protocol.Register, "", n.NodeID, n)
	ack, err := readEnvelope(old)
	if err != nil || ack.Type != protocol.RegisterAck || bytes.Contains(ack.Payload, []byte("features")) {
		t.Fatalf("legacy ack: %s %v", ack.Payload, err)
	}
}

func TestReplayOnlyUnacknowledgedInOrder(t *testing.T) {
	h, s, cfg := newFetchHub(t)
	n := protocol.NodeInfo{NodeID: "runner", Role: protocol.Runner}
	h.mu.Lock()
	h.store.mu.Lock()
	for i, status := range []string{protocol.Dispatched, protocol.Dispatched, protocol.Running, protocol.Cancelling, protocol.Dispatched} {
		id := fmt.Sprintf("%032x", i+1)
		job := protocol.JobRecord{NodeID: n.NodeID, CreatedAt: time.Unix(int64(20-i), 0), JobResult: protocol.JobResult{JobID: id}, Request: protocol.JobRequest{JobID: id, Kind: protocol.Command, Command: "test"}}
		job.Status = status
		h.store.jobs[id] = storedJob{JobRecord: job}
		h.trackInflight(job)
		if i == 4 {
			h.pendingDispatch[id] = job
		}
	}
	h.store.mu.Unlock()
	h.mu.Unlock()
	c := dialTokenWorker(t, s, cfg.Token)
	sendTestWorker(t, c, protocol.Register, "", n.NodeID, n)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	ack, err := readEnvelope(c)
	var state protocol.PauseState
	if err != nil || ack.Type != protocol.RegisterAck || json.Unmarshal(ack.Payload, &state) != nil || !slices.Equal(state.CancelJobs, []string{fmt.Sprintf("%032x", 4)}) {
		t.Fatalf("ack: %v %+v", err, state)
	}
	for _, i := range []int{2, 1} {
		msg, err := readEnvelope(c)
		if err != nil || msg.Type != protocol.DispatchJob || msg.RequestID != fmt.Sprintf("%032x", i) {
			t.Fatalf("replay: %+v %v", msg, err)
		}
	}
	sendTestWorker(t, c, protocol.Heartbeat, "", n.NodeID, protocol.NodeMetrics{})
	if next, err := readEnvelope(c); err != nil || next.Type != protocol.Heartbeat {
		t.Fatalf("extra replay: %v %v", next.Type, err)
	}
}

func TestResumeReadAcrossReconnect(t *testing.T) {
	h, s, cfg := newFetchHub(t)
	n := protocol.NodeInfo{NodeID: "resume-reader", Role: protocol.Runner, Negotiation: protocol.Offer()}
	c, _ := registerTestWorker(t, s, cfg.Token, n)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	body := bytes.Repeat([]byte("!"), protocol.DefaultChunkSize+1024)
	payload, _ := json.Marshal(string(body))
	go func() {
		msg, err := h.callWorker(ctx, n.NodeID, protocol.FetchFiles, protocol.FetchFilesResult, nil)
		if err == nil && !bytes.Equal(msg.Payload, payload) {
			err = errors.New("unexpected resumed body")
		}
		done <- err
	}()
	req, err := readEnvelope(c)
	if err != nil {
		t.Fatal(err)
	}
	reply := protocol.Envelope{NodeID: n.NodeID, RequestID: req.RequestID, Type: protocol.FetchFilesResult, Payload: payload}
	raw, _ := json.Marshal(reply)
	hash := sha256.Sum256(raw)
	frame := func(kind byte, off int) []byte {
		return binary.BigEndian.AppendUint32(append([]byte{kind}, hash[:]...), uint32(off))
	}
	start := binary.BigEndian.AppendUint64(frame(1, len(raw)), uint64(time.Now().UnixNano()))
	exchange := func(data []byte, offset int) {
		t.Helper()
		if err := c.WriteBinary(data); err != nil {
			t.Fatal(err)
		}
		ack, bin, err := c.ReadPacket()
		if err != nil || !bin || !bytes.Equal(ack, frame(3, offset)) {
			t.Fatalf("ack for %d: %v, %x", offset, err, ack)
		}
	}
	exchange(start, 0)
	exchange(append(frame(2, 0), raw[:n.ChunkSize]...), n.ChunkSize)
	_ = c.Close()
	waitUntil(t, "partial transfer detached", func() bool { return !h.IsNodeOnline(n.NodeID) })
	c, _ = registerTestWorker(t, s, cfg.Token, n)
	retry, err := readEnvelope(c)
	if err != nil || retry.RequestID != req.RequestID {
		t.Fatalf("missing retry: %v", err)
	}
	exchange(start, n.ChunkSize)
	exchange(append(frame(2, n.ChunkSize), raw[n.ChunkSize:]...), len(raw))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func BenchmarkRegistrationActiveJobs(b *testing.B) {
	for _, history := range []int{1000, 100000} {
		b.Run(fmt.Sprint(history), func(b *testing.B) {
			store := JobStore{jobs: make(map[string]storedJob, history+4)}
			ids := map[string]bool{}
			for i := range history + 4 {
				id := fmt.Sprintf("%032x", i)
				job := protocol.JobRecord{NodeID: "node", JobResult: protocol.JobResult{JobID: id, Status: protocol.Succeeded}}
				if i < 4 {
					job.Status = protocol.Dispatched
					ids[id] = false
				}
				store.jobs[id] = storedJob{JobRecord: job}
			}
			b.ReportAllocs()
			for b.Loop() {
				jobs := store.activeFor("node", ids)
				slices.SortFunc(jobs, compareJobs)
				if len(jobs) != 4 {
					b.Fatal(len(jobs))
				}
			}
		})
	}
}
