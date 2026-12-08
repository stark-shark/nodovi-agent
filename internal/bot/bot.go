// Package bot is Nodovi's built-in chat bot: a small tool-using loop that
// runs entirely on the owner's machine with the local model and the owner's
// MCP servers. The cloud sends the conversation and receives a stream of
// events; tool calls that need approval wait for the person's decision.
package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/mcp"
)

// Spec is one bot in the policy file:
//
//	"bots": {
//	  "assistant": {
//	    "model": "qwen3-14b",                    // or "anthropic:claude-opus-5-5", "openai:<model>"
//	    "system": "You are a helpful assistant for my home lab.",
//	    "mcp": ["files", "homeassistant"],
//	    "approval": "ask",                       // "ask" (default) or "auto"
//	    "allow_tools": ["files.read_file"],      // run without asking even in "ask"
//	    "max_steps": 8,
//	    "effort": "medium"                       // Claude only: low|medium|high|xhigh|max
//	  }
//	}
type Spec struct {
	Model      string   `json:"model"`
	System     string   `json:"system,omitempty"`
	MCP        []string `json:"mcp,omitempty"`
	Approval   string   `json:"approval,omitempty"`
	AllowTools []string `json:"allow_tools,omitempty"`
	MaxSteps   int      `json:"max_steps,omitempty"`
	Effort     string   `json:"effort,omitempty"`
}

// Brain is where the bot's model runs: "local" or a cloud provider name.
func (s Spec) Brain() string {
	p, _ := SplitModel(s.Model)
	return p
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func (s Spec) Validate(name string, servers map[string]mcp.ServerSpec, providers map[string]Provider) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("bot %q: name must match %s", name, nameRE)
	}
	if s.Model == "" {
		return fmt.Errorf("bot %q: model is required", name)
	}
	if s.Approval != "" && s.Approval != "ask" && s.Approval != "auto" {
		return fmt.Errorf("bot %q: approval must be ask or auto", name)
	}
	if brain := s.Brain(); brain != "local" {
		if _, ok := providers[brain]; !ok {
			return fmt.Errorf("bot %q: uses %s, which needs \"providers\": {\"%s\": {...}} in the policy", name, brain, brain)
		}
		if _, id := SplitModel(s.Model); id == "" {
			return fmt.Errorf("bot %q: model id is missing after %q", name, brain+":")
		}
	}
	switch s.Effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("bot %q: effort must be low, medium, high, xhigh or max", name)
	}
	if s.Effort != "" && s.Brain() != "anthropic" {
		return fmt.Errorf("bot %q: effort applies only to anthropic models", name)
	}
	if s.MaxSteps < 0 || s.MaxSteps > 50 {
		return fmt.Errorf("bot %q: max_steps must be 0-50", name)
	}
	for _, m := range s.MCP {
		if _, ok := servers[m]; !ok {
			return fmt.Errorf("bot %q: unknown mcp server %q", name, m)
		}
	}
	return nil
}

func (s Spec) maxSteps() int {
	if s.MaxSteps > 0 {
		return s.MaxSteps
	}
	return 8
}

// needsApproval reports whether a tool ("server.tool") must be approved by the person.
func (s Spec) needsApproval(tool string) bool {
	if s.Approval == "auto" {
		return false
	}
	for _, t := range s.AllowTools {
		if t == tool {
			return false
		}
	}
	return true
}

// Message is a visible chat message sent by the cloud (text only).
type Message struct {
	Role    string `json:"role"` // user | assistant
	Content string `json:"content"`
}

