//go:build !windows

package jobs

import (
	"os/exec"
	"syscall"
	"time"
)

func setProcGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcGroup(c *exec.Cmd) {
	if c == nil || c.Process == nil {
		return
	}
	pid := c.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.AfterFunc(1500*time.Millisecond, func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	})
}
