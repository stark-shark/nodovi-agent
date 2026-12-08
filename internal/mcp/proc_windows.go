//go:build windows

package mcp

import (
	"os/exec"
	"time"
)

func configureProcess(cmd *exec.Cmd) {
	cmd.WaitDelay = 5 * time.Second // CommandContext kills the process on cancel
}
