package bot

import (
	"github.com/stark-shark/nodovi-agent/internal/keybox"

	"bufio"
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
	"strings"
	"time"
)

// Provider is a cloud model provider the owner has turned on in the policy
// file. A bot uses it by naming its model "<provider>:<model id>":
//
//	"providers": {
//	  "anthropic": {"api_key_env": "ANTHROPIC_API_KEY"},
//	  "openai":    {"api_key_file": "/etc/nodovi/openai.key"}
//	},
//
// or, for a key the organization assigned to this machine in the dashboard
// (delivered encrypted to this machine, held in memory only):
//
//	"openai": {"nodovi_key": "<key label>"}
//
// The "openai" provider speaks the OpenAI-compatible API, so a delivered
// OpenRouter, Groq, Mistral, Gemini or custom key works through it too.
//
//	"bots": {
//	  "claude": {"model": "anthropic:claude-opus-5-5", "mcp": ["files"]}
//	}
//
// The key is read on this machine at call time and sent only to that
// provider.
type Provider struct {
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	APIKeyFile string `json:"api_key_file,omitempty"`
	// NodoviKey names a provider key (by its label in the dashboard) that
	// the organization assigned to this machine.
	NodoviKey string `json:"nodovi_key,omitempty"`
	// BaseURL overrides the provider's API address (an https URL, or http on
	// loopback for a local proxy or tests).
	BaseURL string `json:"base_url,omitempty"`
	// MaxTokens bounds each model call (default 32000; the owner's
	// max_tokens_cap still applies on top).
	MaxTokens int `json:"max_tokens,omitempty"`
}

// CloudProviders are the providers a bot can name. Anything else, including
// model ids that contain a colon (e.g. "qwen3:14b"), is a local model.
var CloudProviders = []string{"anthropic", "openai"}

const defaultCloudMaxTokens = 32000

// SplitModel splits "anthropic:claude-opus-5-5" into ("anthropic",
// "claude-opus-5-5"). Local models return ("local", id); a "local:" prefix is
// optional.
func SplitModel(s string) (provider, model string) {
	if p, m, ok := strings.Cut(s, ":"); ok {
		if p == "local" {
			return "local", m
		}
		for _, c := range CloudProviders {
			if p == c {
				return p, m
			}
		}
	}
	return "local", s
}

func (p Provider) validate(name string) error {
	known := false
	for _, c := range CloudProviders {
		known = known || c == name
	}
	if !known {
		return fmt.Errorf("provider %q: must be one of %s", name, strings.Join(CloudProviders, ", "))
	}
	set := 0
	for _, v := range []string{p.APIKeyEnv, p.APIKeyFile, p.NodoviKey} {
		if v != "" {
			set++
		}
	}
	if set > 1 {
		return fmt.Errorf("provider %q: set only one of api_key_env, api_key_file or nodovi_key", name)
	}
	// Anthropic may use none: the SDK then finds ANTHROPIC_API_KEY or an
	// `ant auth login` profile on this machine.
	if name != "anthropic" && set == 0 {
		return fmt.Errorf("provider %q: set api_key_env, api_key_file or nodovi_key", name)
	}
	if len(p.NodoviKey) > 80 {
		return fmt.Errorf("provider %q: nodovi_key is a key label, or <provider>/<label>", name)
	}
	if p.MaxTokens < 0 || p.MaxTokens > 128000 {
		return fmt.Errorf("provider %q: max_tokens must be 0-128000", name)
	}
	if p.BaseURL != "" {
		u, err := url.Parse(p.BaseURL)
		if err != nil || u.Host == "" {
			return fmt.Errorf("provider %q: invalid base_url", name)
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
			return fmt.Errorf("provider %q: base_url must be https (http only on loopback)", name)
		}
	}
	return nil
}

// ValidateProviders checks the policy's providers section.
func ValidateProviders(ps map[string]Provider) error {
	for name, p := range ps {
		if err := p.validate(name); err != nil {
			return err
		}
	}
	return nil
}

func isLoopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// openAICompatible are the dashboard providers a policy "openai" provider can
// use, with their API addresses ("custom" keys carry their own).
var openAICompatible = map[string]string{
	"openai":     "https://api.openai.com/v1",
	"openrouter": "https://openrouter.ai/api/v1",
	"groq":       "https://api.groq.com/openai/v1",
	"mistral":    "https://api.mistral.ai/v1",
	"google":     "https://generativelanguage.googleapis.com/v1beta/openai",
	"xai":        "https://api.x.ai/v1",
	"custom":     "",
}

// delivered returns the assigned key named by NodoviKey and the API address
// to use with it (the policy's base_url wins when set).
func (p Provider) delivered(name string) (key, base string, err error) {
	usable := func(prov string) bool {
		if name == "anthropic" {
			return prov == "anthropic"
		}
		_, ok := openAICompatible[prov]
		return ok
	}
	k, err := keys.Find(p.NodoviKey, usable)
	if errors.Is(err, keybox.ErrAmbiguous) {
		return "", "", fmt.Errorf("several provider keys are labelled %q; name one as \"<provider>/<label>\", e.g. \"openrouter/%s\"", p.NodoviKey, p.NodoviKey)
	}
	if err != nil {
		return "", "", fmt.Errorf("the provider key %q isn't assigned to this machine yet (assign it in the dashboard under API keys → Provider keys)", p.NodoviKey)
	}
	switch name {
	case "anthropic":
		if k.Provider != "anthropic" {
			return "", "", fmt.Errorf("the provider key %q is a %s key, not an Anthropic key", p.NodoviKey, k.Provider)
		}
	default:
		def, ok := openAICompatible[k.Provider]
		if !ok {
			return "", "", fmt.Errorf("the provider key %q is a %s key, which the %s provider can't use", p.NodoviKey, k.Provider, name)
		}
		base = def
		if k.Provider == "custom" {
			base = k.BaseURL
		}
	}
	if p.BaseURL != "" {
		base = p.BaseURL
	}
	if k.Secret() == "" || strings.ContainsAny(k.Secret(), "\r\n") {
		return "", "", fmt.Errorf("the provider key %q is empty or malformed", p.NodoviKey)
	}
	return k.Secret(), base, nil
}

func (p Provider) apiKey(name string) (string, error) {
	if p.NodoviKey != "" {
		k, _, err := p.delivered(strings.ToLower(name))
		return k, err
	}
	var k string
	if p.APIKeyEnv != "" {
		k = os.Getenv(p.APIKeyEnv)
		if k == "" {
			return "", fmt.Errorf("the %s API key is not set on this machine (environment variable %s)", name, p.APIKeyEnv)
		}
	} else {
		b, err := os.ReadFile(p.APIKeyFile)
		if err != nil {
			return "", fmt.Errorf("the %s API key file can't be read on this machine", name)
		}
		k = strings.TrimSpace(string(b))
	}
	if k == "" || strings.ContainsAny(k, "\r\n") {
		return "", fmt.Errorf("the %s API key on this machine is empty or malformed", name)
	}
	return k, nil
}

func (p Provider) maxTokens(capTokens int) int {
	n := p.MaxTokens
	if n == 0 {
		n = defaultCloudMaxTokens
	}
	if capTokens > 0 && capTokens < n {
		n = capTokens
	}
	return n
}

// Streamer sends an OpenAI-compatible chat completion body and returns the
// streaming response. The local backend (with the owner's veto applied) is one.
type Streamer interface {
	Stream(ctx context.Context, body json.RawMessage) (*http.Response, error)
}

// NewModel returns the brain for a bot: the local backend, or a cloud
// provider the owner configured. maxTokensCap is the owner's max_tokens_cap
// (0 = none).
func NewModel(spec Spec, providers map[string]Provider, local Streamer, maxTokensCap int) (Model, error) {
	provider, id := SplitModel(spec.Model)
	if provider == "local" {
		return &openAIModel{model: id, post: local.Stream, label: "local model"}, nil
	}
	p, ok := providers[provider]
	if !ok {
		return nil, fmt.Errorf("provider %q is not turned on in this machine's policy", provider)
	}
	switch provider {
	case "openai":
		return newOpenAICloud(p, id, maxTokensCap), nil
	case "anthropic":
		return newAnthropic(p, id, spec.Effort, maxTokensCap), nil
	}
	return nil, fmt.Errorf("unknown provider %q", provider)
}

