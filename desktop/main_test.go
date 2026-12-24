package main

import (
	"strings"
	"testing"

	"banyan/internal/config"
)

func TestBuildMCPServerBridgeConfigAndOverride(t *testing.T) {
	noEnv := func(string) string { return "" }

	// Invalid HubPin without env override must fail via bridge.Configure (proves mcp.NewWithConfig is used).
	bad := config.Config{
		HubURL:  "https://hub.example",
		Token:   "tok",
		HubPin:  "not-a-pin",
		DataDir: t.TempDir(),
	}
	if _, err := buildMCPServer(bad, noEnv); err == nil {
		t.Fatal("expected bridge.Configure error for invalid HubPin")
	}

	// Valid 64-hex HubPin succeeds.
	validPin := strings.Repeat("a", 64)
	okCfg := bad
	okCfg.HubPin = validPin
	if _, err := buildMCPServer(okCfg, noEnv); err != nil {
		t.Fatalf("valid HubPin rejected: %v", err)
	}

	// Overriding HubURL via BANYAN_HUB_URL clears HubPin/BridgeAddr/BridgeRegions.
	override := bad
	override.BridgeAddr = "relay.example:8443"
	override.BridgeRegions = []config.BridgeRegion{{Name: "east", Addr: "east.example:8443"}}
	env := func(key string) string {
		if key == "BANYAN_HUB_URL" {
			return "http://127.0.0.1:7788"
		}
		return ""
	}
	if _, err := buildMCPServer(override, env); err != nil {
		t.Fatalf("BANYAN_HUB_URL override should clear invalid HubPin and bridge fields: %v", err)
	}
}
