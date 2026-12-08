// Package mcp is a minimal Model Context Protocol client for MCP servers the
// machine owner configures locally (stdio commands or loopback HTTP). It
// supports what the built-in bot needs: initialize, tools/list, tools/call.
//
// Security model: like harnesses, MCP servers are defined only in the owner's
// local policy file; the cloud can name them but never supply commands or URLs.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const ProtocolVersion = "2025-03-26"

// ServerSpec is one MCP server in the policy file:
//
//	"mcp_servers": {
//	  "files": {"command": ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/home/me/notes"]},
//	  "db":    {"url": "http://127.0.0.1:9000/mcp"}
//	}
type ServerSpec struct {
	Command []string          `json:"command,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	// Tools limits which tools are exposed (empty = all the server lists).
	Tools []string `json:"tools,omitempty"`
	// Expose makes the server reachable by cloud agents through the relay
	// (POST /v1/mcp/<machine>/<server>), limited to the tools listed here.
	// Off unless set; API keys also need access granted in the dashboard.
	Expose *Expose `json:"expose,omitempty"`
}

// Expose lists the tools remote callers may see and call. ["*"] means every
// tool allowed by Tools. There is no approval step for remote calls, so list
// only tools that are safe to run unattended.
type Expose struct {
	Tools []string `json:"tools"`
}

// Exposed reports whether remote callers may use the tool.
func (s ServerSpec) Exposed(tool string) bool {
	if s.Expose == nil {
		return false
	}
	for _, t := range s.Expose.Tools {
		if t == "*" || t == tool {
			return (ServerSpec{Tools: s.Tools}).toolAllowed(tool)
		}
	}
	return false
}

func (s ServerSpec) toolAllowed(tool string) bool {
	if len(s.Tools) == 0 {
		return true
	}
	for _, t := range s.Tools {
		if t == tool {
			return true
		}
	}
	return false
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func (s ServerSpec) Validate(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("mcp server %q: name must match %s", name, nameRE)
	}
	if (len(s.Command) == 0) == (s.URL == "") {
		return fmt.Errorf("mcp server %q: set exactly one of command or url", name)
	}
	if s.Expose != nil {
		if len(s.Expose.Tools) == 0 {
			return fmt.Errorf("mcp server %q: expose.tools must list the tools remote callers may use (or [\"*\"])", name)
		}
		for _, t := range s.Expose.Tools {
			if t != "*" && len(s.Tools) > 0 && !s.toolAllowed(t) {
				return fmt.Errorf("mcp server %q: exposed tool %q is not in tools", name, t)
			}
		}
	}
	if s.URL != "" {
		u, err := url.Parse(s.URL)
		if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
			return fmt.Errorf("mcp server %q: url must be http://127.0.0.1:<port>/... (loopback only)", name)
		}
	}
	return nil
}

// Tool is a tool as listed by a server.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	// Raw is the tool exactly as the server listed it (title, annotations, ...).
	Raw json.RawMessage `json:"-"`
}

// CallResult is the outcome of tools/call, flattened to text for the model.
type CallResult struct {
	Text    string
	IsError bool
}

// RPCError is a JSON-RPC error returned by the MCP server itself.
type RPCError struct {
	Method  string
	Code    int
	Message string
}

func (e *RPCError) Error() string { return e.Method + ": " + e.Message }

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type transport interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string, params any) error
	close()
}

// Client talks to one MCP server.
type Client struct {
	name  string
	spec  ServerSpec
	t     transport
	tools []Tool
}

const maxResultBytes = 256 << 10

// Connect starts (stdio) or contacts (HTTP) the server and performs the handshake.
func Connect(ctx context.Context, name string, spec ServerSpec) (*Client, error) {
	var t transport
	var err error
	if spec.URL != "" {
		t = newHTTPTransport(spec.URL)
	} else {
		t, err = newStdioTransport(spec)
		if err != nil {
			return nil, err
		}
	}
	c := &Client{name: name, spec: spec, t: t}
	init := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "nodovi-agent", "version": "1"},
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := t.call(hctx, "initialize", init); err != nil {
		t.close()
		return nil, fmt.Errorf("mcp %s: initialize: %w", name, err)
	}
	_ = t.notify(hctx, "notifications/initialized", map[string]any{})
	return c, nil
}

func (c *Client) Close() { c.t.close() }

// Tools lists the server's tools, filtered by the owner's allowlist.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	if c.tools != nil {
		return c.tools, nil
	}
	var all []Tool
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.t.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("mcp %s: tools/list: %w", c.name, err)
		}
		for _, r := range res.Tools {
			var t Tool
			if json.Unmarshal(r, &t) == nil && t.Name != "" {
				t.Raw = r
				all = append(all, t)
			}
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	out := all[:0]
	for _, t := range all {
		if c.allowed(t.Name) {
			out = append(out, t)
		}
	}
	c.tools = out
	return out, nil
}

func (c *Client) allowed(tool string) bool { return c.spec.toolAllowed(tool) }

// MaxRawResultBytes bounds a tools/call result passed through to a remote caller.
const MaxRawResultBytes = 1 << 20

// ErrResultTooLarge is returned by CallRaw for results over MaxRawResultBytes.
var ErrResultTooLarge = errors.New("tool result is too large")

// CallRaw invokes a tool and returns the server's result unchanged (content
// blocks, structuredContent, isError), for remote callers that speak MCP.
func (c *Client) CallRaw(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
	if !c.allowed(tool) {
		return nil, fmt.Errorf("tool %q is not enabled on this machine", tool)
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	raw, err := c.t.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxRawResultBytes {
		return nil, ErrResultTooLarge
	}
	return raw, nil
}

// Dead reports whether the connection has failed (the server exited).
func (c *Client) Dead() bool {
	if st, ok := c.t.(*stdioTransport); ok {
		select {
		case <-st.done:
			return true
		default:
		}
	}
	return false
}

// Call invokes a tool. Tools outside the owner's allowlist are refused here
// too, whatever the model asks for.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (*CallResult, error) {
	if !c.allowed(tool) {
		return nil, fmt.Errorf("tool %q is not enabled on this machine", tool)
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	raw, err := c.t.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return nil, err
	}
	var res struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			MimeType string          `json:"mimeType"`
			Resource json.RawMessage `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("mcp %s: tools/call: %w", c.name, err)
	}
	var b strings.Builder
	for _, p := range res.Content {
		switch p.Type {
		case "text":
			b.WriteString(p.Text)
		case "resource":
			b.Write(p.Resource)
		default:
			fmt.Fprintf(&b, "[%s content omitted]", p.Type)
		}
		b.WriteString("\n")
		if b.Len() > maxResultBytes {
			break
		}
	}
	text := strings.TrimRight(b.String(), "\n")
	if len(text) > maxResultBytes {
		text = text[:maxResultBytes] + "\n[truncated]"
	}
	return &CallResult{Text: text, IsError: res.IsError}, nil
}

