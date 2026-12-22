//go:build !windows && !linux

package worker

func processCPU(pid int) uint64 { return 0 }
