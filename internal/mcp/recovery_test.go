package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func refusedHub() error {
	return &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7788}, Err: errors.New("connectex: refused")}
}

func TestOfflineHubGuidance(t *testing.T) {
	server, err := New("http://127.0.0.1:7788", "fixture-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.client.Transport = jobWaitTransport(func(*http.Request) (*http.Response, error) {
		return nil, refusedHub()
	})
	if got := server.buildInstructions(t.Context()); !strings.Contains(got, "未获取") || strings.Contains(got, "没有在线副机") {
		t.Errorf("missing offline guidance: %s", got)
	}
	result := server.call(t.Context(), toolInvocation{Name: "router_control", Arguments: []byte(`{"action":"thread","thread_ref":"private-ref"}`)})
	got := result.Content[0].Text
	if !result.IsError || !strings.Contains(got, "本机") || !strings.Contains(got, "127.0.0.1:7788") ||
		!strings.Contains(got, "cluster_status") || strings.Contains(got, "private-ref") || strings.Contains(got, "fixture-secret") {
		t.Errorf("unexpected connection error: %s", got)
	}
}

type recoveryTask struct{ tool, key, list string }

type recoveryCase struct {
	name      string
	waits     int
	wantError bool
}

func TestWaitRecovery(t *testing.T) {
	for _, task := range []recoveryTask{
		{"run_command", "job_id", "jobs"},
		{"run_agent_workflow", "workflow_id", "workflows"},
	} {
		for _, tc := range []recoveryCase{
			{"disconnect", 2, false},
			{"truncated", 2, false},
			{"offline", 2, true},
			{"forbidden", 1, true},
			{"deadline", 1, true},
			{"cancel during backoff", 1, true},
			{"submission failure", 0, true},
		} {
			t.Run(task.tool+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkWaitRecovery(t, task, tc)
				})
			})
		}
	}
}

func checkWaitRecovery(t *testing.T, task recoveryTask, tc recoveryCase) {
	const id = "1234567890abcdef1234567890abcdef"
	path := "/api/" + task.list + "/" + id
	server, err := New("http://127.0.0.1:7788", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var posts, waits, cancels int
	server.client.Transport = jobWaitTransport(func(r *http.Request) (*http.Response, error) {
		status := "running"
		switch {
		case r.Method == "POST" && r.URL.Path == path+"/cancel":
			cancels++
		case r.Method == "POST":
			posts++
			if tc.name == "submission failure" {
				return nil, io.EOF
			}
		case r.Method == "GET" && r.URL.Path == path+"/wait":
			waits++
			if waits > tc.waits {
				t.Fatal("excessive retries")
			}
			if waits == 1 || tc.wantError {
				return tc.interrupt(cancel)
			}
			status = "succeeded"
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		body := fmt.Sprintf(`{%q:%q,"status":%q}`, task.key, id, status)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	start := time.Now()
	result := server.call(ctx, toolInvocation{Name: task.tool, Arguments: []byte("{}")})
	got := result.Content[0].Text
	if posts != 1 || waits != tc.waits || result.IsError != tc.wantError {
		t.Fatalf("posts=%d waits=%d result=%+v", posts, waits, result)
	}
	if tc.waits == 2 && time.Since(start) != 500*time.Millisecond {
		t.Errorf("retry delay = %s", time.Since(start))
	}
	if tc.name == "cancel during backoff" {
		if cancels != 1 || !strings.Contains(got, "context canceled") {
			t.Errorf("cancels=%d error=%s", cancels, got)
		}
	} else if cancels != 0 {
		t.Errorf("unexpected cancellation")
	} else if tc.wantError {
		want := fmt.Sprintf("job_inspect(%s=%q)", task.key, id)
		if waits == 0 {
			want = fmt.Sprintf("job_inspect(list=%q)", task.list)
		}
		if !strings.Contains(got, want) {
			t.Errorf("unexpected recovery guidance: %s", got)
		}
	} else if !strings.Contains(got, "succeeded") {
		t.Errorf("missing final result: %s", got)
	}
}

func (tc recoveryCase) interrupt(cancel context.CancelFunc) (*http.Response, error) {
	switch tc.name {
	case "forbidden":
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	case "deadline":
		return nil, context.DeadlineExceeded
	case "offline":
		return nil, refusedHub()
	case "cancel during backoff":
		time.AfterFunc(time.Millisecond, cancel)
		return nil, io.EOF
	case "truncated":
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":`))}, nil
	case "disconnect":
		return nil, io.EOF
	default:
		panic("unknown recovery case: " + tc.name)
	}
}