// ---- stdio transport --------------------------------------------------------

type stdioTransport struct {
	cmd     *exec.Cmd
	stop    context.CancelFunc
	stdin   io.WriteCloser
	wmu     sync.Mutex
	nextID  atomic.Int64
	mu      sync.Mutex
	waiters map[int64]chan rpcMessage
	done    chan struct{}
	err     error
}

func newStdioTransport(spec ServerSpec) (*stdioTransport, error) {
	pctx, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, spec.Command[0], spec.Command[1:]...)
	cmd.Dir = spec.Dir
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for _, k := range []string{"LANG", "TMPDIR", "USER", "SYSTEMROOT", "APPDATA", "LOCALAPPDATA", "USERPROFILE"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	configureProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		stop()
		return nil, fmt.Errorf("starting mcp server: %w", err)
	}
	t := &stdioTransport{cmd: cmd, stop: stop, stdin: stdin, waiters: map[int64]chan rpcMessage{}, done: make(chan struct{})}
	go t.readLoop(stdout)
	return t, nil
}

func (t *stdioTransport) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var m rpcMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Method != "" && m.ID != nil {
			// A server-initiated request (sampling, roots, elicitation): not supported.
			_ = t.write(rpcMessage{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{Code: -32601, Message: "not supported by this client"}})
			continue
		}
		if m.ID == nil {
			continue // notification
		}
		var id int64
		if json.Unmarshal(*m.ID, &id) != nil {
			continue
		}
		t.mu.Lock()
		ch := t.waiters[id]
		delete(t.waiters, id)
		t.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
	t.mu.Lock()
	t.err = errors.New("mcp server exited")
	t.mu.Unlock()
	close(t.done)
}

