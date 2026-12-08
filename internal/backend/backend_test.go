package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestUsageScannerSSESplitAcrossWrites(t *testing.T) {
	var u UsageScanner
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
	for i := 0; i < len(stream); i += 5 { // split mid-line
		u.Write([]byte(stream[i:min(i+5, len(stream))]))
	}
	u.Flush()
	if u.Usage == nil || u.Usage.PromptTokens != 7 || u.Usage.CompletionTokens != 3 {
		t.Fatalf("usage = %+v", u.Usage)
	}
}

func TestUsageScannerJSONBody(t *testing.T) {
	var u UsageScanner
	u.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`))
	u.Flush()
	if u.Usage == nil || u.Usage.CompletionTokens != 2 {
		t.Fatalf("usage = %+v", u.Usage)
	}
}

func TestUsageScannerNoUsageIsNil(t *testing.T) {
	var u UsageScanner
	u.Write([]byte("data: {\"choices\":[]}\n\n"))
	u.Flush()
	if u.Usage != nil {
		t.Fatal("fabricated usage")
	}
}

func TestWithIncludeUsage(t *testing.T) {
	out := withIncludeUsage(json.RawMessage(`{"model":"m","stream":true}`))
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["stream_options"].(map[string]any)["include_usage"] != true {
		t.Fatalf("got %s", out)
	}
	keep := withIncludeUsage(json.RawMessage(`{"stream_options":{"include_usage":false}}`))
	if string(keep) != `{"stream_options":{"include_usage":false}}` {
		t.Fatalf("caller's stream_options overwritten: %s", keep)
	}
}

func TestStatusLoaded(t *testing.T) {
	cases := map[string]bool{``: true, `"loaded"`: true, `"unloaded"`: false, `{"value":"loaded"}`: true, `{"value":"loading"}`: false}
	for in, want := range cases {
		if got := statusLoaded(json.RawMessage(in)); got != want {
			t.Errorf("%q: got %v", in, got)
		}
	}
}

func TestModelRewriterSSE(t *testing.T) {
	rw := NewModelRewriter("my-alias")
	in := "data: {\"model\":\"/home/me/models/secret.gguf\",\"choices\":[]}\n\ndata: [DONE]\n\n"
	var out []byte
	for i := 0; i < len(in); i += 7 {
		out = append(out, rw.Write([]byte(in[i:min(i+7, len(in))]))...)
	}
	out = append(out, rw.Flush()...)
	s := string(out)
	if strings.Contains(s, "secret.gguf") || !strings.Contains(s, `"model":"my-alias"`) || !strings.Contains(s, "data: [DONE]\n\n") {
		t.Fatalf("got %q", s)
	}
}

func TestModelRewriterJSONBody(t *testing.T) {
	rw := NewModelRewriter("a")
	out := append(rw.Write([]byte(`{"model":"tiny","usage":{}}`)), rw.Flush()...)
	if !strings.Contains(string(out), `"model":"a"`) || strings.Contains(string(out), "tiny") {
		t.Fatalf("got %s", out)
	}
}

func TestModelRewriterNilPassthrough(t *testing.T) {
	var rw *ModelRewriter = NewModelRewriter("")
	if string(rw.Write([]byte("x"))) != "x" || rw.Flush() != nil {
		t.Fatal("nil rewriter must pass through")
	}
}

func TestModelStateAndRouterControl(t *testing.T) {
	var loads []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[
				{"id":"a","status":{"value":"loaded"}},
				{"id":"b","status":{"value":"unloaded","failed":true,"exit_code":1}},
				{"id":"c","status":{"value":"loading"}},
				{"id":"d","status":"sleeping"}]}`)
		case "/models/load", "/models/unload":
			var body struct{ Model string }
			json.NewDecoder(r.Body).Decode(&body)
			loads = append(loads, r.URL.Path+" "+body.Model)
			if body.Model == "bad" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"code":400,"message":"model not found"}}`)
				return
			}
			io.WriteString(w, `{"success":true}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	b := NewLlamaCpp(u, "")
	if b.CanControlModels() {
		t.Fatal("router mode assumed before any model list")
	}
	ms, err := b.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "loaded", "b": "failed", "c": "loading", "d": "sleeping"}
	for _, m := range ms {
		if m.State != want[m.ID] {
			t.Errorf("%s: state %q, want %q", m.ID, m.State, want[m.ID])
		}
		if m.Loaded != (m.ID == "a") {
			t.Errorf("%s: loaded %v", m.ID, m.Loaded)
		}
	}
	if !b.CanControlModels() {
		t.Fatal("router mode not detected")
	}
	if err := b.LoadModel(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if err := b.UnloadModel(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	err = b.LoadModel(context.Background(), "bad")
	if !errors.Is(err, ErrModelControl) || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(loads, ","); got != "/models/load c,/models/unload a,/models/load bad" {
		t.Fatalf("calls = %s", got)
	}
}

func TestSingleModelModeHasNoControl(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"only"}]}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	b := NewLlamaCpp(u, "")
	ms, err := b.Models(context.Background())
	if err != nil || len(ms) != 1 || !ms[0].Loaded || ms[0].State != "" {
		t.Fatalf("models = %+v, %v", ms, err)
	}
	if b.CanControlModels() {
		t.Fatal("single-model mode must not offer model control")
	}
}
