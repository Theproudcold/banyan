package worker

import "testing"

func TestFirmwareUUID(t *testing.T) {
	data := []byte{0, 3, 1, 0, 0, 0, 0, 0, 0, 4, 0, 0, 'x', 0, 0, 1, 24, 0, 0, 0, 0, 0, 0}
	for i := range 16 {
		data = append(data, byte(i))
	}
	if firmwareUUID(data) != "030201000504070608090a0b0c0d0e0f" {
		t.Fatal("incorrect UUID byte order")
	}
	for i := range len(data) {
		if firmwareUUID(data[:i]) != "" {
			t.Fatal("accepted truncated table")
		}
	}
}
