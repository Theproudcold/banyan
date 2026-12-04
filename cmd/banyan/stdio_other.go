//go:build !unix

package main

import (
	"context"
	"os"

	"banyan/internal/worker"
)

func runStdioWorker(ctx context.Context, node *worker.Worker) error {
	return node.RunStdio(ctx, os.Stdin, os.Stdout)
}
