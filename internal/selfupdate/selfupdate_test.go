package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeAgent builds a tiny program that prints ver for "version".
func fakeAgent(t *testing.T, ver string) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	os.WriteFile(src, []byte(fmt.Sprintf("package main\nimport \"fmt\"\nfunc main(){ fmt.Println(%q) }\n", ver)), 0o644)
	out := filepath.Join(dir, binName(runtime.GOOS))
	cmd := exec.Command("go", "build", "-o", out, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("go build unavailable: %v %s", err, b)
	}
	b, _ := os.ReadFile(out)
	return b
}

func archive(t *testing.T, bin []byte) []byte {
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("nodovi.exe")
		w.Write(bin)
		zw.Create("LICENSE")
		zw.Close()
		return buf.Bytes()
	}
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "nodovi", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	tw.Write(bin)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestDownloadInstallRollback(t *testing.T) {
	arc := archive(t, fakeAgent(t, "9.9.9"))
	sum := sha256.Sum256(arc)
	name := Asset(runtime.GOOS, runtime.GOARCH)
	bad := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v9.9.9/checksums.txt":
			s := hex.EncodeToString(sum[:])
			if bad {
				s = "0000000000000000000000000000000000000000000000000000000000000000"
			}
			fmt.Fprintf(w, "%s  %s\n", s, name)
		case "/v9.9.9/" + name:
			w.Write(arc)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	BaseURL = srv.URL

	dir := t.TempDir()
	exe := filepath.Join(dir, binName(runtime.GOOS))
	os.WriteFile(exe, []byte("old"), 0o755)

	bad = true
	if _, err := Download(context.Background(), "9.9.9", exe); err == nil {
		t.Fatal("bad checksum accepted")
	}
	bad = false
	if _, err := Download(context.Background(), "nope", exe); err == nil {
		t.Fatal("invalid version accepted")
	}
	nb, err := Download(context.Background(), "9.9.9", exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := Install(exe, nb); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe + ".prev"); string(b) != "old" {
		t.Fatal("previous program not kept")
	}
	if err := Rollback(exe); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("rollback didn't restore the old program")
	}
}

func TestBootCountsAndRollsBack(t *testing.T) {
	p := filepath.Join(t.TempDir(), "update.json")
	if pend, rb := Boot(p, "0.1.4"); pend || rb {
		t.Fatal("no marker should mean nothing pending")
	}
	MarkPending(p, "0.1.3", "0.1.4")
	for i := 1; i <= MaxBoots; i++ {
		if pend, rb := Boot(p, "0.1.4"); !pend || rb {
			t.Fatalf("boot %d: pending=%v rollback=%v", i, pend, rb)
		}
	}
	if _, rb := Boot(p, "0.1.4"); !rb {
		t.Fatal("should roll back after too many boots")
	}
	// Running the old version again (rolled back): marker cleared.
	if pend, _ := Boot(p, "0.1.3"); pend {
		t.Fatal("marker for another version should clear")
	}
	if Pending(p) != nil {
		t.Fatal("marker not removed")
	}
	MarkPending(p, "0.1.3", "0.1.4")
	Confirm(p)
	if Pending(p) != nil {
		t.Fatal("confirm should clear")
	}
}
