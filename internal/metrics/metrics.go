// Package metrics samples machine load and interactive desktop availability.
package metrics

import (
	"sync"

	"banyan/internal/protocol"
)

type Collector struct {
	mu    sync.Mutex
	total uint64
	idle  uint64
}

func (c *Collector) Collect() protocol.NodeMetrics {
	c.mu.Lock()
	defer c.mu.Unlock()

	metrics := sampleMemory()
	metrics.CPUPercent = c.sampleCPU()
	metrics.InteractiveDesktopOK, metrics.DesktopWarning = interactiveDesktop()
	return metrics
}

func memoryMetrics(total, free uint64) protocol.NodeMetrics {
	free = min(free, total)
	return protocol.NodeMetrics{
		MemTotalMB: total / (1024 * 1024),
		MemUsedMB:  (total - free) / (1024 * 1024),
		MemFreeMB:  free / (1024 * 1024),
	}
}
