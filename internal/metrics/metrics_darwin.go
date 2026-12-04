//go:build darwin

package metrics

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"banyan/internal/protocol"
)

func sampleMemory() protocol.NodeMetrics {
	total := darwinTotalMemory()
	if total == 0 {
		return protocol.NodeMetrics{}
	}
	output, err := runDarwinCommand("/usr/bin/vm_stat")
	if err != nil {
		return memoryMetrics(total, 0)
	}
	return parseDarwinVMStat(output, total)
}

func darwinTotalMemory() uint64 {
	// Sysctl strips one trailing NUL from the uint64 value, so restore it
	// by copying into a zero-initialized buffer before decoding.
	var buf [8]byte
	value, err := syscall.Sysctl("hw.memsize")
	if err == nil && (len(value) == len(buf) || len(value) == len(buf)-1) {
		copy(buf[:], value)
		if total := binary.NativeEndian.Uint64(buf[:]); total != 0 {
			return total
		}
	}

	output, err := runDarwinCommand("/usr/sbin/sysctl", "-n", "hw.memsize")
	if err != nil {
		return 0
	}
	total, err := strconv.ParseUint(strings.TrimSpace(output), 10, 64)
	if err != nil {
		return 0
	}
	return total
}

func (*Collector) sampleCPU() float64 {
	output, err := runDarwinCommand("/bin/ps", "-A", "-o", "%cpu=")
	if err != nil {
		return 0
	}
	return parseDarwinCPU(output, runtime.NumCPU())
}

func interactiveDesktop() (bool, string) {
	managerName, _ := runDarwinCommand("/bin/launchctl", "managername")
	return parseDarwinDesktop(managerName, os.Getenv("SSH_CONNECTION"), os.Getenv("SSH_TTY"))
}

func runDarwinCommand(path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(output), nil
}
