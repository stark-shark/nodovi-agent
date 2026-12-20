// Package manage holds this machine's model setup: llama.cpp's settings and
// the models to download. The dashboard, the local panel (`nodovi open`) and
// the CLI all change it through a Manager, which saves it next to the
// credentials, so the agent comes back with the same setup after a restart.
package manage

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/pull"
)

// Config is the setup the dashboard (or the owner, locally) asks for.
type Config struct {
	// Version increases with every change saved in the dashboard; a config
	// older than the one in effect is ignored.
	Version int64          `json:"version"`
	Llama   llama.Settings `json:"llama"`
	// Pull lists models that should be in the models folder.
	Pull []pull.Source `json:"pull,omitempty"`
}

// Validate checks every field.
func (c Config) Validate() error {
	if err := c.Llama.Validate(); err != nil {
		return err
	}
	if len(c.Pull) > 64 {
		return errors.New("at most 64 models can be listed for download")
	}
	for _, s := range c.Pull {
		if err := s.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Status is what the machine reports back.
type Status struct {
	Version   int64            `json:"version"`
	State     string           `json:"state"` // applied | error | off
	Error     string           `json:"error,omitempty"`
	Source    string           `json:"source,omitempty"` // dashboard | local
	Managed   bool             `json:"managed"`          // the agent runs llama.cpp itself
	Llama     llama.Settings   `json:"llama"`
	Pull      []pull.Source    `json:"pull,omitempty"`
	Downloads []pull.Progress  `json:"downloads,omitempty"`
	Files     []string         `json:"files"`
	Sizes     map[string]int64 `json:"sizes,omitempty"` // bytes per file in Files (all parts of a split model)
	FreeBytes uint64           `json:"free_bytes,omitempty"`
	At        time.Time        `json:"at"`
}

// Sources of a change.
const (
	FromDashboard = "dashboard"
	FromLocal     = "local"
)

// ErrRemoteOff means the owner turned remote management off.
var ErrRemoteOff = errors.New("this machine's owner has turned off remote management")

// Manager applies and saves the setup.
type Manager struct {
	Path      string            // saved setup (machine.json)
	ModelsDir string            // models folder
	Sup       *llama.Supervisor // nil when the agent doesn't run llama.cpp
	Puller    *pull.Puller      // nil disables downloads
	Remote    func() bool       // whether the dashboard may change things (policy)
	Log       *slog.Logger
	OnChange  func() // called after any change (send a status)

	mu     sync.Mutex
	cfg    Config
	source string
	state  string
	err    string
}

// DefaultPath is <config dir>/nodovi/machine.json.
func DefaultPath() string {
	if d := llama.DataDir(); d != "" {
		return filepath.Join(d, "machine.json")
	}
	return ""
}

type saved struct {
	Config
	Source string `json:"source,omitempty"`
}

// Load reads the saved setup and applies it (call before starting llama.cpp).
func (m *Manager) Load() error {
	b, err := os.ReadFile(m.Path)
	if errors.Is(err, os.ErrNotExist) {
		m.mu.Lock()
		m.state = "applied"
		m.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	var s saved
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%s: %w", m.Path, err)
	}
	if err := s.Validate(); err != nil {
		return fmt.Errorf("%s: %w", m.Path, err)
	}
	m.mu.Lock()
	m.cfg, m.source, m.state = s.Config, s.Source, "applied"
	m.mu.Unlock()
	if m.Sup != nil {
		_ = m.Sup.Apply(s.Llama)
	}
	if m.Puller != nil {
		m.Puller.Ensure(s.Pull)
	}
	return nil
}

// Config returns the setup in effect.
func (m *Manager) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.cfg
	c.Pull = append([]pull.Source(nil), c.Pull...)
	return c
}

// Apply validates, saves and applies a setup. From the dashboard, a config
// older than the one in effect is ignored (nil error, nothing changes).
func (m *Manager) Apply(c Config, source string) error {
	if source == FromDashboard && m.Remote != nil && !m.Remote() {
		m.setState("off", ErrRemoteOff.Error())
		return ErrRemoteOff
	}
	if err := c.Validate(); err != nil {
		if source == FromDashboard {
			m.setState("error", err.Error())
		}
		return err
	}
	m.mu.Lock()
	if source == FromDashboard && c.Version < m.cfg.Version && m.source == FromDashboard {
		m.mu.Unlock()
		return nil
	}
	if source == FromLocal {
		c.Version = m.cfg.Version // the dashboard's next change wins
	}
	prev := m.cfg
	m.cfg, m.source = c, source
	m.mu.Unlock()

	if err := m.save(); err != nil {
		m.mu.Lock()
		m.cfg = prev
		m.mu.Unlock()
		m.setState("error", "couldn't save the setup: "+err.Error())
		return err
	}
	if m.Sup != nil {
		if err := m.Sup.Apply(c.Llama); err != nil {
			m.setState("error", err.Error())
			return err
		}
	}
	if m.Puller != nil {
		m.Puller.Ensure(c.Pull)
		keep := map[string]bool{}
		for _, s := range c.Pull {
			keep[s.Key()] = true
		}
		m.Puller.Forget(keep)
	}
	m.setState("applied", "")
	if m.Log != nil {
		m.Log.Info("machine setup applied", "source", source, "version", c.Version, "llama", strings.Join(c.Llama.Args(), " "), "downloads", len(c.Pull))
	}
	return nil
}

func (m *Manager) setState(state, err string) {
	m.mu.Lock()
	m.state, m.err = state, err
	m.mu.Unlock()
	if m.OnChange != nil {
		m.OnChange()
	}
}

func (m *Manager) save() error {
	if m.Path == "" {
		return nil
	}
	m.mu.Lock()
	b, err := json.MarshalIndent(saved{Config: m.cfg, Source: m.source}, "", "  ")
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o700); err != nil {
		return err
	}
	tmp := m.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.Path)
}

