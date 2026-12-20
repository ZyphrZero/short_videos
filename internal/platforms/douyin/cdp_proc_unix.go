//go:build !windows

package douyin

import (
	"os/exec"
	"syscall"
)

type cdpProcessGroup struct {
	pgid int
}

func prepareCDPCommand(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachCDPProcessTree(cmd *exec.Cmd) *cdpProcessGroup {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	return &cdpProcessGroup{pgid: cmd.Process.Pid}
}

func (g *cdpProcessGroup) KillTree(cmd *exec.Cmd) {
	if g != nil && g.pgid > 0 {
		_ = syscall.Kill(-g.pgid, syscall.SIGKILL)
		return
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (g *cdpProcessGroup) Close() {}
