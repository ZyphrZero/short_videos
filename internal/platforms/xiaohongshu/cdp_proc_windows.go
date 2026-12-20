//go:build windows

package xiaohongshu

import (
	"context"
	"encoding/binary"
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processSetQuota                   = 0x0100
	processTerminate                  = 0x0001
)

var (
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW   = modKernel32.NewProc("CreateJobObjectW")
	procSetInfoJobObject   = modKernel32.NewProc("SetInformationJobObject")
	procAssignProcToJobObj = modKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject = modKernel32.NewProc("TerminateJobObject")
)

type jobObjectBasicLimitInfo struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInfo struct {
	BasicLimitInformation jobObjectBasicLimitInfo
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type cdpProcHandle struct {
	pid int
	job syscall.Handle
	cmd *exec.Cmd
}

func configureCDPProcessAttrs(_ *exec.Cmd) {}

func createKillOnCloseJobObject() (syscall.Handle, error) {
	r1, _, err := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return 0, fmt.Errorf("CreateJobObjectW failed: %w", err)
	}
	job := syscall.Handle(r1)

	var setOK uintptr
	var setErr error
	if unsafe.Sizeof(uintptr(0)) == 4 {
		// On 32-bit Windows MSVC aligns LARGE_INTEGER/IO_COUNTERS to 8 bytes (struct size = 112),
		// with LimitFlags at byte offset 16.
		var raw32 [112]byte
		binary.LittleEndian.PutUint32(raw32[16:20], jobObjectLimitKillOnJobClose)
		setOK, _, setErr = procSetInfoJobObject.Call(
			uintptr(job),
			uintptr(jobObjectExtendedLimitInformation),
			uintptr(unsafe.Pointer(&raw32[0])),
			uintptr(len(raw32)),
		)
	} else {
		var info jobObjectExtendedLimitInfo
		info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
		setOK, _, setErr = procSetInfoJobObject.Call(
			uintptr(job),
			uintptr(jobObjectExtendedLimitInformation),
			uintptr(unsafe.Pointer(&info)),
			unsafe.Sizeof(info),
		)
	}
	if setOK == 0 {
		_ = syscall.CloseHandle(job)
		return 0, fmt.Errorf("SetInformationJobObject failed: %w", setErr)
	}
	return job, nil
}

func attachCDPProcessTree(cmd *exec.Cmd) *cdpProcHandle {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	h := &cdpProcHandle{
		pid: cmd.Process.Pid,
		cmd: cmd,
	}
	job, err := createKillOnCloseJobObject()
	if err != nil || job == 0 {
		return h
	}
	procHandle, openErr := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(h.pid))
	if openErr != nil {
		_ = syscall.CloseHandle(job)
		return h
	}
	r1, _, _ := procAssignProcToJobObj.Call(uintptr(job), uintptr(procHandle))
	_ = syscall.CloseHandle(procHandle)
	if r1 == 0 {
		_ = syscall.CloseHandle(job)
		return h
	}
	h.job = job
	return h
}

func (h *cdpProcHandle) KillTree() {
	if h == nil {
		return
	}
	if h.job != 0 {
		_, _, _ = procTerminateJobObject.Call(uintptr(h.job), 1)
		_ = syscall.CloseHandle(h.job)
		h.job = 0
		return
	}
	if h.pid > 0 {
		killCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = exec.CommandContext(killCtx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(h.pid)).Run()
		cancel()
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
}

func (h *cdpProcHandle) Release() {
	if h == nil {
		return
	}
	if h.job != 0 {
		// Ensure no stray child processes remain in the Job Object before releasing the handle.
		_, _, _ = procTerminateJobObject.Call(uintptr(h.job), 1)
		_ = syscall.CloseHandle(h.job)
		h.job = 0
	}
}

func (h *cdpProcHandle) hasProcessTreeGuard() bool {
	return h != nil && h.job != 0
}
