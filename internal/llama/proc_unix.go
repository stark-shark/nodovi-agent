//go:build !windows

package llama

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcess runs llama-server in its own process group; stopping the
// agent asks it to exit (SIGTERM) and kills it if it hasn't within 10 s.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second
}
