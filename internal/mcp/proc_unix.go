//go:build !windows

package mcp

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcess runs the server in its own process group so closing it
// kills everything it started, not just the top process.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
}
