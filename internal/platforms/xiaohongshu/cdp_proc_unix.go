//go:build !windows

package xiaohongshu

import (
	"os/exec"
	"syscall"
)

type cdpProcHandle struct {
	pid int
	cmd *exec.Cmd
}

func configureCDPProcessAttrs(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachCDPProcessTree(cmd *exec.Cmd) *cdpProcHandle {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return &cdpProcHandle{
		pid: cmd.Process.Pid,
		cmd: cmd,
	}
}

func (h *cdpProcHandle) KillTree() {
	if h == nil {
		return
	}
	if h.pid > 0 {
		if err := syscall.Kill(-h.pid, syscall.SIGKILL); err == nil {
			return
		}
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
}

func (h *cdpProcHandle) Release() {}

func (h *cdpProcHandle) hasProcessTreeGuard() bool {
	return h != nil && h.pid > 0
}
