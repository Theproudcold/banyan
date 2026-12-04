package procutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCancellationKillsGrandchild(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_ = listener.SetDeadline(time.Now().Add(10 * time.Second))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := Command(exe, "-test.run=^TestTreeHelper$")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "PROCUTIL_TREE_MODE=parent", "PROCUTIL_TREE_ADDR="+listener.Addr().String())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cmd) }()
	grandchild, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer grandchild.Close()
	cancel()
	_ = grandchild.SetReadDeadline(time.Now().Add(5 * time.Second))
	// Windows may reset the connection when the job object kills the child.
	if n, err := grandchild.Read(make([]byte, 1)); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("grandchild socket remained open after cancellation: read %d bytes, error %v", n, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("managed command did not exit")
	}
}

func TestTreeHelper(t *testing.T) {
	switch os.Getenv("PROCUTIL_TREE_MODE") {
	case "parent":
		child := exec.Command(os.Args[0], "-test.run=^TestTreeHelper$")
		child.Env = append(os.Environ(), "PROCUTIL_TREE_MODE=grandchild")
		if err := child.Run(); err != nil {
			os.Exit(3)
		}
	case "grandchild":
		conn, err := net.Dial("tcp", os.Getenv("PROCUTIL_TREE_ADDR"))
		if err != nil {
			os.Exit(2)
		}
		// Closing the fixture socket also cleans up the child if the assertion fails.
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	}
}

func TestWindowsBatchScripts(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows batch scripts")
	}
	for _, ext := range []string{".cmd", ".bat"} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runner with spaces"+ext)
			if err := os.WriteFile(path, []byte("@echo off\r\necho %1\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd, err := Command(path, "argument with spaces")
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			cmd.Stdout = &output
			if err := Run(t.Context(), cmd); err != nil || strings.TrimSpace(output.String()) != `"argument with spaces"` {
				t.Fatalf("batch output %q, error %v", output.String(), err)
			}
		})
	}
}
