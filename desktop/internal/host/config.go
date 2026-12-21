package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"banyan/internal/config"
)

type Mode string

const (
	Host    Mode = "host"
	Worker  Mode = "worker"
	Control Mode = "control"
)

type ThemeMode string

const (
	ThemeSystem ThemeMode = "system"
	ThemeLight  ThemeMode = "light"
	ThemeDark   ThemeMode = "dark"
)

func NormalizeTheme(mode ThemeMode) ThemeMode {
	switch mode {
	case ThemeLight, ThemeDark:
		return mode
	default:
		return ThemeSystem
	}
}

type DesktopConfig struct {
	SchemaVersion     int          `json:"schema_version"`
	Mode              Mode         `json:"mode"`
	Onboarded         bool         `json:"onboarded"`
	CloseToTray       bool         `json:"close_to_tray"`
	DisableAutoUpdate bool         `json:"disable_auto_update,omitempty"`
	LocalWorker       bool         `json:"local_worker"`
	StartOnLogin      bool         `json:"start_on_login"`
	StartMinimized    bool         `json:"start_minimized"`
	Theme             ThemeMode    `json:"theme,omitempty"`
	Window            WindowBounds `json:"window"`
}

type Paths struct {
	Core, Desktop   string
	ExistingConfigs []string
	AllowEnv        bool
}

func ConfigPaths(override string) (Paths, error) {
	allowEnv := override == ""
	if allowEnv {
		dir, err := os.UserConfigDir()
		if err != nil {
			return Paths{}, fmt.Errorf("无法定位用户配置目录：%w", err)
		}
		override = filepath.Join(dir, "Banyan", "banyan.json")
	}
	path, err := filepath.Abs(override)
	if err != nil {
		return Paths{}, fmt.Errorf("配置文件路径无效：%w", err)
	}
	desktop := filepath.Join(filepath.Dir(path), "desktop.json")
	if strings.EqualFold(filepath.Base(path), "desktop.json") {
		return Paths{}, errors.New("内核配置与 desktop.json 必须使用不同文件")
	}
	paths := Paths{Core: path, Desktop: desktop, AllowEnv: allowEnv}
	if allowEnv {
		known := []string{path, desktop}
		add := func(candidate string) {
			if !slices.ContainsFunc(known, func(other string) bool { return sameConfigPath(candidate, other) }) {
				known = append(known, candidate)
				paths.ExistingConfigs = append(paths.ExistingConfigs, candidate)
			}
		}
		if home, err := os.UserHomeDir(); err == nil {
			add(filepath.Join(home, ".banyan", "banyan.json"))
		}
		if cwd, err := os.Getwd(); err == nil {
			add(filepath.Join(cwd, "banyan.json"))
		}
		if exe, err := os.Executable(); err == nil {
			add(filepath.Join(filepath.Dir(exe), "banyan.json"))
		}
	}
	return paths, nil
}

func (p Paths) DesktopExists() bool {
	_, err := os.Stat(p.Desktop)
	return err == nil
}

func (p Paths) CandidateConfigs() []string {
	var candidates []string
	for _, path := range append([]string{p.Core}, p.ExistingConfigs...) {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || sameConfigPath(path, p.Desktop) {
			continue
		}
		if !slices.ContainsFunc(candidates, func(other string) bool { return sameConfigPath(path, other) }) {
			candidates = append(candidates, path)
		}
	}
	return candidates
}

func sameConfigPath(a, b string) bool {
	left, leftErr := filepath.Abs(a)
	right, rightErr := filepath.Abs(b)
	if leftErr != nil || rightErr != nil {
		return sameFile(a, b)
	}
	equal := func(x, y string) bool {
		return x == y || runtime.GOOS == "windows" && strings.EqualFold(x, y)
	}
	// A backup or its parent may not exist yet. Compare matching suffixes
	// until the directory identities can be checked, including junctions.
	for {
		if equal(left, right) || sameFile(left, right) {
			return true
		}
		if !equal(filepath.Base(left), filepath.Base(right)) {
			return false
		}
		parentL, parentR := filepath.Dir(left), filepath.Dir(right)
		if parentL == left || parentR == right {
			return false
		}
		left, right = parentL, parentR
	}
}

