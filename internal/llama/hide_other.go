//go:build !windows

package llama

import "os/exec"

func hideWindow(*exec.Cmd) {}
