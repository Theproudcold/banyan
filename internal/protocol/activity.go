package protocol

import "errors"

type WatchOptions struct {
	Workload        string `json:"workload,omitempty"`
	StallTimeoutSec int    `json:"stall_timeout_sec,omitempty"`
	HealthPort      int    `json:"health_port,omitempty"`
}

func (o WatchOptions) Validate() error {
	switch o.Workload {
	case "", "command", "service", "build":
	default:
		return errors.New("workload must be command, build or service")
	}
	if o.StallTimeoutSec < 0 || o.StallTimeoutSec > 86400 {
		return errors.New("stall_timeout_sec must be between 0 and 86400")
	}
	if o.HealthPort < 0 || o.HealthPort > 65535 || o.HealthPort != 0 && o.Workload != "service" {
		return errors.New("health_port requires a service and a valid TCP port")
	}
	return nil
}

type ProcessActivity struct {
	Running   bool   `json:"running"`
	PortReady bool   `json:"port_ready,omitempty"`
	Progress  uint64 `json:"progress,omitempty"`
}
type JobActivity map[string]ProcessActivity
