//go:build windows

package douyin

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processTerminate                  = 0x0001
	processSetQuota                   = 0x0100
)

var (
	kernel32DLL                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW        = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObj   = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject      = kernel32DLL.NewProc("TerminateJobObject")
)

type winJobObjectBasicLimitInfo struct {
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

type winIOCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type winJobObjectExtendedLimitInfo struct {
	BasicLimitInformation winJobObjectBasicLimitInfo
	IoInfo                winIOCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type cdpProcessGroup struct {
	mu  sync.Mutex
	job syscall.Handle
}

func prepareCDPCommand(_ *exec.Cmd) {}

func attachCDPProcessTree(cmd *exec.Cmd) *cdpProcessGroup {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	job, _, _ := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return nil
	}
	var info winJobObjectExtendedLimitInfo
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	r1, _, _ := procSetInformationJobObject.Call(
		job,
		uintptr(jobObjectExtendedLimitInformation),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r1 == 0 {
		_ = syscall.CloseHandle(syscall.Handle(job))
		return nil
	}
	procHandle, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = syscall.CloseHandle(syscall.Handle(job))
		return nil
	}
	r2, _, _ := procAssignProcessToJobObj.Call(job, uintptr(procHandle))
	_ = syscall.CloseHandle(procHandle)
	if r2 == 0 {
		_ = syscall.CloseHandle(syscall.Handle(job))
		return nil
	}
	return &cdpProcessGroup{job: syscall.Handle(job)}
}

func (g *cdpProcessGroup) KillTree(cmd *exec.Cmd) {
	killedByJob := false
	if g != nil {
		g.mu.Lock()
		job := g.job
		g.job = 0
		g.mu.Unlock()
		if job != 0 {
			r1, _, _ := procTerminateJobObject.Call(uintptr(job), 1)
			_ = syscall.CloseHandle(job)
			killedByJob = r1 != 0
		}
	}
	if !killedByJob && cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		if pid > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			killCmd := exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
			killCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			_ = killCmd.Run()
			cancel()
		}
		_ = cmd.Process.Kill()
	}
}

func (g *cdpProcessGroup) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	job := g.job
	g.job = 0
	g.mu.Unlock()
	if job != 0 {
		_ = syscall.CloseHandle(job)
	}
}
