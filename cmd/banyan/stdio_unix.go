//go:build unix

package main

import (
	"context"
	"os"
	"syscall"

	"banyan/internal/worker"
)

func runStdioWorker(ctx context.Context, node *worker.Worker) error {
	in, err := pollableStdioFile(os.Stdin)
	if err != nil {
		return err
	}
	out, err := pollableStdioFile(os.Stdout)
	if err != nil {
		_ = in.Close()
		return err
	}
	return node.RunStdio(ctx, in, out)
}

func pollableStdioFile(file *os.File) (*os.File, error) {
	// Inherited Unix descriptors are blocking. Let Go's poller interrupt
	// I/O when cancellation or a transport deadline closes the stream.
	syscall.ForkLock.RLock()
	fd, err := syscall.Dup(int(file.Fd()))
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, os.NewSyscallError("dup", err)
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, os.NewSyscallError("setnonblock", err)
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}
