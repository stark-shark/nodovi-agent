// Package llama runs llama.cpp's llama-server for the owner, so connecting a
// machine doesn't mean starting an inference server by hand.
//
// The agent starts llama-server in router mode over a models folder
// (one .gguf per model), bound to loopback only, and restarts it if it exits.
// It never runs a server binary the owner didn't install: it looks in
// NODOVI_LLAMA_SERVER, then the folder the installer fills, then PATH.
package llama

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/stark-shark/nodovi-agent/internal/home"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// DataDir is where the installer puts llama.cpp and where models live:
// <user config dir>/nodovi (next to the agent's credentials), or NODOVI_HOME.
func DataDir() string { return home.Dir() }

// DefaultModelsDir is the folder served in router mode.
func DefaultModelsDir() string {
	if d := DataDir(); d != "" {
		return filepath.Join(d, "models")
	}
	return ""
}

func exeName() string {
	if runtime.GOOS == "windows" {
		return "llama-server.exe"
	}
	return "llama-server"
}

// ErrNotFound means no llama-server binary is installed.
var ErrNotFound = errors.New("llama-server not found")

// FindServer locates llama-server: $NODOVI_LLAMA_SERVER, then the owner's
// choice (the policy file's "llama_server", a file or folder), then the copy
// the installer put in <dataDir>/llama, then PATH.
func FindServer(dataDir, preferred string) (string, error) {
	if p := os.Getenv("NODOVI_LLAMA_SERVER"); p != "" {
		if isExec(p) {
			return p, nil
		}
		return "", fmt.Errorf("NODOVI_LLAMA_SERVER=%s is not an executable file", p)
	}
	if preferred != "" {
		return Resolve(preferred)
	}
	if p := Bundled(dataDir); p != "" {
		return p, nil
	}
	if p := OnPath(); p != "" {
		return p, nil
	}
	return "", ErrNotFound
}

// Resolve turns a llama-server file, or a folder that holds one, into the
// executable's path.
func Resolve(p string) (string, error) {
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		p = filepath.Join(p, exeName())
	}
	if !isExec(p) {
		return "", fmt.Errorf("%s is not a llama-server executable", p)
	}
	return p, nil
}

// Bundled is the llama-server the installer put in <dataDir>/llama (the
// release zips nest it up to a few folders deep), or "".
func Bundled(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	root := filepath.Join(dataDir, "llama")
	var found string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if d.IsDir() && strings.Count(strings.TrimPrefix(p, root), string(filepath.Separator)) > 3 {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == exeName() && isExec(p) {
			found = p
		}
		return nil
	})
	return found
}

// OnPath is the llama-server on PATH, or "".
func OnPath() string {
	if p, err := exec.LookPath(exeName()); err == nil {
		return p
	}
	return ""
}

func isExec(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || st.Mode()&0o111 != 0
}

// Models lists the .gguf files in dir (names without the extension are the
// model ids llama-server's router mode reports). Multi-part files list once.
// ModelSizes gives each model's size on disk, adding up every part of a
// split model ("x-00001-of-00003.gguf" and its siblings). Unreadable files
// are left out.
func ModelSizes(dir string, files []string) map[string]int64 {
	ents, err := os.ReadDir(dir)
	if err != nil || len(files) == 0 {
		return nil
	}
	out := make(map[string]int64, len(files))
	for _, f := range files {
		prefix := ""
		if i := strings.Index(f, "-00001-of-"); i >= 0 {
			prefix = f[:i+1]
		}
		for _, e := range ents {
			n := e.Name()
			if n != f && (prefix == "" || !strings.HasPrefix(n, prefix) || !strings.Contains(n, "-of-")) {
				continue
			}
			if info, err := e.Info(); err == nil {
				out[f] += info.Size()
			}
		}
	}
	return out
}

