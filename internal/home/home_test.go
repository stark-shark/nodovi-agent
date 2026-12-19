package home

import (
	"path/filepath"
	"testing"
)

func TestEnvOverride(t *testing.T) {
	d := t.TempDir()
	t.Setenv(Env, d)
	if got := Dir(); got != d {
		t.Fatalf("Dir() = %q, want %q", got, d)
	}
	if got, want := Path("credentials.json"), filepath.Join(d, "credentials.json"); got != want {
		t.Fatalf("Path() = %q, want %q", got, want)
	}
}

func TestDefault(t *testing.T) {
	t.Setenv(Env, "")
	if d := Dir(); d != "" && filepath.Base(d) != "nodovi" {
		t.Fatalf("Dir() = %q, want .../nodovi", d)
	}
}
