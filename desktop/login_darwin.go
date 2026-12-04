package main

import (
	"os"
	"path/filepath"
)

func loginSetter(configPath string) func(bool) error {
	return loginFileSetter(configPath, func() (string, error) {
		home, err := os.UserHomeDir()
		return filepath.Join(home, "Library", "LaunchAgents", "io.banyan.desktop.plist"), err
	}, launchAgentContents)
}
