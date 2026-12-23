package worker

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

func TestProcessObservation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	if !localReady(context.Background(), port) {
		t.Fatal("service port not ready")
	}
	w := &Worker{active: map[string]activeJob{"a": {port: port}}, collect: func() protocol.NodeMetrics { return protocol.NodeMetrics{} }}
	stop := w.observeProcess("a", 0)
	deadline := time.Now().Add(3 * time.Second)
	for {
		sample := w.sample()
		if sample.Activity != nil && (*sample.Activity)["a"].PortReady {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("missing service activity")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	if w.sample().Activity != nil {
		t.Fatal("stale health after process exit")
	}
}

func TestJobObjectCPUTime(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows Job Object test")
	}
	cmd, err := procutil.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$x=0; for($i=0; $i -lt 200000; $i++){$x+=$i}; Start-Sleep -Milliseconds 100")
	if err != nil {
		t.Fatal(err)
	}
	p, err := procutil.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	// After Wait/Kill closes the Job handle, CPUTime must return 0 without panicking.
	if got := p.CPUTime(); got != 0 {
		t.Fatalf("expected 0 CPU time after close, got %d", got)
	}

	cmd2, err := procutil.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$s = Start-Process powershell.exe -PassThru -NoNewWindow -ArgumentList '-NoProfile','-NonInteractive','-Command','1..250000 | ForEach-Object { [void]($_ * 3) }; Start-Sleep -Seconds 2'; Start-Sleep -Seconds 2; $s.WaitForExit()")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := procutil.Start(cmd2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p2.Kill()
		_ = p2.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	var cpu uint64
	for time.Now().Before(deadline) {
		cpu = p2.CPUTime()
		if cpu > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if cpu == 0 {
		t.Fatal("expected positive Job Object CPU time for running process tree")
	}
}
