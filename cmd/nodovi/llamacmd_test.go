package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSetPolicyFieldKeepsOtherFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(p, []byte(`{"paused": true, "max_tokens_cap": 512}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := filepath.Join(t.TempDir(), "llama-server")
	if err := setPolicyField(p, "llama_server", srv); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["paused"] != true || m["max_tokens_cap"] != float64(512) || m["llama_server"] != srv {
		t.Fatalf("got %v", m)
	}
	if err := setPolicyField(p, "llama_server", ""); err != nil {
		t.Fatal(err)
	}
	m = nil
	b, _ = os.ReadFile(p)
	_ = json.Unmarshal(b, &m)
	if _, ok := m["llama_server"]; ok || m["paused"] != true {
		t.Fatalf("after clear: %v", m)
	}
}

func TestSetPolicyFieldCreatesAndValidates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "policy.json")
	if err := setPolicyField(p, "llama_server", "relative/llama-server"); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("invalid policy was written")
	}
	abs := filepath.Join(t.TempDir(), "llama-server")
	if err := setPolicyField(p, "llama_server", abs); err != nil {
		t.Fatal(err)
	}
}
