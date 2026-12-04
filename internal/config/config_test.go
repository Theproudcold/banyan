package config

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"banyan/internal/protocol"
)

func TestPresets(t *testing.T) {
	tests := []struct {
		preset, role string
		labels       map[string]string
		selected     []string
		enabled      []string
	}{
		{"workstation", protocol.Workstation, map[string]string{"gui": "protected"}, nil, nil},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, nil, nil},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, []string{"playwright", "mobile-adb", "windows-gui"}, []string{"playwright", "windows-gui", "mobile-adb"}},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, []string{"ego-lite"}, []string{"ego-lite"}},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, nil, nil},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, []string{"docker"}, []string{"docker"}},
	}
	for _, tt := range tests {
		t.Run(tt.preset, func(t *testing.T) {
			cfg, err := GeneratePreset(tt.preset, tt.selected, "http://hub:7788", "secret")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Role != tt.role || !reflect.DeepEqual(cfg.Labels, tt.labels) ||
				!slices.Equal(cfg.Capabilities, []string{"shell", "codex"}) ||
				cfg.HubURL != "http://hub:7788" || cfg.Token != "secret" {
				t.Fatalf("unexpected preset: %+v", cfg)
			}
			var enabled []string
			for _, plugin := range cfg.Plugins {
				if plugin.Enabled {
					enabled = append(enabled, plugin.Name)
				}
				if tt.role == protocol.Runner && !plugin.GUIExclusive {
					t.Errorf("%s must be GUI exclusive", plugin.Name)
				}
				var command string
				var args []string
				switch plugin.Name {
				case "playwright":
					command, args = "npx", []string{"-y", "@playwright/mcp@latest", "--browser", "msedge"}
				case "windows-gui":
					command, args = "uvx", []string{"windows-mcp", "serve", "--transport", "stdio"}
				case "mobile-adb":
					command, args = "npx", []string{"-y", "@mobilenext/mobile-mcp@latest"}
				case "ego-lite":
					command, args = "@self", []string{"plugin", "ego-lite"}
					if !slices.Equal(plugin.Capabilities, []string{"browser", "ego-lite"}) || plugin.TimeoutSec != 120 {
						t.Errorf("unexpected ego-lite capabilities or timeout: %+v", plugin)
					}
				case "docker":
					command, args = "docker", []string{"mcp", "gateway", "run"}
				}
				if command == "" || plugin.Command != command || !slices.Equal(plugin.Args, args) {
					t.Errorf("unexpected plugin command: %+v", plugin)
				}
			}
			if !slices.Equal(enabled, tt.enabled) {
				t.Errorf("enabled plugins = %v, want %v", enabled, tt.enabled)
			}
		})
	}
}

func TestPresetValidationAndRandomToken(t *testing.T) {
	for _, preset := range []string{"workstation", "unknown"} {
		if _, err := GeneratePreset(preset, []string{"playwright"}, "", ""); err == nil {
			t.Fatalf("expected validation error for %q", preset)
		}
	}
	cfg, err := GeneratePreset("workstation", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := hex.DecodeString(cfg.Token)
	if err != nil || len(decoded) != 32 || cfg.Token == GenerateToken() {
		t.Fatal("expected an independently generated 32-byte token")
	}
}

func TestConfigDefaultsAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "banyan.json")
	if err := os.WriteFile(path, []byte(`{"role":"runner","labels":{"group":"lab"},"token":"secret","allowed_transfer_roots":["deliveries","other"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "0.0.0.0:7788" || cfg.DataDir != ".banyan" ||
		cfg.WorkstationMaxCPU != 55 || cfg.WorkstationMinFreeMemMB != 4096 ||
		cfg.HeartbeatIntervalMS != 2000 || cfg.Labels["gui"] != "" ||
		cfg.MaxOutputBytes != 4096 || cfg.MaxImageBytes != 153600 || cfg.UseRTK || cfg.CodexBin != "codex" {
		t.Fatalf("incorrect defaults: %+v", cfg)
	}
	if !slices.Equal(cfg.AllowedTransferRoots, []string{"deliveries", "other"}) {
		t.Fatalf("allowed_transfer_roots = %v", cfg.AllowedTransferRoots)
	}
	newPath := filepath.Join(filepath.Dir(path), "generated.json")
	if err := cfg.SaveNew(newPath); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SaveNew(newPath); !errors.Is(err, os.ErrExist) {
		t.Fatalf("config overwrite = %v", err)
	}
	got, err := Load(newPath)
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("config round trip changed values: %+v, %v", got, err)
	}
}
