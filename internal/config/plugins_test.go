package config

import (
	"slices"
	"testing"
)

func TestNodePluginPresetsAndMetadata(t *testing.T) {
	for _, goos := range []string{"windows", "linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			presets := PresetPlugins(goos)
			var names []string
			for _, preset := range presets {
				names = append(names, preset.Name)
				if preset.Enabled {
					t.Fatalf("preset %q was enabled", preset.Name)
				}
				if preset.Name == "playwright" && slices.Contains(preset.Args, "msedge") != (goos == "windows") {
					t.Fatalf("Playwright arguments = %v", preset.Args)
				}
			}
			want := []string{"playwright", "chrome-devtools", "mobile-adb", "docker"}
			if goos == "windows" {
				want = slices.Insert(want, 2, "windows-gui")
			}
			if !slices.Equal(names, want) {
				t.Fatalf("presets = %v, want %v", names, want)
			}
		})
	}
	settings := ListPluginSettings("linux", []PluginConfig{
		{Name: "playwright", Enabled: true, Capabilities: []string{"browser:custom"}},
		{Name: "ego-lite", Enabled: true, GUIExclusive: true},
		{Name: "custom", Description: "Custom", Command: "custom-bin"},
	})
	if len(settings) != 6 || !settings[0].Enabled || !slices.Equal(settings[0].Capabilities, []string{"browser:custom"}) ||
		settings[4].Name != "ego-lite" || !settings[4].GUIExclusive || !slices.Equal(settings[4].Tools, []string{"ego-browser"}) ||
		settings[5].Name != "custom" || settings[5].Description != "Custom" || !slices.Equal(settings[5].Tools, []string{"custom-bin"}) {
		t.Fatalf("unexpected plugin settings: %+v", settings)
	}
	settings[0].Tools[0] = "mutated"
	metadata, _ := StandardPluginMetadata("playwright")
	if !slices.Equal(metadata.Tools, []string{"npx"}) {
		t.Fatalf("metadata shared mutable storage: %+v", metadata)
	}
}
