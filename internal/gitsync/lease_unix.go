//go:build !windows

package gitsync

import (
	"errors"
	"os"
	"syscall"
)

func tryLease(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrBusy
	}
	return err
}

func releaseLease(file *os.File) {
	_ = file.Close()
}
