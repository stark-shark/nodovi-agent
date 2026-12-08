//go:build !windows

package harness

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcess runs the harness in its own process group so cancelling a
// job kills everything it started, not just the top process.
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
