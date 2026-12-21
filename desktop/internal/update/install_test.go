package update

import (
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Run the swap in a disposable copy, including on Windows where the current
// process still maps the old executable until after the new process starts.
func TestReplaceRunningImage(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if parent := os.Getenv("BANYAN_TEST_WAIT_PID"); parent != "" {
		id, err := strconv.Atoi(parent)
		if err != nil {
			t.Fatal(err)
		}
		if err := WaitForParent(id); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe+".ready", []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if cache := os.Getenv("BANYAN_TEST_STAGE"); cache != "" {
		p := Package{path: cache, size: int64(len(image)), sum: sha256.Sum256(image)}
		err := p.install(t.Context(), exe, func() (func(), error) { return func() {}, nil }, func() error {
			next := exec.Command(exe, "-test.run=^TestReplaceRunningImage$")
			next.Env = append(os.Environ(), "BANYAN_TEST_WAIT_PID="+strconv.Itoa(os.Getpid()))
			if err := next.Start(); err != nil {
				return err
			}
			return next.Process.Release()
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	target, cache := filepath.Join(dir, "Banyan Test.exe"), filepath.Join(dir, "cache")
	for _, path := range []string{target, cache} {
		if err := os.WriteFile(path, image, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), target, "-test.run=^TestReplaceRunningImage$")
	cmd.Env = append(os.Environ(), "BANYAN_TEST_STAGE="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, out)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(target + ".ready"); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("replacement never started")
}
