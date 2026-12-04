package secretstore

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func openPlatformStore(dataDir string) (Store, error) {
	return newFileStore(dataDir, "ssh_secrets.dpapi", "windows-dpapi", protect, unprotect)
}

func protect(data []byte) ([]byte, error) {
	input := windows.DataBlob{Size: uint32(len(data)), Data: unsafe.SliceData(data)}
	var output windows.DataBlob
	err := windows.CryptProtectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output)
	if err != nil {
		return nil, err
	}
	return copyDPAPIOutput(output), nil
}

func unprotect(data []byte) ([]byte, error) {
	input := windows.DataBlob{Size: uint32(len(data)), Data: unsafe.SliceData(data)}
	var output windows.DataBlob
	err := windows.CryptUnprotectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output)
	if err != nil {
		return nil, err
	}
	return copyDPAPIOutput(output), nil
}

func copyDPAPIOutput(output windows.DataBlob) []byte {
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(output.Data))))
	data := unsafe.Slice(output.Data, output.Size)
	defer clear(data)
	return append([]byte(nil), data...)
}
