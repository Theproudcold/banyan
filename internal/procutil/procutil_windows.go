//go:build windows

package procutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	createJob      = kernel32.NewProc("CreateJobObjectW")
	setJobInfo     = kernel32.NewProc("SetInformationJobObject")
	queryJobInfo   = kernel32.NewProc("QueryInformationJobObject")
	assignJob      = kernel32.NewProc("AssignProcessToJobObject")
	createSnapshot = kernel32.NewProc("CreateToolhelp32Snapshot")
	threadFirst    = kernel32.NewProc("Thread32First")
	threadNext     = kernel32.NewProc("Thread32Next")
	openThread     = kernel32.NewProc("OpenThread")
	resumeThread   = kernel32.NewProc("ResumeThread")
)

func Command(name string, args ...string) (*exec.Cmd, error) {
	full, err := exec.LookPath(name)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(full))
	if ext != ".cmd" && ext != ".bat" {
		cmd := exec.Command(full, args...)
		if strings.EqualFold(filepath.Base(full), "cmd.exe") && len(args) == 4 &&
			args[0] == "/d" && args[1] == "/s" && args[2] == "/c" &&
			filepath.IsAbs(args[3]) && !strings.ContainsAny(args[3], "\"\r\n") {
			scriptExt := strings.ToLower(filepath.Ext(args[3]))
			if scriptExt == ".cmd" || scriptExt == ".bat" {
				// /s strips the outer quote pair after /c. Keep the inner pair around the path.
				cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + full + `" /d /s /c ""` + args[3] + `""`}
			}
		}
		return cmd, nil
	}
	shell := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	var parts []string
	for _, value := range append([]string{full}, args...) {
		if strings.ContainsAny(value, "\"%\r\n") {
			return nil, fmt.Errorf("batch launcher arguments cannot contain quotes, percent signs or newlines")
		}
		parts = append(parts, `"`+value+`"`)
	}
	cmd := exec.Command(shell)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + shell + `" /d /s /v:off /c "` + strings.Join(parts, " ") + `"`}
	return cmd, nil
}

type jobLimits struct {
	processTime, jobTime int64
	flags                uint32
	minWorkingSet        uintptr
	maxWorkingSet        uintptr
	activeLimit          uint32
	affinity             uintptr
	priority, scheduling uint32
}

type extendedJobLimits struct {
	basic                    jobLimits
	ioCounters               [6]uint64
	processMemory, jobMemory uintptr
	peakProcess, peakJob     uintptr
}

type jobBasicAccounting struct {
	totalUserTime, totalKernelTime                 int64
	thisPeriodTotalUserTime, thisPeriodTotalKernel int64
	totalPageFaultCount, totalProcesses            uint32
	activeProcesses, totalTerminatedProcesses      uint32
}

func start(cmd *exec.Cmd) (func(), func() uint64, error) {
	const (
		jobObjectBasicAccountingInformation = 1
		jobObjectExtendedLimitInformation   = 9
		killOnClose                         = 0x2000
		processSetQuota                     = 0x0100
		processTerminate                    = 0x0001
		createSuspended                     = 0x0004
	)
	job, _, err := createJob.Call(0, 0)
	if job == 0 {
		return nil, nil, err
	}
	var jobMu sync.Mutex
	closed := false
	closeJob := func() {
		jobMu.Lock()
		defer jobMu.Unlock()
		if !closed {
			closed = true
			_ = syscall.CloseHandle(syscall.Handle(job))
		}
	}
	cpuTime := func() uint64 {
		jobMu.Lock()
		defer jobMu.Unlock()
		if closed {
			return 0
		}
		var info jobBasicAccounting
		ok, _, _ := queryJobInfo.Call(job, jobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
		if ok == 0 {
			return 0
		}
		return uint64(info.totalUserTime) + uint64(info.totalKernelTime)
	}
	limits := extendedJobLimits{basic: jobLimits{flags: killOnClose}}
	ok, _, err := setJobInfo.Call(job, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
	if ok == 0 {
		closeJob()
		return nil, nil, err
	}
	HideConsole(cmd)
	// A launcher can spawn a child immediately. Assign the suspended process to
	// the job before allowing its primary thread to run.
	cmd.SysProcAttr.CreationFlags |= createSuspended
	if err := cmd.Start(); err != nil {
		closeJob()
		return nil, nil, err
	}
	child, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
	if err == nil {
		ok, _, err = assignJob.Call(job, uintptr(child))
		_ = syscall.CloseHandle(child)
		if ok != 0 {
			err = resumePrimaryThread(uint32(cmd.Process.Pid))
			if err == nil {
				return closeJob, cpuTime, nil
			}
		}
	}
	closeJob()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return nil, nil, fmt.Errorf("start command inside Windows job object: %w", err)
}

// HideConsole prevents console programs from opening a new window.
func HideConsole(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= 0x08000000 // CREATE_NO_WINDOW
}

type threadEntry struct {
	size, usage, id, ownerPID uint32
	basePriority, delta       int32
	flags                     uint32
}

func resumePrimaryThread(pid uint32) error {
	const (
		snapshotThreads     = 0x00000004
		threadSuspendResume = 0x0002
	)
	snapshot, _, err := createSnapshot.Call(snapshotThreads, 0)
	if syscall.Handle(snapshot) == syscall.InvalidHandle {
		return err
	}
	defer syscall.CloseHandle(syscall.Handle(snapshot))
	entry := threadEntry{size: uint32(unsafe.Sizeof(threadEntry{}))}
	ok, _, err := threadFirst.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
	for ok != 0 {
		if entry.ownerPID == pid {
			thread, _, openErr := openThread.Call(threadSuspendResume, 0, uintptr(entry.id))
			if thread == 0 {
				return openErr
			}
			previous, _, resumeErr := resumeThread.Call(thread)
			_ = syscall.CloseHandle(syscall.Handle(thread))
			if uint32(previous) == ^uint32(0) {
				return resumeErr
			}
			if uint32(previous) > 0 {
				return nil
			}
			// previous == 0 means an already-running thread (e.g. AV/EDR injected); keep looking.
		}
		entry.size = uint32(unsafe.Sizeof(entry))
		ok, _, err = threadNext.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
	}
	return fmt.Errorf("find primary thread for process %d: %w", pid, err)
}
