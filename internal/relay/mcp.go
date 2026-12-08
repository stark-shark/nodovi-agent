package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/stark-shark/nodovi-agent/internal/mcp"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// MCP tunnelling: a cloud agent calls an MCP server the owner exposed. The
// relay speaks MCP to the caller and forwards only tools/list and tools/call
// here. This side is authoritative: only servers with "expose" and only the
// tools listed there are reachable, whatever the relay sends.

const maxMCPConcurrent = 16

// Errors are JSON-RPC error objects; the relay adds jsonrpc/id.
const (
	rpcInvalidParams = -32602
	rpcMethodMissing = -32601
	rpcInternal      = -32603
)

type mcpReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *mcpReplyError  `json:"error,omitempty"`
}

type mcpReplyError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *session) acceptMCP(ctx context.Context, r proto.Req) {
	reject := func(code, msg string, status int) {
		_ = s.send(ctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg, Status: status})
	}
	var call proto.MCPRPC
	if err := json.Unmarshal(r.Body, &call); err != nil || call.Server == "" {
		reject(proto.ErrBadRequest, "invalid mcp.rpc request", 400)
		return
	}
	veto := s.c.cfg.Policy.Get()
	spec, ok := veto.MCPServers[call.Server]
	if !ok || spec.Expose == nil {
		reject(proto.ErrMCPNotFound, "no MCP server named "+strconv.Quote(call.Server)+" is exposed on this machine", 404)
		return
	}
	if ok, why := veto.Serving(time.Now()); !ok {
		reject(proto.ErrBackendUnavailable, "node unavailable: "+why, 503)
		return
	}
	deadline := time.Duration(r.DeadlineMS) * time.Millisecond
	if deadline <= 0 || deadline > s.c.cfg.MaxDeadline {
		deadline = s.c.cfg.MaxDeadline
	}

	s.mu.Lock()
	if s.mcpReqs >= maxMCPConcurrent {
		s.mu.Unlock()
		reject(proto.ErrOverloaded, "too many MCP calls in progress on this machine", 429)
		return
	}
	if _, dup := s.reqs[r.RID]; dup {
		s.mu.Unlock()
		return
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	s.reqs[r.RID] = cancel
	s.mcpReqs++
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.mcpReqs--
			s.mu.Unlock()
			s.finish(r.RID)
		}()
		s.handleMCP(ctx, rctx, r.RID, call, spec)
	}()
}

func (s *session) handleMCP(sctx, rctx context.Context, rid string, call proto.MCPRPC, spec mcp.ServerSpec) {
	t0 := time.Now()
	log := s.c.log.With("rid", rid, "mcp_server", call.Server, "method", call.Method)
	reply := s.mcpCall(rctx, call, spec)
	if errors.Is(rctx.Err(), context.Canceled) && sctx.Err() == nil {
		return // the caller went away
	}
	if errors.Is(rctx.Err(), context.DeadlineExceeded) {
		reply = mcpReply{Error: &mcpReplyError{Code: rpcInternal, Message: "the MCP server didn't answer in time"}}
	}
	b, _ := json.Marshal(reply)
	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: rid, Status: 200, ContentType: "application/json"}); err != nil {
		return
	}
	// Frames are bounded by the relay's message limit; split large results,
	// never inside a UTF-8 sequence (that would corrupt the text).
	seq := 0
	for _, part := range splitUTF8(b, 128<<10) {
		seq++
		_ = s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: rid, Seq: seq, Data: string(part)})
	}
	_ = s.send(sctx, proto.End{Type: proto.TEnd, RID: rid, Timings: proto.Timings{TotalMS: time.Since(t0).Milliseconds()}})
	// Never log arguments or results.
	log.Info("mcp call", "ok", reply.Error == nil, "ms", time.Since(t0).Milliseconds())
}

func (s *session) mcpCall(ctx context.Context, call proto.MCPRPC, spec mcp.ServerSpec) mcpReply {
	fail := func(code int, msg string) mcpReply { return mcpReply{Error: &mcpReplyError{Code: code, Message: msg}} }
	if call.Method != "tools/list" && call.Method != "tools/call" {
		return fail(rpcMethodMissing, "method not supported: "+call.Method)
	}
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if call.Method == "tools/call" {
		if json.Unmarshal(call.Params, &p) != nil || p.Name == "" {
			return fail(rpcInvalidParams, "tools/call needs a tool name")
		}
		if !spec.Exposed(p.Name) {
			return fail(rpcInvalidParams, "unknown tool: "+p.Name)
		}
		if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
			var obj map[string]json.RawMessage
			if json.Unmarshal(p.Arguments, &obj) != nil {
				return fail(rpcInvalidParams, "arguments must be an object")
			}
		}
	}

	c, err := s.c.mcpPool.Get(ctx, call.Server, spec)
	if err != nil {
		s.c.log.Warn("mcp server unavailable", "mcp_server", call.Server, "err", err)
		return fail(rpcInternal, "the MCP server on the machine couldn't be started")
	}
	if call.Method == "tools/list" {
		tools, err := c.Tools(ctx)
		if err != nil {
			return s.mcpFailure(call.Server, c, err)
		}
		list := make([]json.RawMessage, 0, len(tools))
		for _, t := range tools {
			if spec.Exposed(t.Name) {
				list = append(list, t.Raw)
			}
		}
		b, _ := json.Marshal(map[string]any{"tools": list})
		return mcpReply{Result: b}
	}
	raw, err := c.CallRaw(ctx, p.Name, p.Arguments)
	if err != nil {
		return s.mcpFailure(call.Server, c, err)
	}
	return mcpReply{Result: raw}
}

func (s *session) mcpFailure(server string, c *mcp.Client, err error) mcpReply {
	var rpc *mcp.RPCError
	switch {
	case errors.As(err, &rpc):
		// The server's own error for the caller's request.
		msg := rpc.Message
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return mcpReply{Error: &mcpReplyError{Code: rpc.Code, Message: msg}}
	case errors.Is(err, mcp.ErrResultTooLarge):
		return mcpReply{Error: &mcpReplyError{Code: rpcInternal, Message: "the tool's result is larger than 1 MiB"}}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return mcpReply{Error: &mcpReplyError{Code: rpcInternal, Message: "the MCP server didn't answer in time"}}
	default:
		s.c.mcpPool.Drop(server, c)
		s.c.log.Warn("mcp server failed", "mcp_server", server, "err", err)
		return mcpReply{Error: &mcpReplyError{Code: rpcInternal, Message: "the MCP server on the machine failed"}}
	}
}

// splitUTF8 cuts b into pieces of at most n bytes, each ending on a rune boundary.
func splitUTF8(b []byte, n int) [][]byte {
	var out [][]byte
	for len(b) > n {
		j := n
		for j > 0 && !utf8.RuneStart(b[j]) {
			j--
		}
		if j == 0 {
			j = n
		}
		out = append(out, b[:j])
		b = b[j:]
	}
	if len(b) > 0 || len(out) == 0 {
		out = append(out, b)
	}
	return out
}
