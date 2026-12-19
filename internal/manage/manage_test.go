package manage

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/pull"
)

func newMgr(t *testing.T, remote bool) *Manager {
	t.Helper()
	d := t.TempDir()
	return &Manager{Path: filepath.Join(d, "machine.json"), ModelsDir: filepath.Join(d, "models"), Remote: func() bool { return remote }}
}

func TestApplySavesAndReloads(t *testing.T) {
	m := newMgr(t, true)
	gl := 99
	c := Config{Version: 3, Llama: llama.Settings{CtxSize: 16384, GPULayers: &gl, Parallel: 2}, Pull: []pull.Source{{Repo: "org/repo", File: "m.gguf"}}}
	if err := m.Apply(c, FromDashboard); err != nil {
		t.Fatal(err)
	}
	m2 := &Manager{Path: m.Path, ModelsDir: m.ModelsDir}
	if err := m2.Load(); err != nil {
		t.Fatal(err)
	}
	got := m2.Config()
	if got.Version != 3 || got.Llama.CtxSize != 16384 || *got.Llama.GPULayers != 99 || len(got.Pull) != 1 {
		t.Fatalf("reloaded %+v", got)
	}
	if st, _ := os.Stat(m.Path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestOlderDashboardConfigIgnored(t *testing.T) {
	m := newMgr(t, true)
	_ = m.Apply(Config{Version: 5, Llama: llama.Settings{CtxSize: 8192}}, FromDashboard)
	_ = m.Apply(Config{Version: 4, Llama: llama.Settings{CtxSize: 4096}}, FromDashboard)
	if m.Config().Llama.CtxSize != 8192 {
		t.Fatal("older config replaced a newer one")
	}
}

func TestLocalChangeKeepsVersion(t *testing.T) {
	m := newMgr(t, true)
	_ = m.Apply(Config{Version: 5}, FromDashboard)
	_ = m.Apply(Config{Version: 99, Llama: llama.Settings{Parallel: 4}}, FromLocal)
	if c := m.Config(); c.Version != 5 || c.Llama.Parallel != 4 {
		t.Fatalf("%+v", c)
	}
	// The dashboard's next change (even at the same version) wins over a local one.
	_ = m.Apply(Config{Version: 5, Llama: llama.Settings{Parallel: 1}}, FromDashboard)
	if m.Config().Llama.Parallel != 1 {
		t.Fatal("dashboard change after a local one was ignored")
	}
}

func TestRemoteOff(t *testing.T) {
	m := newMgr(t, false)
	if err := m.Apply(Config{Version: 1, Llama: llama.Settings{CtxSize: 1}}, FromDashboard); err != ErrRemoteOff {
		t.Fatal(err)
	}
	if st := m.Status(); st.State != "off" {
		t.Fatalf("state %s", st.State)
	}
	if err := m.Apply(Config{Llama: llama.Settings{CtxSize: 1}}, FromLocal); err != nil {
		t.Fatal("local change refused:", err)
	}
	if err := m.Delete("x", FromDashboard); err != ErrRemoteOff {
		t.Fatal(err)
	}
}

func TestInvalidRejected(t *testing.T) {
	m := newMgr(t, true)
	bad := []Config{
		{Llama: llama.Settings{FlashAttn: "maybe"}},
		{Llama: llama.Settings{CacheTypeK: "--host"}},
		{Llama: llama.Settings{CtxSize: -1}},
		{Pull: []pull.Source{{Repo: "org/repo", File: "../../x.gguf"}}},
	}
	for _, c := range bad {
		if err := m.Apply(c, FromDashboard); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	if st := m.Status(); st.State != "error" || st.Error == "" {
		t.Fatalf("status %+v", st)
	}
}

func TestDelete(t *testing.T) {
	m := newMgr(t, true)
	_ = os.MkdirAll(m.ModelsDir, 0o755)
	for _, n := range []string{"a.gguf", "big-00001-of-00002.gguf", "big-00002-of-00002.gguf", "keep.gguf"} {
		_ = os.WriteFile(filepath.Join(m.ModelsDir, n), []byte("x"), 0o644)
	}
	_ = m.Apply(Config{Version: 1, Pull: []pull.Source{{Repo: "org/repo", File: "a.gguf"}}}, FromDashboard)
	if err := m.Delete("a", FromDashboard); err != nil {
		t.Fatal(err)
	}
	if len(m.Config().Pull) != 0 {
		t.Fatal("deleted model still listed for download")
	}
	if err := m.Delete("big-00001-of-00002", FromDashboard); err != nil {
		t.Fatal(err)
	}
	files := m.Status().Files
	if len(files) != 1 || files[0] != "keep.gguf" {
		t.Fatalf("left %v", files)
	}
	for _, bad := range []string{"../keep", "", "a/b", "..", "nope"} {
		if m.Delete(bad, FromDashboard) == nil {
			t.Errorf("deleted %q", bad)
		}
	}
}
