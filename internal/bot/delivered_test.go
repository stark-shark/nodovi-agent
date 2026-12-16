package bot

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stark-shark/nodovi-agent/internal/keybox"
)

func withKeys(t *testing.T, ks ...keybox.Key) {
	t.Helper()
	prev := keys
	keys = &keybox.Store{}
	keys.Replace(ks)
	t.Cleanup(func() { keys = prev })
}

func TestDeliveredKeyValidation(t *testing.T) {
	if ValidateProviders(map[string]Provider{"openai": {NodoviKey: "Default", APIKeyEnv: "X"}}) == nil {
		t.Fatal("nodovi_key with api_key_env accepted")
	}
	if err := ValidateProviders(map[string]Provider{"openai": {NodoviKey: "Default"}}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveredKeyUsedPerCall(t *testing.T) {
	var auth []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("authorization"))
		w.Header().Set("content-type", "text/event-stream")
		io.WriteString(w, textReply("ok"))
	}))
	defer api.Close()

	// A custom (OpenAI-compatible) key carries its own address.
	withKeys(t)
	spec := Spec{Model: "openai:m", Approval: "auto"}
	model, err := NewModel(spec, map[string]Provider{"openai": {NodoviKey: "Team"}}, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Not delivered yet: a clear error, no request.
	err = Run(context.Background(), "b", spec, nil, model, hello, nil, newRecorder().emit)
	if err == nil || !strings.Contains(err.Error(), "isn't assigned to this machine") {
		t.Fatalf("expected not-assigned error, got %v", err)
	}
	if len(auth) != 0 {
		t.Fatal("request sent without a key")
	}
	// Delivered while running: the next call uses it.
	keys.Replace([]keybox.Key{keybox.NewKey("k1", "custom", "Team", api.URL+"/v1", "sk-delivered-1")})
	rec := newRecorder()
	if err := Run(context.Background(), "b", spec, nil, model, hello, nil, rec.emit); err != nil {
		t.Fatal(err)
	}
	if len(auth) != 1 || auth[0] != "Bearer sk-delivered-1" || rec.text() != "ok" {
		t.Fatalf("auth %v reply %q", auth, rec.text())
	}
}

func TestDeliveredKeyProviderMismatch(t *testing.T) {
	withKeys(t, keybox.NewKey("k1", "openai", "Default", "", "sk-x-123456"))
	p := Provider{NodoviKey: "Default"}
	if _, _, err := p.delivered("anthropic"); err == nil {
		t.Fatal("anthropic provider used an OpenAI key")
	}
	k, base, err := p.delivered("openai")
	if err != nil || k != "sk-x-123456" || base != "https://api.openai.com/v1" {
		t.Fatalf("%q %q %v", k, base, err)
	}
	withKeys(t, keybox.NewKey("k2", "openrouter", "Default", "", "sk-or-x"))
	if _, base, _ := p.delivered("openai"); base != "https://openrouter.ai/api/v1" {
		t.Fatalf("openrouter base %q", base)
	}
	// The machine's own base_url wins.
	p.BaseURL = "http://127.0.0.1:9/v1"
	if _, base, _ := p.delivered("openai"); base != p.BaseURL {
		t.Fatalf("policy base_url ignored: %q", base)
	}
}
