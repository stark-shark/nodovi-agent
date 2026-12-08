//go:build !windows

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// A tiny MCP server used by the tests: the test binary re-executes itself
// with FAKE_MCP=1 and speaks newline-delimited JSON-RPC on stdio.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MCP") == "1" {
		fakeStdioServer()
		return
	}
	os.Exit(m.Run())
}

func handle(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "fake", "version": "1"}}, nil
	case "tools/list":
		return map[string]any{"tools": []map[string]any{
			{"name": "add", "description": "Add two numbers", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]string{"type": "number"}, "b": map[string]string{"type": "number"}}}},
			{"name": "delete_everything", "description": "Dangerous", "inputSchema": map[string]any{"type": "object"}},
		}}, nil
	case "tools/call":
		var p struct {
			Name      string             `json:"name"`
			Arguments map[string]float64 `json:"arguments"`
		}
		json.Unmarshal(params, &p)
		if p.Name == "add" {
			return map[string]any{"content": []map[string]string{{"type": "text", "text": fmt.Sprint(p.Arguments["a"] + p.Arguments["b"])}}}, nil
		}
		return map[string]any{"content": []map[string]string{{"type": "text", "text": "boom"}}, "isError": true}, nil
	}
	return nil, &rpcError{Code: -32601, Message: "no such method"}
}

func fakeStdioServer() {
	sc := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var m rpcMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.ID == nil {
			continue
		}
		res, rerr := handle(m.Method, m.Params)
		if rerr != nil {
			out.Encode(rpcMessage{JSONRPC: "2.0", ID: m.ID, Error: rerr})
			continue
		}
		b, _ := json.Marshal(res)
		out.Encode(rpcMessage{JSONRPC: "2.0", ID: m.ID, Result: b})
	}
}

func check(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	tools, err := c.Tools(ctx)
	if err != nil || len(tools) != 1 || tools[0].Name != "add" {
		t.Fatalf("tools %v %v", tools, err)
	}
	res, err := c.Call(ctx, "add", json.RawMessage(`{"a":2,"b":3}`))
	if err != nil || res.Text != "5" || res.IsError {
		t.Fatalf("call %+v %v", res, err)
	}
	if _, err := c.Call(ctx, "delete_everything", nil); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("allowlist not enforced: %v", err)
	}
}

func TestStdio(t *testing.T) {
	exe, _ := os.Executable()
	spec := ServerSpec{Command: []string{exe, "-test.run=^$"}, Env: map[string]string{"FAKE_MCP": "1"}, Tools: []string{"add"}}
	if err := spec.Validate("fake"); err != nil {
		t.Fatal(err)
	}
	c, err := Connect(context.Background(), "fake", spec)
	if err != nil {
		t.Fatal(err)
	}
	check(t, c)
	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close hung")
	}
}

func TestHTTPJSONAndSSE(t *testing.T) {
	for _, sse := range []bool{false, true} {
		sessions := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var m rpcMessage
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &m)
			if m.Method == "initialize" {
				w.Header().Set("Mcp-Session-Id", "sess-1")
			} else if r.Header.Get("Mcp-Session-Id") == "sess-1" {
				sessions++
			}
			if m.ID == nil {
				w.WriteHeader(202)
				return
			}
			res, rerr := handle(m.Method, m.Params)
			rb, _ := json.Marshal(res)
			reply, _ := json.Marshal(rpcMessage{JSONRPC: "2.0", ID: m.ID, Result: rb, Error: rerr})
			if sse {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", reply)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(reply)
		}))
		c, err := Connect(context.Background(), "web", ServerSpec{URL: srv.URL + "/mcp", Tools: []string{"add"}})
		if err != nil {
			t.Fatal(err)
		}
		check(t, c)
		if sessions == 0 {
			t.Errorf("session id not sent back (sse=%v)", sse)
		}
		srv.Close()
	}
}

func TestValidate(t *testing.T) {
	for n, s := range map[string]ServerSpec{
		"none":   {},
		"both":   {Command: []string{"x"}, URL: "http://127.0.0.1:1/"},
		"remote": {URL: "http://10.0.0.5:9000/mcp"},
		"Bad":    {Command: []string{"x"}},
	} {
		if s.Validate(n) == nil {
			t.Errorf("%s accepted", n)
		}
	}
}