func Models(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if !strings.EqualFold(filepath.Ext(n), ".gguf") || strings.HasPrefix(n, ".") {
			continue
		}
		if strings.Contains(n, "-of-") && !strings.Contains(n, "-00001-of-") {
			continue
		}
		if strings.Contains(strings.ToLower(n), "mmproj") {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// Add makes a model available in dir under its file name: a hard link when
// possible (no extra disk), else a symlink, else a copy.
func Add(dir, src string) (string, error) {
	if !strings.EqualFold(filepath.Ext(src), ".gguf") {
		return "", fmt.Errorf("%s is not a .gguf file", src)
	}
	abs, err := filepath.Abs(src)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", src)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, filepath.Base(abs))
	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("a model named %s is already added", filepath.Base(abs))
	}
	if os.Link(abs, dst) == nil || os.Symlink(abs, dst) == nil {
		return dst, nil
	}
	return dst, copyFile(abs, dst)
}

// Remove deletes the model's entry from dir (the original file is untouched
// unless it was copied there).
func Remove(dir, name string) error {
	if name != filepath.Base(name) || name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid model name %q", name)
	}
	if !strings.EqualFold(filepath.Ext(name), ".gguf") {
		name += ".gguf"
	}
	return os.Remove(filepath.Join(dir, name))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

// Args builds llama-server's command line: router mode over modelsDir,
// loopback only.
func Args(modelsDir, port string) []string {
	return []string{"--models-dir", modelsDir, "--host", "127.0.0.1", "--port", port}
}

// Listening reports whether something accepts TCP connections on addr.
func Listening(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Supervisor keeps llama-server running until its context ends.
type Supervisor struct {
	Bin       string
	ModelsDir string
	Port      string
	Log       *slog.Logger

	tail tailBuffer

	mu       sync.Mutex
	settings Settings
	stopCur  context.CancelFunc // stops the running server for a restart
	restart  bool
	wake     chan struct{} // nudges Run while the server is turned off
}

func (s *Supervisor) wakeCh() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

// Off reports whether the server is turned off (settings.Off).
func (s *Supervisor) Off() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.Off
}

// Settings returns the settings the server runs (or will next run) with.
func (s *Supervisor) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// Apply sets new settings and restarts the server with them right away if
// they changed. It does not wait for the new server to be ready.
func (s *Supervisor) Apply(st Settings) error {
	if err := st.Validate(); err != nil {
		return err
	}
	wake := s.wakeCh()
	s.mu.Lock()
	same := slices.Equal(s.settings.Args(), st.Args()) && s.settings.Off == st.Off
	s.settings = st
	stop := s.stopCur
	if !same && stop != nil {
		s.restart = true
	}
	s.mu.Unlock()
	if !same && stop != nil {
		if st.Off {
			s.Log.Info("turning llama-server off")
		} else {
			s.Log.Info("restarting llama-server with new settings", "args", strings.Join(st.Args(), " "))
		}
		stop()
	}
	if !same {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Run starts the server and restarts it with backoff when it exits. It
// returns when ctx is cancelled (after stopping the server).
func (s *Supervisor) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if s.Off() {
			s.Log.Info("llama-server is turned off; turn it on from the dashboard or `nodovi settings`")
			for s.Off() {
				select {
				case <-ctx.Done():
					return
				case <-s.wakeCh():
				}
			}
			s.Log.Info("llama-server turned on")
			s.mu.Lock()
			s.restart = false
			s.mu.Unlock()
		}
		start := time.Now()
		err := s.once(ctx)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		restart := s.restart
		s.restart = false
		s.mu.Unlock()
		if restart {
			continue // settings changed: start again at once
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		s.Log.Warn("llama-server exited; restarting", "err", err, "in", backoff.String(), "output", s.lastOutput())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Supervisor) once(ctx context.Context) error {
	if err := os.MkdirAll(s.ModelsDir, 0o755); err != nil {
		return err
	}
	pctx, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	s.stopCur = stop
	args := append(Args(s.ModelsDir, s.Port), s.settings.Args()...)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stopCur = nil
		s.mu.Unlock()
	}()
	cmd := exec.CommandContext(pctx, s.Bin, args...)
	dir := filepath.Dir(s.Bin)
	cmd.Dir = dir
	// Release builds ship their shared libraries next to the binary.
	cmd.Env = append(os.Environ(), libPathEnv(dir)...)
	// Keep only a short tail of output for error messages. llama-server's
	// default logging doesn't include prompts, and nothing is written to disk.
	s.tail.reset()
	cmd.Stdout = io.Discard
	cmd.Stderr = &s.tail
	configureProcess(cmd)
	s.Log.Info("starting llama-server", "bin", s.Bin, "models", s.ModelsDir, "port", s.Port, "args", strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Wait()
}

func (s *Supervisor) lastOutput() string { return s.tail.String() }

func libPathEnv(dir string) []string {
	switch runtime.GOOS {
	case "linux":
		return []string{"LD_LIBRARY_PATH=" + joinPath(dir, os.Getenv("LD_LIBRARY_PATH"))}
	case "darwin":
		return []string{"DYLD_LIBRARY_PATH=" + joinPath(dir, os.Getenv("DYLD_LIBRARY_PATH"))}
	case "windows":
		return []string{"PATH=" + joinPath(dir, os.Getenv("PATH"))}
	}
	return nil
}

func joinPath(a, b string) string {
	if b == "" {
		return a
	}
	return a + string(os.PathListSeparator) + b
}

// tailBuffer keeps the last 2 KB written to it.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 2048 {
		t.b = t.b[len(t.b)-2048:]
	}
	return len(p), nil
}

func (t *tailBuffer) reset() {
	t.mu.Lock()
	t.b = nil
	t.mu.Unlock()
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}
