package worker

import "golang.org/x/sys/windows"

func processCPU(pid int) uint64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var create, exit, k, u windows.Filetime
	if windows.GetProcessTimes(h, &create, &exit, &k, &u) != nil {
		return 0
	}
	return (uint64(k.HighDateTime)<<32 | uint64(k.LowDateTime)) + (uint64(u.HighDateTime)<<32 | uint64(u.LowDateTime))
}
