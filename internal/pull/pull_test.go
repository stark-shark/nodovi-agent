package pull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHF struct {
	files   map[string][]byte // path -> content
	badSum  bool
	ranges  atomic.Int32
	failOne atomic.Bool // cut the first download short
}

func (f *fakeHF) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/models/org/repo/paths-info/main", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var out []map[string]any
		for _, p := range r.Form["paths"] {
			b, ok := f.files[p]
			if !ok {
				continue
			}
			sum := sha256.Sum256(b)
			if f.badSum {
				sum[0] ^= 1
			}
			out = append(out, map[string]any{"type": "file", "path": p, "size": len(b), "lfs": map[string]any{"oid": hex.EncodeToString(sum[:]), "size": len(b)}})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /org/repo/resolve/main/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/org/repo/resolve/main/")
		b, ok := f.files[p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		start := 0
		if rg := r.Header.Get("range"); rg != "" {
			f.ranges.Add(1)
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			w.Header().Set("content-range", fmt.Sprintf("bytes %d-%d/%d", start, len(b)-1, len(b)))
			w.WriteHeader(http.StatusPartialContent)
		}
		body := b[start:]
		if f.failOne.CompareAndSwap(true, false) {
			w.Header().Set("content-length", strconv.Itoa(len(body)))
			_, _ = w.Write(body[:len(body)/2])
			if hj, ok := w.(http.Hijacker); ok {
				c, _, _ := hj.Hijack()
				c.Close()
			}
			return
		}
		_, _ = w.Write(body)
	})
	return mux
}

func run(t *testing.T, hf *fakeHF, srcs ...Source) (*Puller, string) {
	t.Helper()
	srv := httptest.NewServer(hf.handler())
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	p := &Puller{Dir: dir, API: srv.URL, HTTP: srv.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.Run(ctx)
	p.Ensure(srcs)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		for _, s := range p.Status() {
			if s.State != Done && s.State != Failed {
				busy = true
			}
		}
		if !busy {
			return p, dir
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("downloads didn't finish")
	return nil, ""
}

func content(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

func TestDownloadVerifiesAndMoves(t *testing.T) {
	hf := &fakeHF{files: map[string][]byte{"m-Q4.gguf": content(3 << 20)}}
	p, dir := run(t, hf, Source{Repo: "org/repo", File: "m-Q4.gguf"})
	st := p.Status()[0]
	if st.State != Done || st.Bytes != 3<<20 {
		t.Fatalf("status %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "m-Q4.gguf")); len(b) != 3<<20 {
		t.Fatal("file not in models folder")
	}
}

func TestResumeAfterCut(t *testing.T) {
	hf := &fakeHF{files: map[string][]byte{"m.gguf": content(4 << 20)}}
	hf.failOne.Store(true)
	p, dir := run(t, hf, Source{Repo: "org/repo", File: "m.gguf"})
	if st := p.Status()[0]; st.State != Done {
		t.Fatalf("status %+v", st)
	}
	if hf.ranges.Load() == 0 {
		t.Fatal("expected a resumed (range) request")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "m.gguf"))
	if string(b) != string(content(4<<20)) {
		t.Fatal("resumed file differs")
	}
}

func TestChecksumMismatchFails(t *testing.T) {
	hf := &fakeHF{files: map[string][]byte{"m.gguf": content(1 << 20)}, badSum: true}
	p, dir := run(t, hf, Source{Repo: "org/repo", File: "m.gguf"})
	st := p.Status()[0]
	if st.State != Failed || !strings.Contains(st.Error, "checksum") {
		t.Fatalf("status %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "m.gguf")); err == nil {
		t.Fatal("bad file was moved into the models folder")
	}
}

func TestSplitModelFetchesAllParts(t *testing.T) {
	hf := &fakeHF{files: map[string][]byte{
		"big/m-00001-of-00002.gguf": content(1 << 20),
		"big/m-00002-of-00002.gguf": content(2 << 20),
	}}
	p, dir := run(t, hf, Source{Repo: "org/repo", File: "big/m-00001-of-00002.gguf"})
	if st := p.Status()[0]; st.State != Done || st.Total != 3<<20 {
		t.Fatalf("status %+v", st)
	}
	for _, n := range []string{"m-00001-of-00002.gguf", "m-00002-of-00002.gguf"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatal(n, err)
		}
	}
}

func TestNotEnoughSpace(t *testing.T) {
	hf := &fakeHF{files: map[string][]byte{"m.gguf": content(1 << 20)}}
	srv := httptest.NewServer(hf.handler())
	defer srv.Close()
	p := &Puller{Dir: t.TempDir(), API: srv.URL, HTTP: srv.Client(), FreeSpace: func(string) (uint64, error) { return 10, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	p.Ensure([]Source{{Repo: "org/repo", File: "m.gguf"}})
	for i := 0; i < 500 && p.Status()[0].State != Failed; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if st := p.Status()[0]; !strings.Contains(st.Error, "disk space") {
		t.Fatalf("status %+v", st)
	}
}

func TestValidate(t *testing.T) {
	bad := []Source{
		{Repo: "org", File: "m.gguf"},
		{Repo: "org/repo/x", File: "m.gguf"},
		{Repo: "org/repo", File: "../m.gguf"},
		{Repo: "org/repo", File: "/etc/m.gguf"},
		{Repo: "org/repo", File: "m.bin"},
		{Repo: "org/repo", File: "a/b/c/d.gguf"},
		{Repo: "org/repo", File: "m.gguf", Revision: "../x"},
		{Repo: "https://evil", File: "m.gguf"},
	}
	for _, s := range bad {
		if s.Validate() == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	if err := (Source{Repo: "bartowski/Qwen2.5-7B-Instruct-GGUF", File: "Qwen2.5-7B-Instruct-Q4_K_M.gguf"}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFree(t *testing.T) {
	if n, err := Free(t.TempDir()); err != nil || n == 0 {
		t.Fatal(n, err)
	}
}
