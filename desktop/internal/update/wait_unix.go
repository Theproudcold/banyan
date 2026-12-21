//go:build !windows

package update

import (
	"errors"
	"os"
	"time"
)

func systemProxy(noProxy string) (string, string) { return "", noProxy }

func waitParent(pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for os.Getppid() == pid {
		if time.Now().After(deadline) {
			return errors.New("等待旧版本退出超时")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}
