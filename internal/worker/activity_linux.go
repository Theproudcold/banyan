package worker

import (
	"os"
	"strconv"
	"strings"
)

func readProcStat(pid string) (pgrp int, ticks uint64, ok bool) {
	data, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return 0, 0, false
	}
	s := string(data)
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(s[end+1:])
	if len(fields) < 13 {
		return 0, 0, false
	}
	pgrp, err = strconv.Atoi(fields[2])
	if err != nil {
		return 0, 0, false
	}
	u, _ := strconv.ParseUint(fields[11], 10, 64)
	k, _ := strconv.ParseUint(fields[12], 10, 64)
	ticks = u + k
	if len(fields) >= 15 {
		cu, _ := strconv.ParseUint(fields[13], 10, 64)
		cs, _ := strconv.ParseUint(fields[14], 10, 64)
		ticks += cu + cs
	}
	return pgrp, ticks, true
}

func processCPU(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		_, ticks, _ := readProcStat(strconv.Itoa(pid))
		return ticks
	}
	var total uint64
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, convErr := strconv.Atoi(entry.Name()); convErr != nil {
			continue
		}
		if pgrp, ticks, ok := readProcStat(entry.Name()); ok && pgrp == pid {
			total += ticks
			found = true
		}
	}
	if !found {
		_, ticks, _ := readProcStat(strconv.Itoa(pid))
		return ticks
	}
	return total
}
