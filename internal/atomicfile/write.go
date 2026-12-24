package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

func retryableRenameErr(err error) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.Errno(5)) || errors.Is(err, syscall.Errno(32))
}

// WritePrivate replaces path with the contents of a private file in the same directory.
func WritePrivate(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".banyan-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	for attempt := range 5 {
		err = os.Rename(file.Name(), path)
		if err == nil || !retryableRenameErr(err) || attempt == 4 {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return err
}
