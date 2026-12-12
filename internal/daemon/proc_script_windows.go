//go:build windows

package daemon

import "os/exec"

func setScriptProcGroup(_ *exec.Cmd) {}

func killScriptProcGroup(c *exec.Cmd) {
	if c != nil && c.Process != nil {
		_ = c.Process.Kill()
	}
}
