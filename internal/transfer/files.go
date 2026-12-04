package transfer

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"strings"
)

// OpenDirectory descends through validated slash-separated path components.
// Each directory is checked and opened relative to its already-open parent.
func OpenDirectory(root *os.Root, name string, create bool) (*os.Root, error) {
	if name == "." {
		return root.OpenRoot(".")
	}
	current := root
	for part := range strings.SplitSeq(name, "/") {
		next, err := openDirectory(current, part, create)
		if current != root {
			current.Close()
		}
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

func openDirectory(root *os.Root, name string, create bool) (*os.Root, error) {
	info, err := root.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err = root.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q: %w", name, ErrNotRegular)
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err == nil {
		var current fs.FileInfo
		current, err = root.Lstat(name)
		if err == nil && (!current.IsDir() || !os.SameFile(info, current) || !os.SameFile(info, opened)) {
			err = fmt.Errorf("%q changed while opening", name)
		}
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// WriteFile stages a regular file beside its destination and renames it into place.
func WriteFile(root *os.Root, name string, source io.Reader, mode fs.FileMode) error {
	dir, err := OpenDirectory(root, path.Dir(name), true)
	if err != nil {
		return err
	}
	defer dir.Close()
	base := path.Base(name)
	if _, err := LstatFile(dir, base); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	temp := ".banyan-transfer-" + rand.Text()
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dir.Remove(temp)
	_, err = io.Copy(file, source)
	if err == nil && runtime.GOOS != "windows" {
		err = file.Chmod(mode)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if _, err := LstatFile(dir, base); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return dir.Rename(temp, base)
}
