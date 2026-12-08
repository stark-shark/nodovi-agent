// Package backend talks to the local inference server. Only allowlisted
// operations are exposed; callers can never choose a path or host.
package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"sync/atomic"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// opPaths is the complete operation allowlist.
var opPaths = map[string]string{
	proto.OpChatCompletions: "/v1/chat/completions",
}

// LlamaCpp is an adapter for llama.cpp's llama-server (single-model or router mode).
type LlamaCpp struct {
	base   *url.URL
	apiKey string // optional; llama-server --api-key
	hc     *http.Client
	router atomic.Bool // last model list came from router mode (per-model status)
}

func NewLlamaCpp(base *url.URL, apiKey string) *LlamaCpp {
	return &LlamaCpp{
		base:   base,
		apiKey: apiKey,
		hc: &http.Client{
			// Never follow redirects: the backend must not be able to point us elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				Proxy:                 nil, // loopback/LAN only; never via a proxy
				ResponseHeaderTimeout: 0,   // prompt processing can be long; deadline comes from ctx
				MaxIdleConnsPerHost:   8,
				IdleConnTimeout:       90 * time.Second,
			},
		},
	}
}

func (b *LlamaCpp) Kind() string { return "llama.cpp" }

func (b *LlamaCpp) newReq(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	u := *b.base
	u.Path = path
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	return req, nil
}

// Do performs an allowlisted operation. For streaming chat requests it asks the
// backend to include usage in the final chunk.
func (b *LlamaCpp) Do(ctx context.Context, op string, body json.RawMessage, stream bool) (*http.Response, error) {
	path, ok := opPaths[op]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrOpNotAllowed, op)
	}
	if stream {
		body = withIncludeUsage(body)
	}
	req, err := b.newReq(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return b.hc.Do(req)
}

var ErrOpNotAllowed = fmt.Errorf("operation not allowed")

func withIncludeUsage(body json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	if _, set := m["stream_options"]; set {
		return body
	}
	m["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// Models lists models from /v1/models. In router mode each entry has a status;
// in single-model mode the one model is loaded.
func (b *LlamaCpp) Models(ctx context.Context) ([]proto.Model, error) {
	req, err := b.newReq(ctx, http.MethodGet, "/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models: status %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID     string          `json:"id"`
			Status json.RawMessage `json:"status"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("models: %w", err)
	}
	models := make([]proto.Model, 0, len(out.Data))
	router := false
	for _, d := range out.Data {
		st := modelState(d.Status)
		router = router || st != ""
		models = append(models, proto.Model{ID: d.ID, Loaded: statusLoaded(d.Status), State: st})
	}
	b.router.Store(router)
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

func statusLoaded(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true // single-model mode
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s == "loaded"
	}
	var o struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.Value == "loaded"
	}
	return false
}

// modelState returns the router's state for a model ("" in single-model mode).
// A failed load is reported as "failed".
func modelState(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return clip(s)
	}
	var o struct {
		Value  string `json:"value"`
		Failed bool   `json:"failed"`
	}
	if json.Unmarshal(raw, &o) != nil {
		return ""
	}
	if o.Failed && o.Value != "loaded" && o.Value != "loading" {
		return "failed"
	}
	return clip(o.Value)
}

func clip(s string) string {
	if len(s) > 16 {
		return s[:16]
	}
	return s
}

// CanControlModels reports whether the backend can load and unload models
// (llama.cpp router mode, as seen in the last model list).
func (b *LlamaCpp) CanControlModels() bool { return b.router.Load() }

// ErrModelControl wraps a backend refusal of a load/unload.
var ErrModelControl = fmt.Errorf("model control failed")

// LoadModel / UnloadModel call the router's /models/load and /models/unload.
// The id must come from the backend's own model list (checked by the caller).
func (b *LlamaCpp) LoadModel(ctx context.Context, id string) error {
	return b.modelCtl(ctx, "/models/load", id)
}

func (b *LlamaCpp) UnloadModel(ctx context.Context, id string) error {
	return b.modelCtl(ctx, "/models/unload", id)
}

func (b *LlamaCpp) modelCtl(ctx context.Context, path, id string) error {
	body, _ := json.Marshal(map[string]string{"model": id})
	req, err := b.newReq(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := fmt.Sprintf("status %d", resp.StatusCode)
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("%w: %s", ErrModelControl, msg)
	}
	var ok struct {
		Success *bool `json:"success"`
	}
	if json.Unmarshal(raw, &ok) == nil && ok.Success != nil && !*ok.Success {
		return fmt.Errorf("%w: backend reported failure", ErrModelControl)
	}
	return nil
}
