package llama

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func touch(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), mode); err != nil {
		t.Fatal(err)
	}
}

func TestModelsListsGGUFOnce(t *testing.T) {
	d := t.TempDir()
	for _, n := range []string{"b.gguf", "a.GGUF", "big-00001-of-00002.gguf", "big-00002-of-00002.gguf", "mmproj-x.gguf", "notes.txt", ".hidden.gguf"} {
		touch(t, filepath.Join(d, n), 0o644)
	}
	got, err := Models(d)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.GGUF", "b.gguf", "big-00001-of-00002.gguf"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if m, err := Models(filepath.Join(d, "missing")); err != nil || m != nil {
		t.Fatalf("missing dir: %v %v", m, err)
	}
}

func TestAddAndRemove(t *testing.T) {
	src := filepath.Join(t.TempDir(), "qwen.gguf")
	touch(t, src, 0o644)
	dir := filepath.Join(t.TempDir(), "models")
	dst, err := Add(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(dst) != "qwen.gguf" {
		t.Fatalf("dst %s", dst)
	}
	if _, err := Add(dir, src); err == nil {
		t.Fatal("adding twice should fail")
	}
	if _, err := Add(dir, filepath.Join(t.TempDir(), "x.bin")); err == nil {
		t.Fatal("non-gguf should fail")
	}
	if err := Remove(dir, "../qwen"); err == nil {
		t.Fatal("path traversal should fail")
	}
	if err := Remove(dir, "qwen"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("original must survive remove")
	}
}

func TestFindServer(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("NODOVI_LLAMA_SERVER", "")
	if _, err := FindServer(data, ""); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	bin := filepath.Join(data, "llama", "build", "bin", exeName())
	touch(t, bin, 0o755)
	got, err := FindServer(data, "")
	if err != nil || got != bin {
		t.Fatalf("got %q %v", got, err)
	}
	other := filepath.Join(t.TempDir(), exeName())
	touch(t, other, 0o755)
	t.Setenv("NODOVI_LLAMA_SERVER", other)
	if got, _ := FindServer(data, ""); got != other {
		t.Fatalf("env override ignored: %q", got)
	}
}

func TestArgsLoopbackOnly(t *testing.T) {
	a := Args("/m", "8080")
	want := []string{"--models-dir", "/m", "--host", "127.0.0.1", "--port", "8080"}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("%v", a)
	}
}

func TestSupervisorRestartsAndStops(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	bin := filepath.Join(dir, "llama-server")
	script := "#!/bin/sh\necho run >> " + count + "\necho 'failed to load' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{Bin: bin, ModelsDir: filepath.Join(dir, "models"), Port: "1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithTimeout(context.Background(), 1800*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	b, _ := os.ReadFile(count)
	if n := len(b) / len("run\n"); n < 2 {
		t.Fatalf("expected a restart, ran %d times", n)
	}
	if s.lastOutput() != "failed to load" {
		t.Fatalf("tail %q", s.lastOutput())
	}
	if _, err := os.Stat(s.ModelsDir); err != nil {
		t.Fatal("models dir should be created")
	}
}

func TestSupervisorApplyRestartsWithNewFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "llama-server")
	// Records its arguments, then stays up like a real server.
	script := "#!/bin/sh\necho \"$*\" >> " + argsLog + "\nexec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{Bin: bin, ModelsDir: filepath.Join(dir, "models"), Port: "1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_ = s.Apply(Settings{CtxSize: 4096})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	lines := func() []string {
		b, _ := os.ReadFile(argsLog)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	waitFor := func(n int) {
		for i := 0; i < 300; i++ {
			if l := lines(); len(l) >= n && l[0] != "" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("server started %d times, want %d", len(lines()), n)
	}
	waitFor(1)
	if !strings.Contains(lines()[0], "--ctx-size 4096") {
		t.Fatalf("first start %q", lines()[0])
	}
	if err := s.Apply(Settings{CtxSize: 4096}); err != nil { // unchanged: no restart
		t.Fatal(err)
	}
	if err := s.Apply(Settings{CtxSize: 8192, Parallel: 2}); err != nil {
		t.Fatal(err)
	}
	waitFor(2)
	if l := lines(); len(l) != 2 || !strings.Contains(l[1], "--ctx-size 8192 --parallel 2") {
		t.Fatalf("restarts %q", l)
	}
	if err := s.Apply(Settings{FlashAttn: "bogus"}); err == nil {
		t.Fatal("invalid settings accepted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestFindServerPreferred(t *testing.T) {
	t.Setenv("NODOVI_LLAMA_SERVER", "")
	data := t.TempDir()
	bundled := filepath.Join(data, "llama", exeName())
	mustExec(t, bundled)
	own := t.TempDir()
	ownBin := filepath.Join(own, exeName())
	mustExec(t, ownBin)
	if got, _ := FindServer(data, ""); got != bundled {
		t.Fatalf("default = %q, want bundled %q", got, bundled)
	}
	if got, _ := FindServer(data, own); got != ownBin {
		t.Fatalf("folder choice = %q, want %q", got, ownBin)
	}
	if got, _ := FindServer(data, ownBin); got != ownBin {
		t.Fatalf("file choice = %q, want %q", got, ownBin)
	}
	if _, err := FindServer(data, filepath.Join(own, "missing")); err == nil {
		t.Fatal("missing choice accepted")
	}
}

func mustExec(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorOffStopsAndOnStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "llama-server")
	script := "#!/bin/sh\necho start >> " + argsLog + "\nexec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{Bin: bin, ModelsDir: filepath.Join(dir, "models"), Port: "1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	_ = s.Apply(Settings{Off: true})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	starts := func() int {
		b, _ := os.ReadFile(argsLog)
		return strings.Count(string(b), "start")
	}
	time.Sleep(200 * time.Millisecond)
	if n := starts(); n != 0 {
		t.Fatalf("started %d times while off", n)
	}
	_ = s.Apply(Settings{})
	for i := 0; i < 300 && starts() < 1; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if starts() != 1 {
		t.Fatal("not started after turning on")
	}
	_ = s.Apply(Settings{Off: true})
	time.Sleep(300 * time.Millisecond)
	if n := starts(); n != 1 {
		t.Fatalf("restarted while turned off: %d", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
