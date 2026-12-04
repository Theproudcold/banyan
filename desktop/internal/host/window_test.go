package host

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClampWindowBounds(t *testing.T) {
	primary := WorkArea{X: 0, Y: 40, Width: 1920, Height: 1040}
	secondary := WorkArea{X: -1280, Y: 0, Width: 1280, Height: 720}
	left := WindowBounds{X: -1200, Y: 50, Width: 1000, Height: 650, Maximized: true}
	for _, tc := range []struct {
		name  string
		saved WindowBounds
		areas []WorkArea
		want  WindowBounds
	}{
		{"旧配置", WindowBounds{}, []WorkArea{primary}, WindowBounds{X: 380, Y: 180, Width: 1160, Height: 760}},
		{"副屏负坐标", left, []WorkArea{primary, secondary}, left},
		{"拔掉副屏", left, []WorkArea{primary}, WindowBounds{X: 460, Y: 235, Width: 1000, Height: 650, Maximized: true}},
		{"有效的零坐标", WindowBounds{Width: 1000, Height: 650}, []WorkArea{{Width: 1200, Height: 800}}, WindowBounds{Width: 1000, Height: 650}},
		{"标题栏进入任务栏", WindowBounds{X: 20, Y: 10, Width: 1000, Height: 650}, []WorkArea{primary}, WindowBounds{X: 460, Y: 235, Width: 1000, Height: 650}},
		{"窗口跨越工作区", WindowBounds{X: -250, Y: 50, Width: 1000, Height: 650}, []WorkArea{primary, secondary}, WindowBounds{X: 460, Y: 235, Width: 1000, Height: 650}},
		{"主屏分辨率变小", WindowBounds{X: 100, Y: 100, Width: 3000, Height: 1600}, []WorkArea{primary}, WindowBounds{Y: 40, Width: 1920, Height: 1040}},
		{"工作区小于最小窗口", WindowBounds{}, []WorkArea{{}, {X: 20, Y: 30, Width: 800, Height: 580}}, WindowBounds{X: 20, Y: 30, Width: 900, Height: 620}},
		{"显示器暂不可用", WindowBounds{X: -10, Width: 700, Height: 500}, nil, WindowBounds{X: -10, Width: 900, Height: 620}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampWindowBounds(tc.saved, tc.areas); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWindowBoundsDesktopConfigVersionOne(t *testing.T) {
	paths, err := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Desktop, []byte(`{"schema_version":1,"mode":"control","onboarded":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prefs, err := paths.LoadDesktop()
	if err != nil || !prefs.Onboarded || prefs.Mode != Control || prefs.Window != (WindowBounds{}) || prefs.Theme != ThemeSystem {
		t.Fatalf("old preferences: %+v, %v", prefs, err)
	}
	prefs.Window = WindowBounds{X: -1100, Y: 22, Width: 980, Height: 700, Maximized: true}
	if err := paths.SaveDesktop(prefs); err != nil {
		t.Fatal(err)
	}
	if got, err := paths.LoadDesktop(); err != nil || got != prefs {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	if _, err := os.Stat(paths.Core); !os.IsNotExist(err) {
		t.Fatalf("saving window state created the core config: %v", err)
	}
}

func TestDesktopThemeRoundTrip(t *testing.T) {
	paths, err := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	if prefs, err := paths.LoadDesktop(); err != nil || prefs.Theme != ThemeSystem {
		t.Fatalf("missing config: theme=%q, error=%v", prefs.Theme, err)
	}
	for _, mode := range []ThemeMode{"", "sepia", ThemeSystem, ThemeLight, ThemeDark} {
		if err := paths.SaveDesktop(DesktopConfig{SchemaVersion: 1, Theme: mode}); err != nil {
			t.Fatal(err)
		}
		want := mode
		if mode == "" || mode == "sepia" {
			want = ThemeSystem
		}
		if prefs, err := paths.LoadDesktop(); err != nil || prefs.Theme != want {
			t.Fatalf("saved %q, loaded %q, want %q: %v", mode, prefs.Theme, want, err)
		}
	}
}
