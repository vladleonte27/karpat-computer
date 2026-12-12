//go:build windows

package jobs

import "os/exec"

func setProcGroup(_ *exec.Cmd) {}

func killProcGroup(c *exec.Cmd) {
	if c != nil && c.Process != nil {
		_ = c.Process.Kill()
	}
}
