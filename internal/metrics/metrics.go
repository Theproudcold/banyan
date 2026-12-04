// Package metrics samples machine load and interactive desktop availability.
package metrics

import (
	"sync"

	"lanmesh/internal/protocol"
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
	total, idle := cpuTimes()
	if total > c.total && idle >= c.idle && idle-c.idle <= total-c.total {
		metrics.CPUPercent = 100 * float64((total-c.total)-(idle-c.idle)) / float64(total-c.total)
	}
	if total > 0 {
		c.total, c.idle = total, idle
	}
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
