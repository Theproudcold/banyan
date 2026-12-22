package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPIdleAndVersion(t *testing.T) {
	t.Setenv("BANYAN_MCP_IDLE_TIMEOUT", "100ms")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"version":"different","nodes":[]}`) }))
	defer hub.Close()
	var diag bytes.Buffer
	s, err := New(hub.URL, "test", &diag)
	if err != nil {
		t.Fatal(err)
	}
	s.nodeSummary(context.Background())
	if !strings.Contains(diag.String(), "版本不一致") {
		t.Fatal(diag.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, out := io.Pipe()
	defer in.Close()
	defer out.Close()
	if err = s.Serve(ctx, in, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestToolVersionRouting(t *testing.T) {
	var args routedArgs
	if err := decodeArgs([]byte(`{"require_tools":["go>=1.26"]}`), &args); err != nil {
		t.Fatal(err)
	}
	if names := args.selector("").RequireTools; len(names) != 1 || names[0] != "go>=1.26" {
		t.Fatal(names)
	}
}
