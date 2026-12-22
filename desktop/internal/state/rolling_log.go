package state

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"

	"banyan/internal/logclean"
)

// RuntimeLogger receives diagnosticWriter's already scrubbed messages. Never
// keep a log file open across writes, so the desktop updater can move it.
func RuntimeLogger(configPath string) *log.Logger {
	sink := &rollingLog{path: filepath.Join(filepath.Dir(configPath), "logs", "runtime.log"), limit: 2 << 20}
	return log.New(io.MultiWriter(os.Stderr, sink), "Banyan: ", log.LstdFlags)
}

type rollingLog struct {
	mu    sync.Mutex
	path  string
	limit int64
}

func (l *rollingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data := []byte(logclean.Redact(string(p)))
	if err := os.MkdirAll(filepath.Dir(l.path), 0700); err != nil {
		return 0, err
	}
	if info, err := os.Stat(l.path); err == nil && info.Size()+int64(len(data)) > l.limit {
		for i := 3; i >= 1; i-- {
			src := l.path
			if i > 1 {
				src = fmt.Sprintf("%s.%d", l.path, i-1)
			}
			if err := os.Rename(src, fmt.Sprintf("%s.%d", l.path, i)); err != nil && !os.IsNotExist(err) {
				return 0, err
			}
		}
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 0, err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return 0, err
	}
	return len(p), closeErr
}
