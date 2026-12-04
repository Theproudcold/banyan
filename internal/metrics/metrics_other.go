//go:build !windows && !linux && !darwin

package metrics

import "banyan/internal/protocol"

func sampleMemory() protocol.NodeMetrics {
	return protocol.NodeMetrics{}
}

func (*Collector) sampleCPU() float64 {
	return 0
}

func interactiveDesktop() (bool, string) {
	return false, "interactive desktop detection is unsupported on this OS"
}
