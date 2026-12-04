package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLaunchAgentContents(t *testing.T) {
	exe := `/应用/Banyan & <版本>/"Banyan"`
	config := "/配置/Banyan's \t\r\n设置.json"
	raw, err := launchAgentContents(exe, config)
	if err != nil {
		t.Fatal(err)
	}
	var plist struct {
		XMLName xml.Name  `xml:"plist"`
		Keys    []string  `xml:"dict>key"`
		Label   string    `xml:"dict>string"`
		Args    []string  `xml:"dict>array>string"`
		Run     *struct{} `xml:"dict>true"`
	}
	if err := xml.Unmarshal(raw, &plist); err != nil {
		t.Fatal(err)
	}
	if plist.Label != "io.banyan.desktop" || plist.Run == nil ||
		!slices.Equal(plist.Keys, []string{"Label", "ProgramArguments", "RunAtLoad"}) ||
		!slices.Equal(plist.Args, []string{exe, "--login", "--config", config}) {
		t.Fatalf("unexpected LaunchAgent: %s", raw)
	}
	if _, err := launchAgentContents(exe, "bad\x00path"); err == nil {
		t.Fatal("invalid XML path was accepted")
	}
}

func TestDesktopEntryContents(t *testing.T) {
	exe := `/安装/Banyan 100%/$folder "应用"\bin`
	config := "/配置/`选项`" + "\t\r\n" + `设备=01.json`
	raw, err := desktopEntryContents(exe, config)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Desktop Entry]\nType=Application\nName=Banyan\nTerminal=false\n" +
		`Exec="/安装/Banyan 100%%/\\$folder \\"应用\\"\\\\bin" "--login" "--config" "/配置/\\` + "`选项\\\\`" + `\t\r\n设备=01.json"` + "\n"
	if string(raw) != want {
		t.Fatalf("got %s\nwant %s", raw, want)
	}
	if _, err := desktopEntryContents("/bad=exe", config); err == nil {
		t.Fatal("invalid Desktop Entry executable was accepted")
	}
}

func TestLoginFilesEnableReplaceAndDisable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		render func(string, string) ([]byte, error)
	}{
		{"macOS", filepath.Join("Library", "LaunchAgents", "io.banyan.desktop.plist"), launchAgentContents},
		{"Linux", filepath.Join("autostart", "banyan.desktop"), desktopEntryContents},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.path)
			locate := func() (string, error) { return path, nil }
			first := loginFileSetter("/配置/第一次.json", locate, tc.render)
			if err := first(false); err != nil {
				t.Fatal(err)
			}
			if err := first(true); err != nil {
				t.Fatal(err)
			}
			second := loginFileSetter("/配置/第二次.json", locate, tc.render)
			if err := second(true); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), "第二次.json") || strings.Contains(string(raw), "第一次.json") {
				t.Fatalf("login entry was not replaced: %s, %v", raw, err)
			}
			for range 2 {
				if err := second(false); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("login entry was not removed: %v", err)
			}
		})
	}
}
