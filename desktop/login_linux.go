package main

import (
	"os"
	"path/filepath"
)

func loginSetter(configPath string) func(bool) error {
	return loginFileSetter(configPath, func() (string, error) {
		dir := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(dir) {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(home, ".config")
		}
		return filepath.Join(dir, "autostart", "banyan.desktop"), nil
	}, desktopEntryContents)
}
