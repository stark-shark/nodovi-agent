package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/bot"
	"github.com/stark-shark/nodovi-agent/internal/harness"
	"github.com/stark-shark/nodovi-agent/internal/mcp"
)

// Veto is the owner-controlled local policy (ADR 0001 D5). The cloud can never
// widen it: the agent applies it to every request and to what it advertises.
//
// File format (JSON), all fields optional:
//
//	{
//	  "paused": false,
//	  "allowed_models": ["qwen3-14b"],
//	  "max_tokens_cap": 4096,
//	  "quiet_hours": [{"days": ["mon","tue"], "start": "09:00", "end": "17:30"}]
//	}
type Veto struct {
	Paused        bool         `json:"paused"`
	AllowedModels []string     `json:"allowed_models,omitempty"`
	MaxTokensCap  int          `json:"max_tokens_cap,omitempty"`
	QuietHours    []QuietRange `json:"quiet_hours,omitempty"`
	// Harnesses the cloud may run by name for agent.run jobs. Only the owner
	// defines them; jobs can't supply commands, arguments or URLs.
	Harnesses map[string]harness.Spec `json:"harnesses,omitempty"`
	// MCP servers the built-in bots may use (owner-defined only).
	MCPServers map[string]mcp.ServerSpec `json:"mcp_servers,omitempty"`
	// Built-in bots people can chat with from the dashboard.
	Bots map[string]bot.Spec `json:"bots,omitempty"`
	// Cloud model providers a bot may use as its brain ("anthropic", "openai").
	// Keys stay on this machine; see bot.Provider.
	Providers map[string]bot.Provider `json:"providers,omitempty"`
	// RemoteModelControl is the older opt-in for loading and unloading models
	// from the dashboard. It's now on unless remote_management is "off".
	RemoteModelControl bool `json:"remote_model_control,omitempty"`
	// RemoteManagement says what the dashboard may change on this machine:
	// "models" (the default) lets it download, switch, load, unload and delete
	// models and change llama.cpp's settings; "off" allows none of that.
	// Nothing from the dashboard can add commands, bots or harnesses.
	RemoteManagement string `json:"remote_management,omitempty"`
	// LlamaServer is the llama-server the agent runs (a file or the folder
	// that holds it). Empty: the copy the installer put in the agent's data
	// folder, else the one on PATH. Set it with `nodovi llama use`; it can
	// only be set here on the machine, never from the dashboard.
	LlamaServer string `json:"llama_server,omitempty"`
	// RemoteUninstall says whether deleting this machine in the dashboard
	// makes the agent uninstall itself (its built-in `nodovi uninstall
	// --keep-models`; models are kept). Default true; false makes the agent
	// just stop, as if it had been removed.
	RemoteUninstall *bool `json:"remote_uninstall,omitempty"`
	// RemoteUpdate says whether the dashboard may update this agent (fleet
	// updates, automatic updates). Default true; false keeps it on whatever
	// version is installed until someone runs `nodovi update` here.
	RemoteUpdate *bool `json:"remote_update,omitempty"`
}

// AllowsRemoteUpdate reports whether an "update" frame may update the agent.
func (v *Veto) AllowsRemoteUpdate() bool {
	return v == nil || v.RemoteUpdate == nil || *v.RemoteUpdate
}

// AllowsRemoteUninstall reports whether a "deleted" notice may uninstall the agent.
func (v *Veto) AllowsRemoteUninstall() bool {
	return v == nil || v.RemoteUninstall == nil || *v.RemoteUninstall
}

// RemoteModels reports whether the dashboard may manage models here.
func (v *Veto) RemoteModels() bool {
	return v == nil || v.RemoteManagement != "off"
}