// --- OpenAI-compatible chat completions (local backend and OpenAI) -------

type openAIModel struct {
	model string
	label string // for error messages: "local model", "OpenAI"
	post  func(ctx context.Context, body json.RawMessage) (*http.Response, error)
	// cloud only
	maxTokens int
}

var cloudHTTP = &http.Client{Timeout: 10 * time.Minute}

func newOpenAICloud(p Provider, model string, maxTokensCap int) *openAIModel {
	m := &openAIModel{model: model, label: "OpenAI", maxTokens: p.maxTokens(maxTokensCap)}
	m.post = func(ctx context.Context, body json.RawMessage) (*http.Response, error) {
		// Resolved per call: a delivered key can arrive, change or go away
		// while the agent runs.
		base := p.BaseURL
		var key string
		var err error
		if p.NodoviKey != "" {
			key, base, err = p.delivered("openai")
		} else {
			key, err = p.apiKey("OpenAI")
		}
		if err != nil {
			return nil, err
		}
		base = strings.TrimRight(base, "/")
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("authorization", "Bearer "+key)
		req.Header.Set("content-type", "application/json")
		return cloudHTTP.Do(req)
	}
	return m
}

func (m *openAIModel) body(req StepRequest) json.RawMessage {
	msgs := []map[string]any{}
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, t := range req.Turns {
		switch t.Role {
		case "user":
			msgs = append(msgs, map[string]any{"role": "user", "content": t.Text})
		case "assistant":
			m := map[string]any{"role": "assistant", "content": t.Text}
			if len(t.Calls) > 0 {
				calls := make([]map[string]any, 0, len(t.Calls))
				for _, c := range t.Calls {
					calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]string{"name": c.Name, "arguments": c.Args}})
				}
				m["tool_calls"] = calls
			}
			msgs = append(msgs, m)
		case "tool":
			for _, r := range t.Results {
				msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": r.CallID, "content": r.Content})
			}
		}
	}
	body := map[string]any{"model": m.model, "messages": msgs, "stream": true, "stream_options": map[string]any{"include_usage": true}}
	if m.maxTokens > 0 {
		body["max_completion_tokens"] = m.maxTokens
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.Schema,
			}})
		}
		body["tools"] = tools
	}
	b, _ := json.Marshal(body)
	return b
}

// Step runs one model call, forwarding text deltas as they arrive and
// accumulating streamed tool-call fragments.
func (m *openAIModel) Step(ctx context.Context, req StepRequest, onText func(string)) (*StepResult, error) {
	resp, err := m.post(ctx, m.body(req))
	if err != nil {
		return nil, fmt.Errorf("%s unavailable: %w", m.label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("%s error (HTTP %d): %s", m.label, resp.StatusCode, truncate(string(msg), 300))
	}
	res := &StepResult{}
	var text strings.Builder
	byIndex := map[int]*ToolCall{}
	order := []int{}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(line[5:])
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *Usage `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil {
			res.Usage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil && *ch.Delta.Content != "" {
				text.WriteString(*ch.Delta.Content)
				onText(*ch.Delta.Content)
			}
			for _, tc := range ch.Delta.ToolCalls {
				c, ok := byIndex[tc.Index]
				if !ok {
					c = &ToolCall{}
					byIndex[tc.Index] = c
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					c.ID = tc.ID
				}
				c.Name += tc.Function.Name
				c.Args += tc.Function.Arguments
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	res.Text = text.String()
	for i, idx := range order {
		c := byIndex[idx]
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d", i)
		}
		if strings.TrimSpace(c.Args) == "" {
			c.Args = "{}"
		}
		res.Calls = append(res.Calls, *c)
	}
	return res, nil
}

var errRefused = errors.New("the model declined this request")

// keys is where delivered provider keys are looked up (tests swap it).
var keys = keybox.Default
