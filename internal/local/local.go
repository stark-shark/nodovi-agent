// Package local serves the machine's control panel and the API the CLI uses
// while the agent runs. It listens on 127.0.0.1 only and every API call needs
// a random token kept in a file only this user can read (panel.json), so
// other users on the machine and web pages in a browser can't use it. The
// Host header is checked too, so a DNS-rebinding page can't reach it.
package local

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/notice"
	"github.com/stark-shark/nodovi-agent/internal/policy"
	"github.com/stark-shark/nodovi-agent/internal/pull"
)

//go:embed ui
var uiFS embed.FS

// DefaultPort is tried first; another free port is used if it's taken.
const DefaultPort = 47821

// State tells `nodovi open` and the CLI where the running agent listens.
type State struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

// DefaultStatePath is <config dir>/nodovi/panel.json.
func DefaultStatePath() string {
	if d := llama.DataDir(); d != "" {
		return filepath.Join(d, "panel.json")
	}
	return ""
}

// ReadState reads panel.json.
func ReadState(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil || s.Port == 0 || s.Token == "" {
		return nil, errors.New("panel state file is invalid")
	}
	return &s, nil
}

type Options struct {
	Manager   *manage.Manager
	Policy    *policy.Store
	StatePath string
	// NoticePath is where the relay's "deprovisioned" notice is kept (shown in the panel).
	NoticePath string
	Version    string
	Log        *slog.Logger
	Port       int // 0 = DefaultPort, falling back to any free port
}

// Serve runs the panel until ctx ends.
func Serve(ctx context.Context, o Options) error {
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	token := hex.EncodeToString(tok)
	port := o.Port
	if port == 0 {
		port = DefaultPort
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
	}
	port = ln.Addr().(*net.TCPAddr).Port
	if o.StatePath != "" {
		if err := writeState(o.StatePath, State{Port: port, Token: token, PID: os.Getpid()}); err != nil {
			ln.Close()
			return err
		}
		defer os.Remove(o.StatePath)
	}
	srv := &http.Server{Handler: Handler(o, token, port), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if o.Log != nil {
		o.Log.Info("local panel ready; open it with `nodovi open`", "addr", ln.Addr().String())
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func writeState(path string, s State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(s)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PanelStatus is GET /api/status.
type PanelStatus struct {
	manage.Status
	Version string `json:"version"`
	Remote  bool   `json:"remote"` // the dashboard may manage models
	Policy  string `json:"policy_path,omitempty"`
	// Deprovisioned is set when Nodovi disconnected this machine for good
	// (removed, or its organization suspended or deleted).
	Deprovisioned *PanelNotice `json:"deprovisioned,omitempty"`
}

// PanelNotice is the deprovision notice as the panel shows it.
type PanelNotice struct {
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// Handler is the panel's HTTP handler (exported for tests).
func Handler(o Options, token string, port int) http.Handler {
	hosts := map[string]bool{
		"127.0.0.1:" + strconv.Itoa(port): true,
		"localhost:" + strconv.Itoa(port): true,
	}
	static, _ := fs.Sub(uiFS, "ui")
	files := http.FileServer(http.FS(static))
	mux := http.NewServeMux()

	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			got := strings.TrimPrefix(r.Header.Get("authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				jsonErr(w, 401, "missing or wrong panel token; open the panel with `nodovi open`")
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/status", authed(func(w http.ResponseWriter, r *http.Request) {
		st := PanelStatus{Status: o.Manager.Status(), Version: o.Version, Remote: true}
		if n := notice.Load(o.NoticePath); n != nil {
			st.Deprovisioned = &PanelNotice{Reason: n.Reason, Message: notice.Human(n.Reason), At: n.At}
		}
		if o.Policy != nil {
			st.Remote = o.Policy.Get().RemoteModels()
		}
		writeJSON(w, st)
	}))
	mux.HandleFunc("PUT /api/settings", authed(func(w http.ResponseWriter, r *http.Request) {
		var s llama.Settings
		if !readJSON(w, r, &s) {
			return
		}
		c := o.Manager.Config()
		c.Llama = s
		if err := o.Manager.Apply(c, manage.FromLocal); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/pull", authed(func(w http.ResponseWriter, r *http.Request) {
		var s pull.Source
		if !readJSON(w, r, &s) {
			return
		}
		c := o.Manager.Config()
		for _, p := range c.Pull {
			if p.Key() == s.Key() {
				writeJSON(w, map[string]bool{"ok": true})
				return
			}
		}
		c.Pull = append(c.Pull, s)
		if err := o.Manager.Apply(c, manage.FromLocal); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("DELETE /api/models/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		if err := o.Manager.Delete(r.PathValue("id"), manage.FromLocal); err != nil {
			jsonErr(w, 400, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.Handle("GET /", files)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("x-content-type-options", "nosniff")
		h.Set("x-frame-options", "DENY")
		h.Set("referrer-policy", "no-referrer")
		h.Set("cache-control", "no-store")
		h.Set("content-security-policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' https://huggingface.co; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		mux.ServeHTTP(w, r)
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("content-type"), "application/json") {
		jsonErr(w, 415, "send JSON")
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		jsonErr(w, 400, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Client calls a running agent's panel API (used by the CLI).
type Client struct {
	State *State
	HTTP  *http.Client
}

// Dial finds the running agent, or returns an error if none is running.
func Dial(statePath string) (*Client, error) {
	s, err := ReadState(statePath)
	if err != nil {
		return nil, err
	}
	c := &Client{State: s, HTTP: &http.Client{Timeout: 10 * time.Second}}
	var st PanelStatus
	if err := c.Do(http.MethodGet, "/api/status", nil, &st); err != nil {
		return nil, err
	}
	return c, nil
}

// URL is the panel's address with the token in the fragment (never sent to
// the server or kept in history by the server).
func (c *Client) URL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/#%s", c.State.Port, c.State.Token)
}

func (c *Client) Do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", c.State.Port, path), rd)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+c.State.Token)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("the agent isn't answering: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&e)
		if e.Error == "" {
			e.Error = res.Status
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}
