package relay

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/stark-shark/nodovi-agent/internal/notice"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// The relay sends "deprovisioned" and closes: the agent saves the notice,
// logs it and stops reconnecting (removed: never, until restarted).
func TestDeprovisionedFrameStopsReconnects(t *testing.T) {
	var dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if _, _, err := c.Read(ctx); err != nil { // hello
			return
		}
		wb, _ := json.Marshal(proto.Welcome{Type: proto.TWelcome, V: proto.Version, SessionID: "s", MaxConcurrency: 1})
		c.Write(ctx, websocket.MessageText, wb)
		db, _ := json.Marshal(proto.Deprovisioned{Type: proto.TDeprovisioned, Reason: "removed", Message: "ignored text"})
		c.Write(ctx, websocket.MessageText, db)
		c.Close(4003, "deprovisioned: removed")
	}))
	defer srv.Close()

	np := filepath.Join(t.TempDir(), "deprovisioned.json")
	logs := &lockedBuf{}
	cl := New(Config{
		RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http"), NodeID: "node-1", Token: "ndvn_x",
		AgentVersion: "test", BackoffMin: time.Millisecond, BackoffMax: 2 * time.Millisecond, NoticePath: np,
	}, nopBackend{}, slog.New(slog.NewTextHandler(logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { cl.Run(ctx); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	for notice.Load(np) == nil {
		if time.Now().After(deadline) {
			t.Fatal("notice never saved")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // a hammering loop would dial dozens of times by now
	if n := dials.Load(); n != 1 {
		t.Fatalf("dialed %d times after a removal", n)
	}
	if n := notice.Load(np); n.Reason != notice.Removed {
		t.Fatalf("reason %q", n.Reason)
	}
	if !strings.Contains(logs.String(), "removed from its Nodovi organization") || strings.Contains(logs.String(), "ignored text") {
		t.Fatalf("log: %s", logs.String())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run didn't return after cancel")
	}
}

// A refused handshake (org suspended) waits DeprovisionRetry between tries;
// a later successful connection clears the notice.
func TestRefusedHandshakeRetriesSlowly(t *testing.T) {
	var dials atomic.Int32
	var allow atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if !allow.Load() {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":"machine_deprovisioned","reason":"org_suspended","message":"x"}}`))
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		wb, _ := json.Marshal(proto.Welcome{Type: proto.TWelcome, V: proto.Version, SessionID: "s", MaxConcurrency: 1})
		c.Write(ctx, websocket.MessageText, wb)
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	np := filepath.Join(t.TempDir(), "deprovisioned.json")
	cl := New(Config{
		RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http"), NodeID: "node-1", Token: "ndvn_x",
		AgentVersion: "test", BackoffMin: time.Millisecond, BackoffMax: 2 * time.Millisecond,
		NoticePath: np, DeprovisionRetry: 300 * time.Millisecond,
	}, nopBackend{}, slog.New(slog.NewTextHandler(&lockedBuf{}, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { cl.Run(ctx); close(done) }()

	time.Sleep(150 * time.Millisecond)
	if n := dials.Load(); n != 1 {
		t.Fatalf("dialed %d times within the retry interval", n)
	}
	if n := notice.Load(np); n == nil || n.Reason != notice.OrgSuspended {
		t.Fatalf("notice %+v", n)
	}
	allow.Store(true) // organization restored
	deadline := time.Now().Add(5 * time.Second)
	for cl.Connects.Load() == 0 || notice.Load(np) != nil {
		if time.Now().After(deadline) {
			t.Fatal("never reconnected / notice not cleared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRefusalParsing(t *testing.T) {
	mk := func(code int, body string) *http.Response {
		return &http.Response{StatusCode: code, Body: httptestBody(body)}
	}
	if d := refusal(mk(401, `{"error":{"code":"machine_deprovisioned","reason":"removed"}}`)); d == nil || d.Reason != "removed" {
		t.Fatal("removed")
	}
	if d := refusal(mk(403, `{"error":{"code":"machine_deprovisioned","reason":"weird"}}`)); d == nil || d.Reason != "removed" {
		t.Fatal("unknown reason falls back to removed")
	}
	if refusal(mk(401, `{"error":{"code":"invalid_node_credential"}}`)) != nil {
		t.Fatal("plain 401 is not a deprovision")
	}
	if refusal(mk(503, `{"error":{"code":"machine_deprovisioned"}}`)) != nil {
		t.Fatal("only 401/403")
	}
	if refusal(nil) != nil {
		t.Fatal("nil response")
	}
}

func httptestBody(s string) *readCloser { return &readCloser{strings.NewReader(s)} }

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }

// "deleted": the notice is saved, OnDeleted runs once and the agent stops dialing.
func TestDeletedRunsOnDeletedOnce(t *testing.T) {
	var dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		wb, _ := json.Marshal(proto.Welcome{Type: proto.TWelcome, V: proto.Version, SessionID: "s", MaxConcurrency: 1})
		c.Write(ctx, websocket.MessageText, wb)
		db, _ := json.Marshal(proto.Deprovisioned{Type: proto.TDeprovisioned, Reason: "deleted"})
		c.Write(ctx, websocket.MessageText, db)
		c.Close(4003, "deprovisioned: deleted")
	}))
	defer srv.Close()

	np := filepath.Join(t.TempDir(), "deprovisioned.json")
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cl := New(Config{
		RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http"), NodeID: "node-1", Token: "ndvn_x",
		AgentVersion: "test", BackoffMin: time.Millisecond, BackoffMax: 2 * time.Millisecond, NoticePath: np,
		OnDeleted: func() { calls.Add(1); cancel() },
	}, nopBackend{}, slog.New(slog.NewTextHandler(&lockedBuf{}, nil)))
	done := make(chan struct{})
	go func() { cl.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after OnDeleted cancelled")
	}
	if calls.Load() != 1 || dials.Load() != 1 {
		t.Fatalf("OnDeleted %d times, %d dials", calls.Load(), dials.Load())
	}
	if n := notice.Load(np); n == nil || n.Reason != notice.Deleted {
		t.Fatalf("notice %+v", n)
	}
}
