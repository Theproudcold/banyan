//go:build windows

package gitsync

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	lockFileEx   = kernel32.NewProc("LockFileEx")
	unlockFileEx = kernel32.NewProc("UnlockFileEx")
)

func tryLease(file *os.File) error {
	const (
		lockFailImmediately = 1
		lockExclusive       = 2
		errLockViolation    = syscall.Errno(33)
	)
	var offset syscall.Overlapped
	ok, _, err := lockFileEx.Call(file.Fd(), lockFailImmediately|lockExclusive, 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
	runtime.KeepAlive(file)
	if ok != 0 {
		return nil
	}
	if errors.Is(err, errLockViolation) {
		return ErrBusy
	}
	return err
}

func releaseLease(file *os.File) {
	var offset syscall.Overlapped
	_, _, _ = unlockFileEx.Call(file.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
	_ = file.Close()
}