// Status reports the current state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	st := Status{Version: m.cfg.Version, State: m.state, Error: m.err, Source: m.source, Managed: m.Sup != nil, Llama: m.cfg.Llama, Pull: append([]pull.Source(nil), m.cfg.Pull...), At: time.Now().UTC()}
	m.mu.Unlock()
	if st.State == "" {
		st.State = "applied"
	}
	if m.Puller != nil {
		st.Downloads = m.Puller.Status()
	}
	st.Files, _ = llama.Models(m.ModelsDir)
	if st.Files == nil {
		st.Files = []string{}
	}
	st.Sizes = llama.ModelSizes(m.ModelsDir, st.Files)
	if free, err := pull.Free(m.ModelsDir); err == nil {
		st.FreeBytes = free
	}
	return st
}

var idRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)

// Delete removes a model from the models folder (all parts of a split model)
// and from the download list. id is the model's id (file name without .gguf).
func (m *Manager) Delete(id string, source string) error {
	if source == FromDashboard && m.Remote != nil && !m.Remote() {
		return ErrRemoteOff
	}
	name := strings.TrimSuffix(id, ".gguf")
	if !idRE.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid model name %q", id)
	}
	files := []string{name + ".gguf"}
	if mm := regexp.MustCompile(`^(.*)-00001-of-(\d{5})$`).FindStringSubmatch(name); mm != nil {
		files = nil
		ents, _ := os.ReadDir(m.ModelsDir)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), mm[1]+"-") && strings.HasSuffix(e.Name(), "-of-"+mm[2]+".gguf") {
				files = append(files, e.Name())
			}
		}
	}
	removed := 0
	for _, f := range files {
		if err := os.Remove(filepath.Join(m.ModelsDir, f)); err == nil {
			removed++
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Drop it from the download list so it isn't fetched again.
	m.mu.Lock()
	keep := m.cfg.Pull[:0:0]
	for _, s := range m.cfg.Pull {
		if strings.TrimSuffix(s.Name(), ".gguf") != name {
			keep = append(keep, s)
		}
	}
	changed := len(keep) != len(m.cfg.Pull)
	m.cfg.Pull = keep
	m.mu.Unlock()
	if changed {
		_ = m.save()
		if m.Puller != nil {
			k := map[string]bool{}
			for _, s := range keep {
				k[s.Key()] = true
			}
			m.Puller.Forget(k)
		}
	}
	if removed == 0 && !changed {
		return fmt.Errorf("no model named %q on this machine", name)
	}
	if m.Log != nil {
		m.Log.Info("model deleted", "model", name, "source", source)
	}
	if m.OnChange != nil {
		m.OnChange()
	}
	return nil
}
