// Package procutil launches commands and manages their descendant processes.
package procutil

import (
	"context"
	"os/exec"
	"sync"
)

type Process struct {
	cmd  *exec.Cmd
	kill func()
	cpu  func() uint64
	once sync.Once
}

// Start attaches the command to a process group or job before it can spawn descendants.
func Start(cmd *exec.Cmd) (*Process, error) {
	kill, cpu, err := start(cmd)
	if err != nil {
		return nil, err
	}
	return &Process{cmd: cmd, kill: kill, cpu: cpu}, nil
}

// PID returns the root process identifier, or 0 if unavailable.
func (p *Process) PID() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// CPUTime returns cumulative CPU time across the managed process tree when supported.
func (p *Process) CPUTime() uint64 {
	if p == nil || p.cpu == nil {
		return 0
	}
	return p.cpu()
}

func (p *Process) Kill() { p.once.Do(p.kill) }

// Wait reaps the command and releases any remaining descendants.
func (p *Process) Wait() error {
	defer p.Kill()
	return p.cmd.Wait()
}

// Run terminates the whole process tree if ctx is cancelled.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	return RunObserved(ctx, cmd, nil)
}

// RunObserved brackets process monitoring with the actual lifetime of the command.
func RunObserved(ctx context.Context, cmd *exec.Cmd, observe func(*Process) func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := Start(cmd)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, p.Kill)
	defer stop()
	if observe != nil {
		defer observe(p)()
	}
	err = p.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
