//go:build windows || linux

package metrics

func (c *Collector) sampleCPU() float64 {
	var percent float64
	total, idle := cpuTimes()
	if total > c.total && idle >= c.idle && idle-c.idle <= total-c.total {
		percent = 100 * float64((total-c.total)-(idle-c.idle)) / float64(total-c.total)
	}
	if total > 0 {
		c.total, c.idle = total, idle
	}
	return percent
}
