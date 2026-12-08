package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stark-shark/nodovi-agent/internal/mcp"
)

func TestSplitModel(t *testing.T) {
	cases := map[string][2]string{
		"qwen3-14b":                 {"local", "qwen3-14b"},
		"qwen3:14b":                 {"local", "qwen3:14b"}, // ollama-style tag, not a provider
		"local:qwen3:14b":           {"local", "qwen3:14b"},
		"anthropic:claude-opus-5-5": {"anthropic", "claude-opus-5-5"},
		"openai:some-model":         {"openai", "some-model"},
	}
	for in, want := range cases {
		p, m := SplitModel(in)
		if p != want[0] || m != want[1] {
			t.Errorf("%s: got %s %s", in, p, m)
		}
	}
}

func TestProviderAndBrainValidation(t *testing.T) {
	bad := map[string]Provider{
		"gemini":    {APIKeyEnv: "X"},
		"openai":    {},
		"anthropic": {APIKeyEnv: "A", APIKeyFile: "/f"},
	}
	for name, p := range bad {
		if ValidateProviders(map[string]Provider{name: p}) == nil {
			t.Errorf("%s: invalid provider accepted", name)
		}
	}
	for _, u := range []string{"http://example.com", "ftp://x", "not a url"} {
		if ValidateProviders(map[string]Provider{"openai": {APIKeyEnv: "K", BaseURL: u}}) == nil {
			t.Errorf("base_url %q accepted", u)
		}
	}
	ok := map[string]Provider{"anthropic": {}, "openai": {APIKeyEnv: "K", BaseURL: "http://127.0.0.1:9/v1"}}
	if err := ValidateProviders(ok); err != nil {
		t.Fatal(err)
	}

	if (Spec{Model: "anthropic:claude-opus-5-5"}).Validate("b", nil, nil) == nil {
		t.Error("cloud bot without its provider accepted")
	}
	if (Spec{Model: "anthropic:"}).Validate("b", nil, ok) == nil {
		t.Error("empty model id accepted")
	}
	if (Spec{Model: "m", Effort: "high"}).Validate("b", nil, ok) == nil {
		t.Error("effort on a local bot accepted")
	}
	if (Spec{Model: "anthropic:claude-opus-5-5", Effort: "turbo"}).Validate("b", nil, ok) == nil {
		t.Error("unknown effort accepted")
	}
	if err := (Spec{Model: "anthropic:claude-opus-5-5", Effort: "medium"}).Validate("b", nil, ok); err != nil {
		t.Error(err)
	}
}

func TestMissingKeyIsAClearError(t *testing.T) {
	m, err := NewModel(Spec{Model: "openai:x"}, map[string]Provider{"openai": {APIKeyEnv: "NODOVI_TEST_UNSET_KEY"}}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Step(context.Background(), StepRequest{Turns: []Turn{{Role: "user", Text: "hi"}}}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "NODOVI_TEST_UNSET_KEY") {
		t.Fatalf("got %v", err)
	}
}

// A cloud brain still runs its tools here: the OpenAI fake asks for calc.add,
// the local MCP server answers, and the answer goes back to "OpenAI".
func TestOpenAICloudBotUsesLocalTools(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	step := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("authorization") != "Bearer sk-test-123" {
			http.Error(w, "bad request "+r.URL.Path, 401)
			return
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		step++
		n := step
		mu.Unlock()
		w.Header().Set("content-type", "text/event-stream")
		if n == 1 {
			io.WriteString(w, toolReply("calc__add", `{"a":2,"b":3}`))
		} else {
			io.WriteString(w, textReply("It is 5."))
		}
	}))
	defer api.Close()
	t.Setenv("NODOVI_TEST_OPENAI_KEY", "sk-test-123")
	providers := map[string]Provider{"openai": {APIKeyEnv: "NODOVI_TEST_OPENAI_KEY", BaseURL: api.URL + "/v1"}}
	spec := Spec{Model: "openai:gpt-test", MCP: []string{"calc"}, Approval: "auto"}
	model, err := NewModel(spec, providers, nil, 500)
	if err != nil {
		t.Fatal(err)
	}
	rec := newRecorder()
	servers, _ := fakeMCP(t)
	if err := Run(context.Background(), "b", spec, servers, model, hello, nil, rec.emit); err != nil {
		t.Fatal(err)
	}
	if rec.text() != "It is 5." {
		t.Fatalf("reply %q (%v)", rec.text(), rec.types())
	}
	if bodies[0]["model"] != "gpt-test" || bodies[0]["max_completion_tokens"] != float64(500) {
		t.Fatalf("first body: model=%v max=%v", bodies[0]["model"], bodies[0]["max_completion_tokens"])
	}
	msgs := bodies[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["content"] != "5" {
		t.Fatalf("tool result not sent back: %v", last)
	}
}

// --- Anthropic ----------------------------------------------------------

type fakeClaude struct {
	mu       sync.Mutex
	requests []map[string]any
	headers  []http.Header
	replies  []string
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/messages" {
		http.Error(w, "not found", 404)
		return
	}
	var b map[string]any
	json.NewDecoder(r.Body).Decode(&b)
	f.mu.Lock()
	f.requests = append(f.requests, b)
	f.headers = append(f.headers, r.Header.Clone())
	reply := f.replies[0]
	f.replies = f.replies[1:]
	f.mu.Unlock()
	w.Header().Set("content-type", "text/event-stream")
	io.WriteString(w, reply)
}

