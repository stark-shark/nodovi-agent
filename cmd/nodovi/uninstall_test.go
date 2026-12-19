package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveDataOnlyOwnFiles(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"credentials.json", "machine.json", "panel.json", "llama/llama-server", "models/m.gguf", "notes.txt"} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeData(dir, true); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"credentials.json", "machine.json", "panel.json", "llama"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s still there", gone)
		}
	}
	for _, kept := range []string{"models/m.gguf", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("%s removed: %v", kept, err)
		}
	}
	_ = os.Remove(filepath.Join(dir, "notes.txt"))
	if err := removeData(dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("empty data folder not removed")
	}
}
