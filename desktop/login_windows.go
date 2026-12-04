package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func loginSetter(configPath string) func(bool) error {
	return func(enable bool) error {
		// The Windows Run key takes a normal command line, including a custom
		// --config path. Runs outside the UI thread.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		const key = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
		reg := filepath.Join(os.Getenv("SystemRoot"), "System32", "reg.exe")
		args := []string{"delete", key, "/v", "Banyan", "/f"}
		if enable {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			command := syscall.EscapeArg(exe) + " --login --config " + syscall.EscapeArg(configPath)
			args = []string{"add", key, "/v", "Banyan", "/t", "REG_SZ", "/d", command, "/f"}
		}
		cmd := exec.CommandContext(ctx, reg, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if err := cmd.Run(); err != nil {
			if !enable && ctx.Err() == nil {
				query := exec.CommandContext(ctx, reg, "query", key, "/v", "Banyan")
				query.SysProcAttr = cmd.SysProcAttr
				if err := query.Run(); ctx.Err() == nil {
					var exit *exec.ExitError
					if errors.As(err, &exit) && exit.ExitCode() == 1 {
						return nil // The entry was already absent.
					}
				}
			}
			return err
		}
		return nil
	}
}
