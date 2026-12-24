package worker

import (
	"context"
	"net"
	"strconv"
	"time"

	"banyan/internal/protocol"
)

func localReady(ctx context.Context, port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

func (w *Worker) observeProcess(id string, pid int) func() {
	return w.observeProcessWithCPU(id, pid, nil)
}

func (w *Worker) observeProcessWithCPU(id string, pid int, cpu func() uint64) func() {
	w.mu.Lock()
	job, ok := w.active[id]
	if !ok {
		w.mu.Unlock()
		return func() {}
	}
	job.activity = protocol.ProcessActivity{Running: true}
	w.active[id] = job
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	sampleCPU := func() uint64 {
		if cpu != nil {
			if total := cpu(); total > 0 {
				return total
			}
		}
		return processCPU(pid)
	}
	go func() {
		defer close(done)
		update := func(a protocol.ProcessActivity) {
			w.mu.Lock()
			current, exists := w.active[id]
			if exists {
				current.activity = a
				w.active[id] = current
			}
			w.mu.Unlock()
		}
		if job.port > 0 {
			update(protocol.ProcessActivity{Running: true, PortReady: localReady(ctx, job.port)})
		}
		delay := time.NewTimer(500 * time.Millisecond)
		select {
		case <-delay.C:
		case <-ctx.Done():
			delay.Stop()
			return
		}
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			update(protocol.ProcessActivity{Running: true, Progress: sampleCPU(), PortReady: localReady(ctx, job.port)})
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
		w.mu.Lock()
		defer w.mu.Unlock()
		if current, ok := w.active[id]; ok {
			current.activity = protocol.ProcessActivity{}
			w.active[id] = current
		}
	}
}
