package notice

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSaveLoadClear(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "deprovisioned.json")
	if Load(p) != nil {
		t.Fatal("expected no notice")
	}
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if err := Save(p, Notice{Reason: OrgSuspended, Message: "x", At: at}); err != nil {
		t.Fatal(err)
	}
	n := Load(p)
	if n == nil || n.Reason != OrgSuspended || !n.At.Equal(at) {
		t.Fatalf("got %+v", n)
	}
	if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	Clear(p)
	if Load(p) != nil {
		t.Fatal("expected cleared")
	}
	if err := Save(p, Notice{Reason: "bogus"}); err == nil {
		t.Fatal("expected error for unknown reason")
	}
	os.WriteFile(p, []byte(`{"reason":"bogus"}`), 0o600)
	if Load(p) != nil {
		t.Fatal("unknown reason must not load")
	}
	if Save("", Notice{Reason: Removed}) != nil || Load("") != nil {
		t.Fatal("empty path is a no-op")
	}
}

func TestHuman(t *testing.T) {
	if !strings.Contains(Human(Removed), "nodovi logout") {
		t.Fatal("removed should say how to reconnect")
	}
	if !strings.Contains(Human(OrgDeleted), "restore") || !strings.Contains(Human(OrgSuspended), "suspended") {
		t.Fatal("org reasons")
	}
	if Human("whatever") != Human(Removed) {
		t.Fatal("unknown falls back to removed")
	}
}
