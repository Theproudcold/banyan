package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

// Install rechecks the cache while staging on the executable's filesystem.
// Only the short commit step needs to block new jobs.
func (p Package) Install(ctx context.Context, configPath string, reserve func() (func(), error)) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	return p.install(ctx, exe, reserve, func() error {
		args := []string{"--update-parent", strconv.Itoa(os.Getpid())}
		if configPath != "" {
			args = append(args, "--config", configPath)
		}
		cmd := exec.Command(exe, args...)
		if err := cmd.Start(); err != nil {
			return err
		}
		_ = cmd.Process.Release()
		return nil
	})
}

func (p Package) install(ctx context.Context, exe string, reserve func() (func(), error), launch func() error) error {
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".banyan-update-")
	if err != nil {
		return fmt.Errorf("无法写入程序目录，请检查权限：%w", err)
	}
	defer os.Remove(dir)
	staged := filepath.Join(dir, "new")
	f, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	err = p.copyVerified(f)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	release, err := reserve()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			release()
		}
	}()
	// On Windows an executing image can be renamed but not overwritten.
	// On Unix a hard link preserves the old image across the atomic rename.
	old := previous(exe, os.Getpid())
	if runtime.GOOS == "windows" {
		if _, err := os.Lstat(old); !os.IsNotExist(err) {
			return errors.New("旧版备份路径已被占用")
		}
		err = os.Rename(exe, old)
	} else {
		err = os.Link(exe, old)
	}
	if err != nil {
		return fmt.Errorf("无法备份当前版本：%w", err)
	}
	if err = os.Rename(staged, exe); err != nil {
		if runtime.GOOS == "windows" {
			return errors.Join(err, os.Rename(old, exe))
		}
		_ = os.Remove(old)
		return err
	}
	if err = launch(); err != nil {
		if runtime.GOOS == "windows" {
			if moveErr := os.Rename(exe, staged); moveErr != nil {
				return errors.Join(err, moveErr)
			}
		}
		return errors.Join(err, os.Rename(old, exe))
	}
	committed = true
	_ = os.Remove(p.path)
	_ = os.Remove(old)
	return nil
}

func previous(exe string, pid int) string { return exe + ".banyan-old-" + strconv.Itoa(pid) }

// Wait for tray, single-instance lock and embedded services to be released.
func WaitForParent(pid int) error {
	if pid <= 0 {
		return errors.New("无效的更新进程")
	}
	return waitParent(pid, 2*time.Minute)
}
