//go:build windows

package harness

import (
	"os/exec"
	"time"
)

func configureProcess(cmd *exec.Cmd) {
	cmd.WaitDelay = 5 * time.Second // CommandContext kills the process on cancel
}
