package worker

import (
	"bytes"
	"encoding/hex"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

func hardwareUUID() string {
	const rsmb = 0x52534d42
	getTable := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemFirmwareTable")
	if getTable.Find() != nil {
		return ""
	}
	size, _, _ := getTable.Call(rsmb, 0, 0, 0)
	if size < 8 || size > 4<<20 {
		return ""
	}
	buf := make([]byte, size)
	n, _, _ := getTable.Call(rsmb, 0, uintptr(unsafe.Pointer(&buf[0])), size)
	if n != size {
		return ""
	}
	return firmwareUUID(buf)
}

// RawSMBIOSData starts with an eight-byte header. Each formatted record is
// followed by a double-NUL-terminated string table.
func firmwareUUID(buf []byte) string {
	if len(buf) < 8 {
		return ""
	}
	for data := buf[8:]; len(data) >= 4 && data[0] != 127; {
		size := int(data[1])
		if size < 4 || size > len(data) {
			return ""
		}
		if data[0] == 1 && size >= 24 {
			id := slices.Clone(data[8:24])
			if buf[1] > 2 || buf[1] == 2 && buf[2] >= 6 {
				slices.Reverse(id[:4])
				slices.Reverse(id[4:6])
				slices.Reverse(id[6:8])
			}
			return hex.EncodeToString(id)
		}
		end := bytes.Index(data[size:], []byte{0, 0})
		if end < 0 {
			return ""
		}
		data = data[size+end+2:]
	}
	return ""
}