// Event is streamed to the cloud as `data: <json>` lines.
type Event struct {
	Type    string          `json:"type"` // text | tool_call | approval | tool_result | done | error
	Delta   string          `json:"delta,omitempty"`
	CallID  string          `json:"call_id,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Args    string          `json:"args,omitempty"`
	OK      *bool           `json:"ok,omitempty"`
	Preview string          `json:"preview,omitempty"`
	Usage   *Usage          `json:"usage,omitempty"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Extra   json.RawMessage `json:"extra,omitempty"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Model is the bot's brain: one model call that may answer with text, ask
// for tool calls, or both. Text is passed to onText as it streams. The
// implementations are the local OpenAI-compatible backend and the cloud
// providers in providers.go; the loop itself never sees a wire format.
type Model interface {
	Step(ctx context.Context, req StepRequest, onText func(string)) (*StepResult, error)
}

// ToolDef is a tool offered to the model.
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// ToolCall is a tool call the model asked for. Args is the JSON object as text.
type ToolCall struct{ ID, Name, Args string }

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Turn is one entry of the conversation given to a model.
type Turn struct {
	Role    string       // user | assistant | tool
	Text    string       // user/assistant text
	Calls   []ToolCall   // assistant: tool calls it made
	Results []ToolResult // tool: results, in call order
	// native is the provider's own copy of an assistant turn from this bot
	// turn (for example Claude's thinking blocks, which must be sent back
	// unchanged). Other providers ignore it.
	native any
}

type StepRequest struct {
	System string
	Turns  []Turn
	Tools  []ToolDef
}

type StepResult struct {
	Text   string
	Calls  []ToolCall
	Usage  *Usage
	native any
}

// Decision is a person's answer to an approval request.
type Decision struct {
	CallID string
	Allow  bool
}

const (
	approvalWait  = 10 * time.Minute
	previewLen    = 400
	maxArgsShown  = 2000
	maxMessageLen = 20_000
	maxHistory    = 100
)

// Run executes one turn: the reply to the last user message.
func Run(ctx context.Context, name string, spec Spec, servers map[string]mcp.ServerSpec, model Model,
	history []Message, decisions <-chan Decision, emit func(Event)) error {

	if len(history) == 0 || history[len(history)-1].Role != "user" {
		return errors.New("the conversation must end with a user message")
	}
	if len(history) > maxHistory {
		history = history[len(history)-maxHistory:]
	}

	// Connect the bot's MCP servers for this turn.
	type toolRef struct {
		client *mcp.Client
		server string
		tool   string
	}
	tools := map[string]toolRef{} // model-facing name -> server tool
	var toolDefs []ToolDef
	for _, sname := range spec.MCP {
		c, err := mcp.Connect(ctx, sname, servers[sname])
		if err != nil {
			emit(Event{Type: "error", Code: "tool_unavailable", Message: fmt.Sprintf("tool server %q is not available", sname)})
			continue
		}
		defer c.Close()
		list, err := c.Tools(ctx)
		if err != nil {
			continue
		}
		for _, t := range list {
			fn := sanitizeToolName(sname + "__" + t.Name)
			tools[fn] = toolRef{client: c, server: sname, tool: t.Name}
			params := t.InputSchema
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			toolDefs = append(toolDefs, ToolDef{Name: fn, Description: t.Description, Schema: params})
		}
	}

	turns := make([]Turn, 0, len(history)+2*spec.maxSteps())
	for _, m := range history {
		if (m.Role != "user" && m.Role != "assistant") || len(m.Content) > maxMessageLen {
			return errors.New("invalid message in conversation")
		}
		turns = append(turns, Turn{Role: m.Role, Text: m.Content})
	}

	total := Usage{}
	for step := 0; step < spec.maxSteps(); step++ {
		turn, err := model.Step(ctx, StepRequest{System: spec.System, Turns: turns, Tools: toolDefs}, func(d string) {
			emit(Event{Type: "text", Delta: d})
		})
		if err != nil {
			return err
		}
		if turn.Usage != nil {
			total.PromptTokens += turn.Usage.PromptTokens
			total.CompletionTokens += turn.Usage.CompletionTokens
		}
		if len(turn.Calls) == 0 {
			emit(Event{Type: "done", Usage: &total})
			return nil
		}
		// Record the assistant's tool calls, then run each one.
		turns = append(turns, Turn{Role: "assistant", Text: turn.Text, Calls: turn.Calls, native: turn.native})
		results := make([]ToolResult, 0, len(turn.Calls))
		for _, c := range turn.Calls {
			ref, ok := tools[c.Name]
			display := ref.server + "." + ref.tool
			if !ok {
				display = c.Name
			}
			args := c.Args
			if len(args) > maxArgsShown {
				args = args[:maxArgsShown] + "…"
			}
			var result string
			failed := true
			switch {
			case !ok:
				result = "Error: there is no tool named " + c.Name + "."
				emit(Event{Type: "tool_result", CallID: c.ID, Tool: display, OK: ptr(false), Preview: "unknown tool"})
			case !validArgs(c.Args):
				// Never run (or ask about) a call whose arguments are not a
				// complete JSON object; let the model try again.
				result = "Error: the arguments were not a valid JSON object. Call the tool again with complete arguments."
				emit(Event{Type: "tool_result", CallID: c.ID, Tool: display, OK: ptr(false), Preview: "invalid arguments"})
			default:
				allowed := true
				if spec.needsApproval(display) {
					emit(Event{Type: "approval", CallID: c.ID, Tool: display, Args: args})
					allowed, err = waitDecision(ctx, decisions, c.ID)
					if err != nil {
						return err
					}
				} else {
					emit(Event{Type: "tool_call", CallID: c.ID, Tool: display, Args: args})
				}
				if !allowed {
					result = "The person denied this tool call. Do not retry it; continue without it."
					emit(Event{Type: "tool_result", CallID: c.ID, Tool: display, OK: ptr(false), Preview: "denied"})
					break
				}
				res, err := ref.client.Call(ctx, ref.tool, json.RawMessage(c.Args))
				if err != nil {
					result = "Error: " + err.Error()
					emit(Event{Type: "tool_result", CallID: c.ID, Tool: display, OK: ptr(false), Preview: truncate(err.Error(), previewLen)})
					break
				}
				result, failed = res.Text, res.IsError
				emit(Event{Type: "tool_result", CallID: c.ID, Tool: display, OK: ptr(!res.IsError), Preview: truncate(res.Text, previewLen)})
			}
			results = append(results, ToolResult{CallID: c.ID, Content: result, IsError: failed})
		}
		turns = append(turns, Turn{Role: "tool", Results: results})
	}
	emit(Event{Type: "error", Code: "max_steps", Message: fmt.Sprintf("stopped after %d tool steps", spec.maxSteps())})
	emit(Event{Type: "done", Usage: &total})
	return nil
}

func waitDecision(ctx context.Context, decisions <-chan Decision, callID string) (bool, error) {
	t := time.NewTimer(approvalWait)
	defer t.Stop()
	for {
		select {
		case d := <-decisions:
			if d.CallID == callID {
				return d.Allow, nil
			}
		case <-t.C:
			return false, nil // no answer counts as a denial
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func validArgs(s string) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal([]byte(s), &m) == nil
}

var badToolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func sanitizeToolName(s string) string {
	s = badToolChars.ReplaceAllString(s, "_")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func ptr[T any](v T) *T { return &v }
