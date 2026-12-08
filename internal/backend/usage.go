package backend

import (
	"bytes"
	"encoding/json"

	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// UsageScanner extracts the OpenAI `usage` object from either a JSON body or
// an SSE stream, without retaining content. It only inspects complete lines
// that contain the bytes `"usage"`.
type UsageScanner struct {
	partial []byte
	Usage   *proto.Usage
}

const maxPartial = 256 << 10

func (u *UsageScanner) Write(p []byte) {
	data := p
	if len(u.partial) > 0 {
		data = append(u.partial, p...)
		u.partial = nil
	}
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		u.line(data[:i])
		data = data[i+1:]
	}
	if len(data) > 0 && len(data) < maxPartial {
		u.partial = append([]byte(nil), data...)
	}
}

// Flush handles a trailing line (non-streamed JSON bodies typically have none).
func (u *UsageScanner) Flush() {
	if len(u.partial) > 0 {
		u.line(u.partial)
		u.partial = nil
	}
}

func (u *UsageScanner) line(l []byte) {
	if !bytes.Contains(l, []byte(`"usage"`)) {
		return
	}
	l = bytes.TrimSpace(l)
	l = bytes.TrimPrefix(l, []byte("data:"))
	var m struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(bytes.TrimSpace(l), &m) == nil && m.Usage != nil {
		u.Usage = &proto.Usage{PromptTokens: m.Usage.PromptTokens, CompletionTokens: m.Usage.CompletionTokens}
	}
}
