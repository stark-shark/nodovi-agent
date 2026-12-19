// Package home locates the agent's data folder: credentials, policy, models,
// llama.cpp, machine setup and local state.
//
// It is <user config dir>/nodovi unless NODOVI_HOME is set. The background
// service sets NODOVI_HOME to the installing user's folder, because on Windows
// it runs as LocalSystem, whose config dir is the system profile.
package home

import (
	"os"
	"path/filepath"
)

// Env overrides the data folder.
const Env = "NODOVI_HOME"

// Dir is the agent's data folder, or "" if it can't be determined.
func Dir() string {
	if d := os.Getenv(Env); d != "" {
		if a, err := filepath.Abs(d); err == nil {
			return a
		}
		return d
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "nodovi")
}

// Path joins name onto Dir, or returns "" if Dir is unknown.
func Path(name string) string {
	if d := Dir(); d != "" {
		return filepath.Join(d, name)
	}
	return ""
}
