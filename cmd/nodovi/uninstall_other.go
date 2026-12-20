//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func removeFromUserPath(string) error { return nil }

// removeSelf deletes the running program (allowed on macOS and Linux).
func removeSelf(exe string) error { return os.Remove(exe) }

// spawnDetached starts the program in its own session so it outlives this one.
func spawnDetached(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}
