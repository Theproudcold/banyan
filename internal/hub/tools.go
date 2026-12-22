package hub

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"banyan/internal/protocol"
)

var toolSpec = regexp.MustCompile(`^([a-z0-9][a-z0-9_.+-]{0,63})(?:(>=|=)([0-9]{1,9}(?:\.[0-9]{1,9}){0,3}))?$`)

func toolNumber(s string) [4]int {
	var v [4]int
	for i, field := range strings.SplitN(s, ".", 4) {
		v[i], _ = strconv.Atoi(field)
	}
	return v
}

func missingTool(env *protocol.NodeEnvironment, required []string) string {
	if len(required) > 32 {
		return "too many tool requirements"
	}
	for _, spec := range required {
		m := toolSpec.FindStringSubmatch(strings.ToLower(strings.TrimSpace(spec)))
		if m == nil {
			return "invalid tool requirement (use e.g. go>=1.25)"
		}
		name := m[1]
		if name == "jdk" {
			name = "javac"
		}
		if env == nil || !slices.Contains(env.Tools, name) {
			return "missing tool " + name + " in PATH"
		}
		if m[2] == "" {
			continue
		}
		v := env.ToolVersions[name]
		if v == "" {
			return "version unknown for " + name + "; refresh worker capabilities"
		}
		got, want := toolNumber(v), toolNumber(m[3])
		c := slices.Compare(got[:], want[:])
		if c < 0 || m[2] == "=" && c != 0 {
			return fmt.Sprintf("requires %s (found %s)", spec, v)
		}
	}
	return ""
}