// ExposedMCP returns the names of MCP servers exposed to remote callers, sorted.
func (v *Veto) ExposedMCP() []string {
	if v == nil {
		return nil
	}
	var out []string
	for name, s := range v.MCPServers {
		if s.Expose != nil {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// BotNames returns the configured bot names, sorted.
func (v *Veto) BotNames() []string {
	names := make([]string, 0, len(v.Bots))
	for n := range v.Bots {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// HarnessNames returns the configured harness names, sorted.
// BotBrains maps each bot to where its model runs ("local", "anthropic", ...),
// so the dashboard can say when a conversation leaves the machine.
func (v *Veto) BotBrains() map[string]string {
	m := make(map[string]string, len(v.Bots))
	for n, b := range v.Bots {
		m[n] = b.Brain()
	}
	return m
}

func (v *Veto) HarnessNames() []string {
	names := make([]string, 0, len(v.Harnesses))
	for n := range v.Harnesses {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// QuietRange is a local-time window when the node does not serve requests
// (e.g. "my GPU is mine during work hours"). End < start wraps midnight.
type QuietRange struct {
	Days  []string `json:"days,omitempty"` // mon..sun; empty = every day
	Start string   `json:"start"`          // HH:MM
	End   string   `json:"end"`            // HH:MM
}

var days = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

func (v *Veto) Validate() error {
	switch v.RemoteManagement {
	case "", "models", "off":
	default:
		return errors.New(`remote_management must be "models" or "off"`)
	}
	if v.MaxTokensCap < 0 {
		return errors.New("max_tokens_cap must be >= 0")
	}
	if v.LlamaServer != "" && !filepath.IsAbs(v.LlamaServer) {
		return errors.New("llama_server must be an absolute path")
	}
	for name, h := range v.Harnesses {
		if err := h.Validate(name); err != nil {
			return err
		}
	}
	for name, s := range v.MCPServers {
		if err := s.Validate(name); err != nil {
			return err
		}
	}
	if err := bot.ValidateProviders(v.Providers); err != nil {
		return err
	}
	for name, b := range v.Bots {
		if err := b.Validate(name, v.MCPServers, v.Providers); err != nil {
			return err
		}
		// allowed_models governs this machine's own models; a cloud brain is
		// allowed by turning its provider on.
		if _, id := bot.SplitModel(b.Model); b.Brain() == "local" && !v.ModelAllowed(id) {
			return fmt.Errorf("bot %q: model %q is not in allowed_models", name, b.Model)
		}
	}
	for i, q := range v.QuietHours {
		if _, err := hhmm(q.Start); err != nil {
			return fmt.Errorf("quiet_hours[%d].start: %w", i, err)
		}
		if _, err := hhmm(q.End); err != nil {
			return fmt.Errorf("quiet_hours[%d].end: %w", i, err)
		}
		for _, d := range q.Days {
			if !slices.Contains(days, strings.ToLower(d)) {
				return fmt.Errorf("quiet_hours[%d]: unknown day %q", i, d)
			}
		}
	}
	return nil
}

func hhmm(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("want HH:MM, got %q", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Serving reports whether the node should accept work at time now, and why not.
func (v *Veto) Serving(now time.Time) (bool, string) {
	if v.Paused {
		return false, "paused by owner"
	}
	m := now.Hour()*60 + now.Minute()
	today := days[now.Weekday()]
	yesterday := days[(now.Weekday()+6)%7]
	for _, q := range v.QuietHours {
		s, _ := hhmm(q.Start)
		e, _ := hhmm(q.End)
		on := func(d string) bool {
			return len(q.Days) == 0 || slices.ContainsFunc(q.Days, func(x string) bool { return strings.EqualFold(x, d) })
		}
		switch {
		case s == e:
			continue
		case s < e && on(today) && m >= s && m < e:
			return false, "owner quiet hours"
		case s > e && ((on(today) && m >= s) || (on(yesterday) && m < e)):
			return false, "owner quiet hours"
		}
	}
	return true, ""
}

// ModelAllowed reports whether an upstream model id may be served.
func (v *Veto) ModelAllowed(id string) bool {
	return len(v.AllowedModels) == 0 || slices.Contains(v.AllowedModels, id)
}

// ErrDenied marks a request rejected by local policy.
var ErrDenied = errors.New("denied by local policy")

// Apply checks a chat request body and returns it with limits enforced
// (max_tokens clamped to the cap, and set when the caller omitted it).
func (v *Veto) Apply(body json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("%w: invalid body", ErrDenied)
	}
	var model string
	_ = json.Unmarshal(m["model"], &model)
	if !v.ModelAllowed(model) {
		return nil, fmt.Errorf("%w: model not allowed on this node", ErrDenied)
	}
	if v.MaxTokensCap > 0 {
		changed := false
		for _, k := range []string{"max_tokens", "max_completion_tokens"} {
			raw, ok := m[k]
			if !ok {
				continue
			}
			var n int
			if json.Unmarshal(raw, &n) == nil && n > v.MaxTokensCap {
				m[k] = json.RawMessage(fmt.Sprint(v.MaxTokensCap))
				changed = true
			}
		}
		if _, a := m["max_tokens"]; !a {
			if _, b := m["max_completion_tokens"]; !b {
				m["max_tokens"] = json.RawMessage(fmt.Sprint(v.MaxTokensCap))
				changed = true
			}
		}
		if changed {
			return json.Marshal(m)
		}
	}
	return body, nil
}

// Store holds the current Veto and reloads it from disk when the file changes.
type Store struct {
	path  string
	cur   atomic.Pointer[Veto]
	mtime time.Time
	log   *slog.Logger
}

// NewStore loads path (a missing file means the permissive default). An
// invalid file is an error at startup; later invalid edits keep the last good
// policy (fail closed to the previous owner decision, not open).
func NewStore(path string, log *slog.Logger) (*Store, error) {
	s := &Store{path: path, log: log}
	s.cur.Store(&Veto{})
	if path == "" {
		return s, nil
	}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Get() *Veto { return s.cur.Load() }

func (s *Store) reload() error {
	st, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.cur.Store(&Veto{})
		s.mtime = time.Time{}
		return nil
	}
	if err != nil {
		return err
	}
	if st.ModTime().Equal(s.mtime) {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var v Veto
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("%s: %w", s.path, err)
	}
	if err := v.Validate(); err != nil {
		return fmt.Errorf("%s: %w", s.path, err)
	}
	s.cur.Store(&v)
	s.mtime = st.ModTime()
	return nil
}

// Watch polls the file for changes until stop is closed.
func (s *Store) Watch(stop <-chan struct{}, every time.Duration) {
	if s.path == "" {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			before := s.mtime
			if err := s.reload(); err != nil {
				s.log.Warn("local policy invalid; keeping previous", "err", err)
			} else if !s.mtime.Equal(before) {
				s.log.Info("local policy reloaded", "path", s.path)
			}
		}
	}
}
