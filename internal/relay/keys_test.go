package relay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/stark-shark/nodovi-agent/internal/keybox"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

type nopBackend struct{}

func (nopBackend) Kind() string { return "test" }
func (nopBackend) Do(context.Context, string, json.RawMessage, bool) (*http.Response, error) {
	return nil, io.EOF
}
func (nopBackend) Models(context.Context) ([]proto.Model, error) { return nil, nil }

// A fake relay: checks the hello carries the public key, answers keys.get
// with one envelope sealed to it and one sealed to someone else.
func TestProviderKeysDelivered(t *testing.T) {
	priv, _ := keybox.NewPrivateKey()
	k, _ := keybox.ParsePrivateKey(priv)
	other, _ := keybox.NewPrivateKey()
	ok, _ := keybox.ParsePrivateKey(other)

	gotHello := make(chan proto.Hello, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var h proto.Hello
		json.Unmarshal(b, &h)
		gotHello <- h
		w1, _ := json.Marshal(proto.Welcome{Type: proto.TWelcome, V: proto.Version, SessionID: "s", MaxConcurrency: 1})
		c.Write(ctx, websocket.MessageText, w1)
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				return
			}
			var env proto.Envelope
			json.Unmarshal(b, &env)
			if env.Type != proto.TKeysGet {
				continue
			}
			good, _ := keybox.Seal(h.EncKey, "node-1", "key-1", "sk-good-123456")
			bad, _ := keybox.Seal(keybox.PublicKey(ok), "node-1", "key-2", "sk-other-123456")
			out, _ := json.Marshal(proto.Keys{Type: proto.TKeys, Keys: []proto.DeliveredKey{
				{ID: "key-1", Provider: "openai", Label: "Default", Envelope: good},
				{ID: "key-2", Provider: "openai", Label: "Stolen", Envelope: bad},
			}})
			c.Write(ctx, websocket.MessageText, out)
		}
	}))
	defer srv.Close()

	store := &keybox.Store{}
	logs := &lockedBuf{}
	cl := New(Config{
		RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http"), NodeID: "node-1", Token: "ndvn_x",
		AgentVersion: "test", MaxConcurrency: 1, EncKey: k, Keys: store,
	}, nopBackend{}, slog.New(slog.NewTextHandler(logs, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { cl.Run(ctx); close(done) }()

	h := <-gotHello
	if h.EncKey != keybox.PublicKey(k) {
		t.Fatalf("hello enc_key %q", h.EncKey)
	}
	for !store.Received() {
		select {
		case <-ctx.Done():
			t.Fatal("keys never arrived")
		case <-time.After(10 * time.Millisecond):
		}
	}
	got, found := store.Lookup("Default")
	if !found || got.Secret() != "sk-good-123456" {
		t.Fatalf("delivered key missing: %v", got)
	}
	if _, found := store.Lookup("Stolen"); found {
		t.Fatal("kept a key sealed to another machine")
	}
	cancel()
	<-done
	if strings.Contains(logs.String(), "sk-good") {
		t.Fatal("secret logged")
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
