package metrics

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"banyan/internal/protocol"
)

func parseDarwinVMStat(output string, totalBytes uint64) protocol.NodeMetrics {
	pageSize := uint64(4096)
	pages := make(map[string]uint64, 4)
	for line := range strings.SplitSeq(output, "\n") {
		if _, sizeAndUnit, ok := strings.Cut(line, "page size of "); ok {
			if size, _, ok := strings.Cut(sizeAndUnit, " bytes"); ok {
				if n, err := strconv.ParseUint(size, 10, 64); err == nil && n > 0 {
					pageSize = n
				}
			}
			continue
		}

		name, count, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		switch name {
		case "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable":
			if n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(count), "."), 10, 64); err == nil {
				pages[name] = n
			}
		}
	}

	var availableBytes uint64
	for _, count := range pages {
		if count > (totalBytes-availableBytes)/pageSize {
			return memoryMetrics(totalBytes, totalBytes)
		}
		availableBytes += count * pageSize
	}
	return memoryMetrics(totalBytes, availableBytes)
}

func parseDarwinCPU(output string, numCPU int) float64 {
	var total float64
	for line := range strings.SplitSeq(output, "\n") {
		percent, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
		if err == nil && !math.IsNaN(percent) && !math.IsInf(percent, 0) {
			total += percent
		}
	}
	return min(100, max(0, total/float64(max(numCPU, 1))))
}

func parseDarwinDesktop(managerName, sshConnection, sshTTY string) (bool, string) {
	managerName = strings.TrimSpace(managerName)
	if strings.EqualFold(managerName, "Aqua") {
		return true, ""
	}
	if strings.TrimSpace(sshConnection) != "" || strings.TrimSpace(sshTTY) != "" {
		return false, "macOS SSH session has no Aqua GUI desktop"
	}
	if managerName == "" {
		return false, "could not determine the macOS session type (launchctl managername returned no name)"
	}
	return false, fmt.Sprintf("macOS session is not an Aqua GUI session (manager: %s)", managerName)
}
