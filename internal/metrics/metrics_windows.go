//go:build windows

package metrics

import (
	"os"
	"strings"
	"syscall"
	"unsafe"

	"lanmesh/internal/protocol"
)

var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	user32         = syscall.NewLazyDLL("user32.dll")
	wtsapi32       = syscall.NewLazyDLL("wtsapi32.dll")
	memoryStatus   = kernel32.NewProc("GlobalMemoryStatusEx")
	systemTimes    = kernel32.NewProc("GetSystemTimes")
	processSession = kernel32.NewProc("ProcessIdToSessionId")
	openDesktop    = user32.NewProc("OpenInputDesktop")
	closeDesktop   = user32.NewProc("CloseDesktop")
	objectInfo     = user32.NewProc("GetUserObjectInformationW")
	querySession   = wtsapi32.NewProc("WTSQuerySessionInformationW")
	freeSession    = wtsapi32.NewProc("WTSFreeMemory")
)

type memoryStatusEx struct {
	length, load                   uint32
	totalPhys, availablePhys       uint64
	totalPage, availablePage       uint64
	totalVirtual, availableVirtual uint64
	availableExtendedVirtual       uint64
}

func sampleMemory() protocol.NodeMetrics {
	var status memoryStatusEx
	status.length = uint32(unsafe.Sizeof(status))
	ok, _, _ := memoryStatus.Call(uintptr(unsafe.Pointer(&status)))
	if ok == 0 {
		return protocol.NodeMetrics{}
	}
	return memoryMetrics(status.totalPhys, status.availablePhys)
}

func cpuTimes() (uint64, uint64) {
	var idle, kernel, user uint64
	ok, _, _ := systemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if ok == 0 {
		return 0, 0
	}
	// Windows includes idle time in kernel time.
	return kernel + user, idle
}

func interactiveDesktop() (bool, string) {
	var session uint32
	ok, _, _ := processSession.Call(uintptr(os.Getpid()), uintptr(unsafe.Pointer(&session)))
	if ok == 0 {
		return false, "could not determine the worker's Windows session"
	}
	if session == 0 {
		return false, "worker is running in Windows Session 0"
	}

	const wtsConnectState = 8
	var state *uint32
	var size uint32
	ok, _, _ = querySession.Call(0, uintptr(session), wtsConnectState, uintptr(unsafe.Pointer(&state)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || state == nil {
		return false, "could not verify that the Windows session is active"
	}
	defer freeSession.Call(uintptr(unsafe.Pointer(state)))
	const wtsActive = 0
	if size < 4 || *state != wtsActive {
		return false, "the Windows session is disconnected or inactive"
	}

	const desktopReadObjects = 1
	desktop, _, _ := openDesktop.Call(0, 0, desktopReadObjects)
	if desktop == 0 {
		return false, "cannot open the Windows input desktop (session locked or inaccessible)"
	}
	defer closeDesktop.Call(desktop)
	const uoiName = 2
	var name [256]uint16
	ok, _, _ = objectInfo.Call(desktop, uoiName, uintptr(unsafe.Pointer(&name[0])), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || !strings.EqualFold(syscall.UTF16ToString(name[:]), "Default") {
		return false, "Windows input is on a locked or secure desktop"
	}
	return true, ""
}