func (t *stdioTransport) write(m rpcMessage) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err = t.stdin.Write(append(b, '\n'))
	return err
}

func (t *stdioTransport) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	rawID := json.RawMessage(fmt.Sprint(id))
	p, _ := json.Marshal(params)
	ch := make(chan rpcMessage, 1)
	t.mu.Lock()
	if t.err != nil {
		t.mu.Unlock()
		return nil, t.err
	}
	t.waiters[id] = ch
	t.mu.Unlock()
	if err := t.write(rpcMessage{JSONRPC: "2.0", ID: &rawID, Method: method, Params: p}); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, &RPCError{Method: method, Code: m.Error.Code, Message: m.Error.Message}
		}
		return m.Result, nil
	case <-t.done:
		return nil, errors.New("mcp server exited")
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.waiters, id)
		t.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (t *stdioTransport) notify(_ context.Context, method string, params any) error {
	p, _ := json.Marshal(params)
	return t.write(rpcMessage{JSONRPC: "2.0", Method: method, Params: p})
}

func (t *stdioTransport) close() {
	_ = t.stdin.Close()
	t.stop() // CommandContext kills the server (its whole process group on Unix)
	select {
	case <-t.done:
	case <-time.After(3 * time.Second):
	}
	_ = t.cmd.Wait()
}

// ---- streamable HTTP transport ----------------------------------------------

type httpTransport struct {
	url     string
	hc      *http.Client
	nextID  atomic.Int64
	mu      sync.Mutex
	session string
}

func newHTTPTransport(u string) *httpTransport {
	return &httpTransport{url: u, hc: &http.Client{
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (t *httpTransport) post(ctx context.Context, m rpcMessage) (*http.Response, error) {
	b, _ := json.Marshal(m)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	t.mu.Lock()
	if t.session != "" {
		req.Header.Set("Mcp-Session-Id", t.session)
	}
	t.mu.Unlock()
	resp, err := t.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		t.mu.Lock()
		t.session = s
		t.mu.Unlock()
	}
	return resp, nil
}

func (t *httpTransport) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	rawID := json.RawMessage(fmt.Sprint(id))
	p, _ := json.Marshal(params)
	resp, err := t.post(ctx, rpcMessage{JSONRPC: "2.0", ID: &rawID, Method: method, Params: p})
	if err != nil {
		return nil, fmt.Errorf("mcp server not reachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
	}
	var m rpcMessage
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		found := false
		sc := bufio.NewScanner(io.LimitReader(resp.Body, 8<<20))
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			var cand rpcMessage
			if json.Unmarshal([]byte(strings.TrimSpace(line[5:])), &cand) == nil && cand.ID != nil && string(*cand.ID) == string(rawID) {
				m, found = cand, true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: no response in event stream", method)
		}
	} else if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if m.Error != nil {
		return nil, &RPCError{Method: method, Code: m.Error.Code, Message: m.Error.Message}
	}
	return m.Result, nil
}

func (t *httpTransport) notify(ctx context.Context, method string, params any) error {
	p, _ := json.Marshal(params)
	resp, err := t.post(ctx, rpcMessage{JSONRPC: "2.0", Method: method, Params: p})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (t *httpTransport) close() {}