func sameFile(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}

func (p Paths) Load() (config.Config, DesktopConfig, error) {
	if sameFile(p.Core, p.Desktop) {
		return config.Config{}, DesktopConfig{}, errors.New("内核配置与 desktop.json 指向同一个文件")
	}
	desktop, err := p.LoadDesktop()
	core, coreErr := config.Load(p.Core)
	if errors.Is(coreErr, os.ErrNotExist) {
		core.DataDir = filepath.Join(filepath.Dir(p.Core), "data")
		core.WorkspaceRoot = filepath.Join(filepath.Dir(p.Core), "workspace")
		coreErr = nil
	}
	if coreErr != nil && err == nil {
		err = fmt.Errorf("无法读取内核配置 %s：%w", p.Core, coreErr)
	}
	return core, desktop, err
}

func (p Paths) LoadDesktop() (DesktopConfig, error) {
	defaults := DesktopConfig{SchemaVersion: 1, CloseToTray: true, LocalWorker: true, Theme: ThemeSystem}
	desktop := defaults
	raw, err := os.ReadFile(p.Desktop)
	if errors.Is(err, os.ErrNotExist) {
		return desktop, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &desktop)
		if err == nil && (desktop.SchemaVersion != 1 ||
			desktop.Onboarded && desktop.Mode != Host && desktop.Mode != Worker && desktop.Mode != Control) {
			err = errors.New("配置版本或本机角色无效")
		}
	}
	if err != nil {
		return defaults, fmt.Errorf("无法读取桌面配置 %s：%w", p.Desktop, err)
	}
	desktop.Theme = NormalizeTheme(desktop.Theme)
	return desktop, nil
}

func (p Paths) SaveCore(core config.Config) error {
	return saveJSON(p.Core, core)
}

func (p Paths) SaveDesktop(desktop DesktopConfig) error {
	if sameFile(p.Core, p.Desktop) {
		return errors.New("内核配置与 desktop.json 指向同一个文件")
	}
	return saveJSON(p.Desktop, desktop)
}

// SaveLoginEntry 在启用时原子替换用户登录项，禁用时移除它。
func SaveLoginEntry(path string, data []byte) error {
	if data != nil {
		return replaceFile(path, data)
	}
	if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Save stages the new desktop preferences before updating the core config,
// and restores the previous core bytes if the final rename fails.
func (p Paths) Save(core config.Config, desktop DesktopConfig) error {
	if sameFile(p.Core, p.Desktop) {
		return errors.New("内核配置与 desktop.json 指向同一个文件")
	}
	old, err := os.ReadFile(p.Core)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("无法备份原内核配置：%w", err)
	}
	existed := err == nil
	raw, err := json.MarshalIndent(desktop, "", "  ")
	if err != nil {
		return err
	}
	temp, err := stage(p.Desktop, append(raw, '\n'))
	if err != nil {
		return fmt.Errorf("无法保存桌面配置：%w", err)
	}
	defer os.Remove(temp)
	if err := p.SaveCore(core); err != nil {
		return err
	}
	if err := os.Rename(temp, p.Desktop); err != nil {
		var restoreErr error
		if existed {
			restoreErr = replaceFile(p.Core, old)
		} else {
			restoreErr = os.Remove(p.Core)
		}
		return errors.Join(fmt.Errorf("无法保存桌面配置：%w", err), restoreErr)
	}
	return nil
}

func saveJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err == nil {
		err = replaceFile(path, append(raw, '\n'))
	}
	if err != nil {
		return fmt.Errorf("无法保存配置 %s：%w", path, err)
	}
	return nil
}

func replaceFile(path string, raw []byte) error {
	temp, err := stage(path, raw)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return os.Rename(temp, path)
}

func stage(path string, raw []byte) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".banyan-*.tmp")
	if err != nil {
		return "", err
	}
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}
