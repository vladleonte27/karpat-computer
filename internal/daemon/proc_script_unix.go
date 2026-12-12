//go:build !windows

package daemon

import (
	"os/exec"
	"syscall"
	"time"
)

// setScriptProcGroup puts a script in its own process group so a timeout kills
// everything it spawned, not just the interpreter.
func setScriptProcGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killScriptProcGroup(c *exec.Cmd) {
	if c == nil || c.Process == nil {
		return
	}
	pid := c.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.AfterFunc(1500*time.Millisecond, func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	})
}
