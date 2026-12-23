//go:build !windows

package procutil

import (
	"os/exec"
	"syscall"
)

func HideConsole(*exec.Cmd) {}

func Command(name string, args ...string) (*exec.Cmd, error) {
	return exec.Command(name, args...), nil
}

func start(cmd *exec.Cmd) (func(), func() uint64, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }, nil, nil
}
