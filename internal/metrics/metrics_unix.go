//go:build !windows

package metrics

import (
	"bufio"
	"os"
	"strconv"
	"strings"

	"lanmesh/internal/protocol"
)

func sampleMemory() protocol.NodeMetrics {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return protocol.NodeMetrics{}
	}
	defer file.Close()

	values := make(map[string]uint64)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 || fields[2] != "kB" {
			continue
		}
		if value, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			values[strings.TrimSuffix(fields[0], ":")] = value
		}
	}
	free, ok := values["MemAvailable"]
	if !ok {
		free = values["MemFree"] + values["Buffers"] + values["Cached"]
	}
	return memoryMetrics(values["MemTotal"]*1024, free*1024)
}

func cpuTimes() (uint64, uint64) {
	file, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		return 0, 0
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0
	}
	var total, idle uint64
	for i, field := range fields[1:min(len(fields), 9)] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return 0, 0
		}
		total += value
		if i == 3 || i == 4 {
			idle += value
		}
	}
	return total, idle
}

func interactiveDesktop() (bool, string) {
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return true, ""
	}
	return false, "no interactive display (DISPLAY and WAYLAND_DISPLAY are unset)"
}
