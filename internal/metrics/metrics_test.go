package metrics

import (
	"runtime"
	"strings"
	"testing"

	"banyan/internal/protocol"
)

func TestParseDarwinVMStat(t *testing.T) {
	const totalBytes = 64 * 1024 * 1024
	tests := []struct {
		name   string
		output string
		freeMB uint64
	}{
		{
			name: "Apple Silicon 16 KiB pages",
			output: `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:              512.
Pages inactive:          256.
Pages speculative:       128.
Pages purgeable:         128.
Pages wired down:       1024.`,
			freeMB: 16,
		},
		{
			name: "Intel 4 KiB pages",
			output: "Mach Virtual Memory Statistics: (page size of 4096 bytes)\r\n" +
				"Pages free: 256.\r\nPages inactive: 512.\r\nPages speculative: 128\r\nPages purgeable: 128.\r\n",
			freeMB: 4,
		},
		{
			name:   "missing header and fields",
			output: "Pages inactive: 256.",
			freeMB: 1,
		},
		{
			name:   "malformed header and fields",
			output: "page size of unknown bytes\nPages free: invalid.\nPages inactive: -13.\nPages speculative\nPages purgeable: 256.",
			freeMB: 1,
		},
		{
			name:   "zero page size",
			output: "Mach Virtual Memory Statistics: (page size of 0 bytes)\nPages free: 256.",
			freeMB: 1,
		},
		{
			name:   "clamped to physical memory",
			output: "Pages inactive: 10000.\nPages free: 10000.",
			freeMB: 64,
		},
		{
			name:   "page count that would overflow bytes",
			output: "Pages free: 4503599627370496.",
			freeMB: 64,
		},
		{
			name:   "empty output",
			output: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := protocol.NodeMetrics{MemTotalMB: 64, MemUsedMB: 64 - tt.freeMB, MemFreeMB: tt.freeMB}
			if got := parseDarwinVMStat(tt.output, totalBytes); got != want {
				t.Errorf("parseDarwinVMStat() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestParseDarwinCPU(t *testing.T) {
	tests := []struct {
		name   string
		output string
		cores  int
		want   float64
	}{
		{name: "normal load", output: " 12.5\n4.0\n  0.5\n", cores: 1, want: 17},
		{name: "multi-core normalization", output: "150.0\r\n20.0\r\n30.0\r\n", cores: 4, want: 50},
		{name: "upper clamp", output: "175.0\n75.0", cores: 2, want: 100},
		{name: "lower clamp", output: "-5.0\n2.0", cores: 1, want: 0},
		{name: "zero cores", output: "12.5", cores: 0, want: 12.5},
		{name: "negative core count", output: "12.5", cores: -2, want: 12.5},
		{name: "empty output", cores: 8, want: 0},
		{name: "malformed output", output: " %CPU\nNaN\n+Inf\n-Infinity\n12.5 junk\n1e999\n\n", cores: 1, want: 0},
		{name: "mixed output", output: "12.5\ninvalid\nNaN\n7.5\n", cores: 2, want: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseDarwinCPU(tt.output, tt.cores); got != tt.want {
				t.Errorf("parseDarwinCPU() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseDarwinDesktop(t *testing.T) {
	tests := []struct {
		name          string
		manager       string
		sshConnection string
		sshTTY        string
		wantOK        bool
		wantWarning   string
	}{
		{name: "Aqua", manager: "Aqua", wantOK: true},
		{name: "Aqua with whitespace and SSH metadata", manager: " \taQuA\r\n", sshTTY: "/dev/ttys001", wantOK: true},
		{name: "Background", manager: "Background\n", wantWarning: "manager: Background"},
		{name: "System", manager: "System", wantWarning: "manager: System"},
		{name: "unknown session", manager: " \n", wantWarning: "launchctl managername"},
		{name: "SSH connection", sshConnection: "192.0.2.1 50000 192.0.2.2 22", wantWarning: "SSH session"},
		{name: "SSH TTY", manager: "Background", sshTTY: "/dev/ttys001", wantWarning: "SSH session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, warning := parseDarwinDesktop(tt.manager, tt.sshConnection, tt.sshTTY)
			if ok != tt.wantOK {
				t.Errorf("interactive desktop = %t, want %t", ok, tt.wantOK)
			}
			if (tt.wantWarning == "" && warning != "") || !strings.Contains(warning, tt.wantWarning) {
				t.Errorf("desktop warning = %q, want %q", warning, tt.wantWarning)
			}
		})
	}
}

func TestCollectorCollect(t *testing.T) {
	var collector Collector
	for i := range 2 {
		got := collector.Collect()
		if !(got.CPUPercent >= 0 && got.CPUPercent <= 100) {
			t.Errorf("sample %d: CPU percent = %v, want a finite value in [0, 100]", i, got.CPUPercent)
		}
		switch runtime.GOOS {
		case "windows", "linux", "darwin":
			if got.MemTotalMB == 0 {
				t.Errorf("sample %d: total physical memory = 0 MiB", i)
			}
		}
		if combined := got.MemUsedMB + got.MemFreeMB; combined > got.MemTotalMB || got.MemTotalMB-combined > 1 {
			t.Errorf("sample %d: used (%d MiB) and free (%d MiB) are inconsistent with total (%d MiB)", i, got.MemUsedMB, got.MemFreeMB, got.MemTotalMB)
		}
		if got.InteractiveDesktopOK != (got.DesktopWarning == "") {
			t.Errorf("sample %d: interactive desktop = %t, warning = %q", i, got.InteractiveDesktopOK, got.DesktopWarning)
		}
	}
}