func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var m map[string]any
		json.Unmarshal([]byte(e), &m)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", m["type"], e)
	}
	return b.String()
}

const msgStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":4,"cache_creation_input_tokens":0}}}`

func claudeToolUse() string {
	return sse(msgStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Let me add. "}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"calc__add","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":2,"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"b\":3}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`)
}

func claudeText(s string) string {
	return sse(msgStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+fmt.Sprintf("%q", s)+`}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`)
}

func claudeSetup(t *testing.T, replies ...string) (*fakeClaude, map[string]Provider) {
	f := &fakeClaude{replies: replies}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "anthropic.key")
	os.WriteFile(keyFile, []byte("sk-ant-test\n"), 0o600)
	return f, map[string]Provider{"anthropic": {APIKeyFile: keyFile, BaseURL: srv.URL}}
}

func TestClaudeBotToolLoop(t *testing.T) {
	f, providers := claudeSetup(t, claudeToolUse(), claudeText("The answer is 5."))
	spec := Spec{Model: "anthropic:claude-opus-5-5", System: "Be brief.", MCP: []string{"calc"}, Approval: "auto", Effort: "medium"}
	model, err := NewModel(spec, providers, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec := newRecorder()
	history := []Message{{Role: "assistant", Content: "Hi! How can I help?"}, {Role: "user", Content: "what is 2+3?"}}
	servers, _ := fakeMCP(t)
	if err := Run(context.Background(), "b", spec, servers, model, history, nil, rec.emit); err != nil {
		t.Fatal(err)
	}
	if rec.text() != "Let me add. The answer is 5." {
		t.Fatalf("reply %q %v", rec.text(), rec.types())
	}
	done := rec.events[len(rec.events)-1]
	if done.Type != "done" || done.Usage.PromptTokens != 28 || done.Usage.CompletionTokens != 25 {
		t.Fatalf("usage %+v", done.Usage)
	}

	h := f.headers[0]
	if h.Get("authorization") != "Bearer sk-ant-test" || !strings.Contains(h.Get("anthropic-beta"), "server-side-fallback-2026-07-01") {
		t.Fatalf("headers: auth set=%v beta=%q", h.Get("authorization") != "", h.Get("anthropic-beta"))
	}
	first := f.requests[0]
	if first["model"] != "claude-opus-5-5" || first["fallbacks"] != "default" || first["cache_control"] == nil {
		t.Fatalf("request: %v", first)
	}
	if oc, _ := first["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Fatalf("effort: %v", first["output_config"])
	}
	if sys := first["system"].([]any); sys[0].(map[string]any)["text"] != "Be brief." {
		t.Fatalf("system: %v", sys)
	}
	tool := first["tools"].([]any)[0].(map[string]any)
	if tool["name"] != "calc__add" || tool["input_schema"].(map[string]any)["type"] != "object" {
		t.Fatalf("tool: %v", tool)
	}
	// The leading assistant greeting is dropped: Claude conversations start with the person.
	if msgs := first["messages"].([]any); len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Fatalf("messages: %v", msgs)
	}

	// Step two sends Claude's own turn back unchanged (thinking signature
	// included), then the tool result.
	msgs := f.requests[1]["messages"].([]any)
	asst := msgs[1].(map[string]any)["content"].([]any)
	if asst[0].(map[string]any)["type"] != "thinking" || asst[0].(map[string]any)["signature"] != "sig-abc" {
		t.Fatalf("thinking block not preserved: %v", asst)
	}
	res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if res["type"] != "tool_result" || res["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result: %v", res)
	}
}

func TestClaudeRefusalRunsNoTools(t *testing.T) {
	refusal := sse(msgStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"calc__add","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`)
	_, providers := claudeSetup(t, refusal)
	spec := Spec{Model: "anthropic:claude-haiku-5-5", MCP: []string{"calc"}, Approval: "auto"}
	model, _ := NewModel(spec, providers, nil, 0)
	servers, calls := fakeMCP(t)
	err := Run(context.Background(), "b", spec, servers, model, hello, nil, newRecorder().emit)
	if err != errRefused {
		t.Fatalf("got %v", err)
	}
	if *calls != 0 {
		t.Fatalf("a tool ran after a refusal (%d calls)", *calls)
	}
}

func TestClaudeNoFallbackForOtherModels(t *testing.T) {
	f, providers := claudeSetup(t, claudeText("hi"))
	spec := Spec{Model: "anthropic:claude-haiku-5-5"}
	model, _ := NewModel(spec, providers, nil, 1000)
	if err := Run(context.Background(), "b", spec, nil, model, hello, nil, newRecorder().emit); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.requests[0]["fallbacks"]; ok || f.requests[0]["max_tokens"] != float64(1000) {
		t.Fatalf("request: %v", f.requests[0])
	}
}

var _ = mcp.ServerSpec{}

func (r *recorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, e := range r.events {
		if e.Type == "text" {
			b.WriteString(e.Delta)
		}
	}
	return b.String()
}
