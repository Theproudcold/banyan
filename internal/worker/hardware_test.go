package worker

import (
	"strings"
	"testing"
)

func TestHardwareFingerprint(t *testing.T) {
	const uuid = "01234567-890a-bcde-f012-3456789abcde"
	first := hardwareFingerprint("hub1", uuid)
	if len(first) != 64 || first != hardwareFingerprint("hub1", strings.ToUpper(uuid)+"\n") || first == hardwareFingerprint("hub2", uuid) {
		t.Fatal("expected normalized, Hub-specific digest")
	}
	for _, bad := range []string{"", "bad", strings.Repeat("0", 32), strings.Repeat("f", 32)} {
		if hardwareFingerprint("hub1", bad) != "" {
			t.Fatal("accepted missing or invalid hardware identity")
		}
	}
}
