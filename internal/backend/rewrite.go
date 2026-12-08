package backend

import (
	"bytes"
	"encoding/json"
)

// ModelRewriter replaces the `model` field in backend responses (JSON body or
// SSE `data:` lines) with the public alias, so callers never see the upstream
// model name or, for llama-server without --alias, a local file path.
// It emits only complete lines and holds back a partial trailing line.
type ModelRewriter struct {
	alias   json.RawMessage
	partial []byte
}

const maxRewriteLine = 1 << 20

func NewModelRewriter(alias string) *ModelRewriter {
	if alias == "" {
		return nil
	}
	b, _ := json.Marshal(alias)
	return &ModelRewriter{alias: b}
}

// Write consumes backend bytes and returns bytes safe to forward.
func (r *ModelRewriter) Write(p []byte) []byte {
	if r == nil {
		return p
	}
	data := append(r.partial, p...)
	r.partial = nil
	last := bytes.LastIndexByte(data, '\n')
	if last < 0 {
		if len(data) > maxRewriteLine {
			// Pathological line: drop the field-level rewrite rather than buffer unboundedly.
			return r.rewriteLine(data)
		}
		r.partial = data
		return nil
	}
	complete, rest := data[:last+1], data[last+1:]
	if len(rest) > 0 {
		r.partial = append([]byte(nil), rest...)
	}
	var out bytes.Buffer
	for len(complete) > 0 {
		i := bytes.IndexByte(complete, '\n')
		out.Write(r.rewriteLine(complete[:i]))
		out.WriteByte('\n')
		complete = complete[i+1:]
	}
	return out.Bytes()
}

// Flush returns the rewritten trailing partial line (e.g. a non-streamed JSON body).
func (r *ModelRewriter) Flush() []byte {
	if r == nil || len(r.partial) == 0 {
		return nil
	}
	b := r.rewriteLine(r.partial)
	r.partial = nil
	return b
}

func (r *ModelRewriter) rewriteLine(line []byte) []byte {
	prefix := []byte{}
	payload := line
	if bytes.HasPrefix(line, []byte("data:")) {
		prefix = []byte("data: ")
		payload = bytes.TrimSpace(line[len("data:"):])
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte(`"model"`)) {
		return line
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return line
	}
	if _, ok := m["model"]; !ok {
		return line
	}
	m["model"] = r.alias
	b, err := json.Marshal(m)
	if err != nil {
		return line
	}
	return append(prefix, b...)
}
