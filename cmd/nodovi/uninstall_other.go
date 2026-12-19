//go:build !windows

package main

import "os"

func removeFromUserPath(string) error { return nil }

// removeSelf deletes the running program (allowed on macOS and Linux).
func removeSelf(exe string) error { return os.Remove(exe) }
