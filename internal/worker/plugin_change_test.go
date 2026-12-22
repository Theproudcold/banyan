package worker

import (
	"banyan/internal/config"
	"banyan/internal/protocol"
	"testing"
)

func TestPluginRegistrationLifecycle(t *testing.T) {
	original := config.Config{Plugins: []config.PluginConfig{{Name: "custom", Command: "cli", Args: []string{"start"}, Env: map[string]string{"PRIVATE": "preserved"}}}}
	change := protocol.PluginChange{Name: "custom", Action: "update", Args: &[]string{}}
	next, err := changePlugin(original, "linux", change)
	if err != nil || len(next.Plugins[0].Args) != 0 || next.Plugins[0].Enabled || next.Plugins[0].Env["PRIVATE"] != "preserved" {
		t.Fatalf("patch: %v", err)
	}
	next.Plugins[0].Env["PRIVATE"] = "different"
	if original.Plugins[0].Env["PRIVATE"] != "preserved" || len(original.Plugins[0].Args) != 1 {
		t.Fatal("changed prior configuration")
	}
	install := protocol.PluginChange{Name: "docker", Action: "install"}
	installed, err := changePlugin(next, "linux", install)
	if err != nil || len(installed.Plugins) != 2 || !installed.Plugins[1].Enabled || installed.Plugins[1].Command != "docker" {
		t.Fatalf("install: %v", err)
	}
	if _, err := changePlugin(installed, "linux", install); err == nil {
		t.Fatal("duplicate plugin accepted")
	}
	removed, err := changePlugin(installed, "linux", protocol.PluginChange{Name: "docker", Action: "uninstall"})
	if err != nil || len(removed.Plugins) != 1 || len(installed.Plugins) != 2 {
		t.Fatalf("uninstall: %v", err)
	}
	for _, p := range config.ListPluginSettings("linux", removed.Plugins) {
		if p.Name == "docker" && (p.Installed || p.Enabled) {
			t.Fatal("preset still registered")
		}
	}
}
