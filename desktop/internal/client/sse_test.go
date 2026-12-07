package client

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"banyan/internal/protocol"
)

func TestStreamEventsTLSAndSSEFraming(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.RequestURI != "/banyan/api/events" || req.Header.Get("Authorization") != "Bearer secret" ||
			req.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("unexpected request: %s %v", req.RequestURI, req.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "\uFEFFevent: ready\r\ndata: {\r\ndata: \"global_paused\":false}\r\n\r\n"+
			": keepalive\r\r"+"event: node.online\rdata: {\"node_id\":\"runner\"}\r\r"+
			"event: ignored\ndata: {}\n")
	}))
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	api, err := NewWithTLS(server.URL+"/banyan", "secret", ca)
	if err != nil {
		t.Fatal(err)
	}
	var events []protocol.ClusterEvent
	err = api.StreamEvents(t.Context(), func(event protocol.ClusterEvent) { events = append(events, event) })
	want := []protocol.ClusterEvent{{Type: "ready"}, {Type: "node.online", NodeID: "runner"}}
	if !errors.Is(err, io.EOF) || !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %+v, error = %v", events, err)
	}
}

func TestStreamJobFrames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/jobs/call/stream" || req.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("unexpected stream job request: %v", req)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: status\ndata: {\"job_id\":\"call\",\"status\":\"dispatched\"}\n\n"+
			"event: future\ndata: ignored\n\n"+
			"event: log\ndata: {\"job_id\":\"call\",\"stream\":\"stderr\",\"chunk\":\"第一行\\n\",\"seq\":7}\n\n"+
			"event: done\ndata: {\"job_id\":\"call\",\"status\":\"succeeded\",\"artifact_id\":\"final\"}\n\n")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer server.Close()
	api, _ := New(server.URL, "secret")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var frames []JobStreamFrame
	err := api.StreamJob(ctx, "call", func(frame JobStreamFrame) { frames = append(frames, frame) })
	if err != nil || len(frames) != 3 || frames[0].Type != "status" || frames[0].Job.Status != protocol.Dispatched ||
		frames[1].Type != "log" || frames[1].Log != (protocol.JobLogPayload{JobID: "call", Stream: "stderr", Chunk: "第一行\n", Seq: 7}) ||
		frames[2].Type != "done" || frames[2].Job.Status != protocol.Succeeded || frames[2].Job.ArtifactID != "final" {
		t.Fatalf("frames = %+v, error = %v", frames, err)
	}
}

func TestStreamCancellationAndHTTPFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: ready\rdata: {}\r\r")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	})
	mux.HandleFunc("GET /api/jobs/{id}/stream", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := New(server.URL, "secret")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := api.StreamEvents(ctx, func(event protocol.ClusterEvent) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stream cancellation = %v", err)
	}
	err = api.StreamJob(t.Context(), "x", func(JobStreamFrame) { t.Error("unexpected stream frame") })
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusForbidden {
		t.Fatalf("stream HTTP error = %v", err)
	}
}
