// Package enroll implements device-code enrollment (`nodovi up`) and the
// local credential file it produces.
package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Credentials identify this machine to the relay. The token is a secret.
type Credentials struct {
	APIURL    string    `json:"api_url"`
	NodeID    string    `json:"node_id"`
	NodeToken string    `json:"node_token"`
	CreatedAt time.Time `json:"created_at"`
	// EncKey is this machine's private key for provider-key delivery
	// (base64url X25519). Secret; never sent anywhere.
	EncKey string `json:"enc_key,omitempty"`
}

// DefaultPath is <user config dir>/nodovi/credentials.json.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "nodovi", "credentials.json")
}

var ErrNoCredentials = errors.New("no saved credentials")

func Load(path string) (*Credentials, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoCredentials
	}
	if err != nil {
		return nil, err
	}
	var c Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.APIURL == "" || c.NodeID == "" || c.NodeToken == "" {
		return nil, fmt.Errorf("%s: incomplete credentials", path)
	}
	return &c, nil
}

// Save writes credentials readable only by the current user (0600, dir 0700).
// TODO(phase 1): prefer the OS keychain where available.
func Save(path string, c *Credentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func Remove(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ValidateAPIURL requires https://, except http:// to a loopback host (local dev).
func ValidateAPIURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil {
		return nil, err
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("api url: must be scheme://host[:port][/path]")
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		ip := net.ParseIP(u.Hostname())
		if u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
			return u, nil
		}
		return nil, fmt.Errorf("api url: http:// only allowed to loopback; use https://")
	default:
		return nil, fmt.Errorf("api url: scheme must be https")
	}
}

// RelayURL derives the agent WebSocket endpoint from the API URL.
func RelayURL(api *url.URL) string {
	u := *api
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/agent/connect"
	return u.String()
}

// Client runs the device-code flow against the relay.
type Client struct {
	API  *url.URL
	HTTP *http.Client
	Out  io.Writer // human-readable instructions
	// Poll overrides the server-suggested interval (tests).
	Poll time.Duration
}

type startResp struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	ExpiresAt               string `json:"expires_at"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	Interval                int    `json:"interval"`
}

type pollResp struct {
	Status    string `json:"status"`
	NodeID    string `json:"node_id"`
	NodeToken string `json:"node_token"`
}

var (
	userCodeRE = regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)
	nodeIDRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

var ErrExpired = errors.New("the code expired before it was approved; run `nodovi up` again")

func (c *Client) post(ctx context.Context, path string, body any, out any) error {
	b, _ := json.Marshal(body)
	u := *c.API
	u.Path = strings.TrimRight(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &HTTPError{Status: resp.StatusCode, Message: msg}
	}
	return json.Unmarshal(data, out)
}

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

// Enroll starts device-code enrollment, prints instructions to c.Out and
// polls until the user approves the code in the dashboard.
func (c *Client) Enroll(ctx context.Context, info map[string]string) (*Credentials, error) {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	var s startResp
	if err := c.post(ctx, "/agent/enroll/start", info, &s); err != nil {
		return nil, fmt.Errorf("starting enrollment: %w", err)
	}
	if !userCodeRE.MatchString(s.UserCode) || s.DeviceCode == "" {
		return nil, fmt.Errorf("unexpected enrollment response from server")
	}
	link := s.VerificationURIComplete
	if link == "" {
		link = s.VerificationURI
	}
	fmt.Fprintf(c.Out, "\n  To connect this machine, open:\n\n    %s\n\n  and confirm this code:  %s\n\n  Waiting for approval…\n\n", link, s.UserCode)

	interval := time.Duration(s.Interval) * time.Second
	if interval < time.Second {
		interval = 3 * time.Second
	}
	if c.Poll > 0 {
		interval = c.Poll
	}
	deadline := time.Now().Add(16 * time.Minute)
	if t, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil {
		deadline = t.Add(5 * time.Second)
	}

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return nil, ErrExpired
		}
		var p pollResp
		if err := c.post(ctx, "/agent/enroll/poll", map[string]string{"device_code": s.DeviceCode}, &p); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Status == http.StatusTooManyRequests {
				interval *= 2
				continue
			}
			if errors.As(err, &he) && he.Status < 500 {
				return nil, fmt.Errorf("polling enrollment: %w", err)
			}
			continue // transient: keep polling
		}
		switch p.Status {
		case "pending":
			continue
		case "approved":
			if !nodeIDRE.MatchString(p.NodeID) || !strings.HasPrefix(p.NodeToken, "ndvn_") {
				return nil, fmt.Errorf("unexpected credentials from server")
			}
			return &Credentials{APIURL: c.API.String(), NodeID: p.NodeID, NodeToken: p.NodeToken, CreatedAt: time.Now().UTC()}, nil
		default:
			return nil, ErrExpired
		}
	}
}
