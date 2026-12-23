package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// A firmware UUID can be missing, duplicated or changed. Only send a digest
// scoped to this Hub, never the raw identifier or a global tracking key.
func hardwareFingerprint(hubPin, uuid string) string {
	value := strings.ReplaceAll(strings.TrimSpace(uuid), "-", "")
	if hubPin == "" || len(value) != 32 {
		return ""
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return ""
	}
	zero, ones := true, true
	for _, b := range raw {
		zero = zero && b == 0
		ones = ones && b == 255
	}
	if zero || ones {
		return ""
	}
	sum := sha256.Sum256([]byte("banyan/hardware/v1\x00" + hubPin + "\x00" + string(raw)))
	return hex.EncodeToString(sum[:])
}
