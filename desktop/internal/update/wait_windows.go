package update

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"banyan/internal/version"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// GUI launches often inherit no proxy environment. Only read the user's
// static HTTPS proxy for release traffic. Never change the Hub transport.
func systemProxy(noProxy string) (string, string) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return "", noProxy
	}
	defer key.Close()
	if enabled, _, _ := key.GetIntegerValue("ProxyEnable"); enabled == 0 {
		return "", noProxy
	}
	server, _, _ := key.GetStringValue("ProxyServer")
	except, _, _ := key.GetStringValue("ProxyOverride")
	noProxy += "," + strings.ReplaceAll(except, ";", ",")
	if !strings.Contains(server, "=") {
		return strings.TrimSpace(server), noProxy
	}
	for _, part := range strings.Split(server, ";") {
		scheme, value, ok := strings.Cut(part, "=")
		if ok && strings.EqualFold(strings.TrimSpace(scheme), "https") {
			return strings.TrimSpace(value), noProxy
		}
	}
	return "", noProxy
}

// The Inno installation and portable build contain the same binary. Only
// update Apps & Features when the running file is the registered installation.
func recordInstalledVersion(exe string) {
	if !Stable(version.Version) || !strings.EqualFold(filepath.Base(exe), "Banyan.exe") {
		return
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\Banyan.Desktop_is1`, registry.QUERY_VALUE|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return
	}
	defer key.Close()
	location, _, err := key.GetStringValue("InstallLocation")
	if err == nil && location != "" && strings.EqualFold(filepath.Clean(location), filepath.Dir(exe)) {
		_ = key.SetStringValue("DisplayVersion", version.Version)
	}
}

func waitParent(pid int, timeout time.Duration) error {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err == nil {
		defer windows.CloseHandle(h)
		result, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
		if err != nil {
			return err
		}
		if result != windows.WAIT_OBJECT_0 {
			return errors.New("等待旧版本退出超时")
		}
	} else if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return err
	}
	if exe, err := os.Executable(); err == nil {
		recordInstalledVersion(exe)
		_ = os.Remove(previous(exe, pid))
	}
	return nil
}
