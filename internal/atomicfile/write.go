package atomicfile

import (
	"os"
	"path/filepath"
)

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
	return os.Rename(file.Name(), path)
}
