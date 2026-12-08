//go:build !windows

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExposeRules(t *testing.T) {
	s := ServerSpec{Command: []string{"x"}, Tools: []string{"add", "sub"}, Expose: &Expose{Tools: []string{"add"}}}
	if err := s.Validate("calc"); err != nil {
		t.Fatal(err)
	}
	if !s.Exposed("add") || s.Exposed("sub") || s.Exposed("delete_everything") {
		t.Fatal("exposed set wrong")
	}
	if (ServerSpec{Command: []string{"x"}}).Exposed("add") {
		t.Fatal("not exposed without expose")
	}
	star := ServerSpec{Command: []string{"x"}, Tools: []string{"add"}, Expose: &Expose{Tools: []string{"*"}}}
	if !star.Exposed("add") || star.Exposed("sub") {
		t.Fatal("* must stay within tools")
	}
	if err := (ServerSpec{Command: []string{"x"}, Expose: &Expose{}}).Validate("calc"); err == nil || !strings.Contains(err.Error(), "expose.tools") {
		t.Fatalf("empty expose list: %v", err)
	}
	if err := (ServerSpec{Command: []string{"x"}, Tools: []string{"add"}, Expose: &Expose{Tools: []string{"sub"}}}).Validate("calc"); err == nil {
		t.Fatal("exposing a tool outside tools must fail")
	}
}

func TestPoolReusesAndReconnects(t *testing.T) {
	exe, _ := os.Executable()
	spec := ServerSpec{Command: []string{exe, "-test.run=^$"}, Env: map[string]string{"FAKE_MCP": "1"}, Expose: &Expose{Tools: []string{"add"}}}
	p := NewPool(time.Minute)
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c1, err := p.Get(ctx, "calc", spec)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c1.CallRaw(ctx, "add", json.RawMessage(`{"a":1,"b":2}`))
	if err != nil || !strings.Contains(string(raw), `"text":"3"`) {
		t.Fatalf("raw %s %v", raw, err)
	}
	tools, _ := c1.Tools(ctx)
	if len(tools) != 2 || !strings.Contains(string(tools[0].Raw), `"inputSchema"`) {
		t.Fatalf("raw tools %+v", tools)
	}
	if _, err := c1.CallRaw(ctx, "nope", nil); err != nil {
		t.Fatalf("server-side unknown tools come back as results: %v", err)
	}
	if c2, _ := p.Get(ctx, "calc", spec); c2 != c1 {
		t.Fatal("expected the same connection")
	}
	// Changed spec -> new connection.
	spec2 := spec
	spec2.Tools = []string{"add"}
	c3, err := p.Get(ctx, "calc", spec2)
	if err != nil || c3 == c1 {
		t.Fatalf("expected a fresh connection: %v", err)
	}
	if _, err := c3.CallRaw(ctx, "delete_everything", nil); err == nil {
		t.Fatal("tools allowlist applies to raw calls")
	}
	// Dropped -> reconnects.
	p.Drop("calc", c3)
	c4, err := p.Get(ctx, "calc", spec2)
	if err != nil || c4 == c3 {
		t.Fatalf("expected reconnect after drop: %v", err)
	}
	// Idle reaping.
	p.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	p.Reap()
	p.now = time.Now
	if c5, _ := p.Get(ctx, "calc", spec2); c5 == c4 {
		t.Fatal("idle connection should have been closed")
	}
	// A server that can't start reports an error and isn't cached.
	bad := ServerSpec{Command: []string{"/nonexistent/mcp-server"}}
	if _, err := p.Get(ctx, "bad", bad); err == nil {
		t.Fatal("expected start error")
	}
	if _, err := p.Get(ctx, "bad", bad); err == nil {
		t.Fatal("expected start error again")
	}
}

func TestRPCErrorIsTyped(t *testing.T) {
	exe, _ := os.Executable()
	c, err := Connect(context.Background(), "calc", ServerSpec{Command: []string{exe, "-test.run=^$"}, Env: map[string]string{"FAKE_MCP": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.t.call(context.Background(), "resources/list", map[string]any{})
	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Code != -32601 {
		t.Fatalf("want RPCError, got %v", err)
	}
}
