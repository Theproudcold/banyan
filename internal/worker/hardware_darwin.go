package worker

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

func hardwareUUID() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == `"IOPlatformUUID"` {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}
