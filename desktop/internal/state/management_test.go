package state

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"banyan/desktop/internal/host"
	"banyan/internal/config"
)

func TestDesktopManagement(t *testing.T) {
	offloadTestHome(t)
	paths := testConfigPaths(t)
	s := New(paths, nil)
	defer s.Close()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	s.Connect(ConnectionInput{Mode: host.Host, NodeName: "测试主机", ListenAddr: "127.0.0.1:0"})
	initial := waitConnected(t, s)
	cfg, err := config.Load(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"GET", "system", "", 200, `"kind":"desktop"`},
		{"POST", "system", `{"action":"upgrade","version":"unverified"}`, 409, ""},
		{"PATCH", "config", `{"watchdog":{"enabled":false},"offload":{"default_strategy":"least_loaded"}}`, 200, `"restart_required":true`},
		{"PATCH", "config", `{"watchdog":{"enabled":true,"action":"bad"}}`, 400, ""},
		{"GET", "config", "", 200, `"enabled":false`},
		{"POST", "system", `{"action":"start_worker"}`, 200, `"accepted":true`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, initial.HubURL+"/api/management/"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.code || !strings.Contains(string(data), tc.want) || strings.Contains(string(data), cfg.Token) {
			t.Fatalf("%s: %d %s", tc.path, resp.StatusCode, data)
		}
	}
	snap := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Runtime.WorkerRunning })
	saved, err := config.Load(paths.Core)
	if err != nil || saved.Watchdog.Enabled == nil || *saved.Watchdog.Enabled || saved.Offload.DefaultStrategy != "least_loaded" || snap.Settings.Offload.DefaultStrategy != "least_loaded" {
		t.Fatalf("settings lost: %v", err)
	}
}
