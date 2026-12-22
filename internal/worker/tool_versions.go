package worker

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"banyan/internal/agent"
	"banyan/internal/protocol"
)

var toolNumber = regexp.MustCompile(`[0-9]+(?:\.[0-9]+){0,3}`)

// Coalesce back-to-back deep probes, including transient failures. A changed
// path or binary invalidates the snapshot even before the next deep scan.
func (w *capabilityWatcher) updateToolVersions(ctx context.Context, env *protocol.NodeEnvironment, deep bool) {
	var fingerprint strings.Builder
	for _, tool := range env.Tools {
		if tool == "codex" || tool == "ego-browser" || tool == "adb" || tool == "npx" || tool == "uvx" {
			continue
		}
		if p, ok := agent.ResolveBin(tool); ok {
			if info, err := os.Stat(p); err == nil {
				fmt.Fprintf(&fingerprint, "%s:%s:%d:%d\n", tool, p, info.Size(), info.ModTime().UnixNano())
			}
		}
	}
	if key := fingerprint.String(); key != w.toolFingerprint {
		w.toolFingerprint = key
		w.toolProbeAt = time.Time{}
		env.ToolVersions = nil
		if !deep && w.current().CapabilityRev != 0 {
			signalDiscovery(w.probeNow)
		}
	}
	if deep && time.Since(w.toolProbeAt) >= 30*time.Second {
		env.ToolVersions = probeVersions(ctx, env.Tools)
		if ctx.Err() == nil {
			w.toolProbeAt = time.Now()
		}
	}
}

// Only probe known tools on deep discovery. Never execute a tool named by a selector.
func probeVersions(parent context.Context, tools []string) map[string]string {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	versions := make(map[string]string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, tool := range tools {
		flag := "--version"
		switch tool {
		case "go":
			flag = "version"
		case "javac", "java":
			flag = "-version"
		case "git", "node", "pnpm", "npm", "python", "python3", "uv", "docker":
		default:
			continue
		}
		wg.Go(func() {
			path, found := agent.ResolveBin(tool)
			if !found {
				return
			}
			output, err := agent.ProbeOutput(ctx, path, []string{flag}, nil, true)
			if err != nil {
				return
			}
			if tool == "go" {
				_, output, _ = strings.Cut(output, "go version go")
			}
			if v := toolNumber.FindString(output); v != "" {
				mu.Lock()
				versions[tool] = v
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return versions
}
