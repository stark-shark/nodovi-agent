package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// anthropicModel is a Claude brain: the bot loop and its tools stay on this
// machine; only the conversation and tool results go to Anthropic.
type anthropicModel struct {
	p         Provider
	model     string
	effort    string
	maxTokens int
}

func newAnthropic(p Provider, model, effort string, maxTokensCap int) *anthropicModel {
	return &anthropicModel{p: p, model: model, effort: effort, maxTokens: p.maxTokens(maxTokensCap)}
}

// Models whose refusals Anthropic can re-serve on another model inside the
// same call (server-side fallbacks). Others (e.g. Haiku) return the refusal.
var anthropicFallbackModels = map[string]bool{
	"claude-fable-5-2": true, "claude-mythos-5-2": true,
	"claude-fable-5-1": true, "claude-mythos-5-1": true,
	"claude-fable-5": true, "claude-opus-5-5": true,
	"claude-opus-5": true, "claude-sonnet-5-5": true,
}

func (m *anthropicModel) client() (anthropic.Client, error) {
	opts := []option.RequestOption{option.WithHTTPClient(cloudHTTP), option.WithMaxRetries(2)}
	if m.p.APIKeyEnv != "" || m.p.APIKeyFile != "" || m.p.NodoviKey != "" {
		key, err := m.p.apiKey("Anthropic")
		if err != nil {
			return anthropic.Client{}, err
		}
		opts = append(opts, option.WithAPIKey(key))
	}
	// With neither set, the SDK's own credential chain applies on this
	// machine: ANTHROPIC_API_KEY, or a profile from `ant auth login`.
	if m.p.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(m.p.BaseURL))
	}
	return anthropic.NewClient(opts...), nil
}

func (m *anthropicModel) params(req StepRequest) anthropic.BetaMessageNewParams {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(m.model),
		MaxTokens: int64(m.maxTokens),
		// One automatic cache breakpoint: each step of a tool loop re-reads
		// the same prefix (tools, system, earlier steps).
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
	}
	if req.System != "" {
		params.System = []anthropic.BetaTextBlockParam{{Text: req.System}}
	}
	if m.effort != "" {
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(m.effort)}
	}
	if anthropicFallbackModels[m.model] {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	for _, t := range req.Tools {
		params.Tools = append(params.Tools, anthropic.BetaToolUnionParam{OfTool: anthropicTool(t)})
	}
	params.Messages = anthropicMessages(req.Turns)
	return params
}

// anthropicTool maps an MCP tool's JSON Schema onto Claude's tool format.
// eager_input_streaming stays off: the API's own validation of tool input
// is kept, since MCP tools run on this machine with whatever they're given.
func anthropicTool(t ToolDef) *anthropic.BetaToolParam {
	var schema map[string]any
	_ = json.Unmarshal(t.Schema, &schema)
	in := anthropic.BetaToolInputSchemaParam{ExtraFields: map[string]any{}}
	for k, v := range schema {
		switch k {
		case "type":
		case "properties":
			in.Properties = v
		case "required":
			if list, ok := v.([]any); ok {
				for _, r := range list {
					if s, ok := r.(string); ok {
						in.Required = append(in.Required, s)
					}
				}
			}
		default:
			in.ExtraFields[k] = v
		}
	}
	if in.Properties == nil {
		in.Properties = map[string]any{}
	}
	tool := &anthropic.BetaToolParam{Name: t.Name, InputSchema: in}
	if t.Description != "" {
		tool.Description = anthropic.String(t.Description)
	}
	return tool
}

func anthropicMessages(turns []Turn) []anthropic.BetaMessageParam {
	var out []anthropic.BetaMessageParam
	for _, t := range turns {
		switch t.Role {
		case "user":
			if strings.TrimSpace(t.Text) == "" {
				continue
			}
			out = append(out, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(t.Text)))
		case "assistant":
			// An assistant step from this turn goes back exactly as Claude
			// sent it (thinking blocks included).
			if p, ok := t.native.(anthropic.BetaMessageParam); ok {
				out = append(out, p)
				continue
			}
			if len(out) == 0 || strings.TrimSpace(t.Text) == "" {
				continue // the conversation must start with the person
			}
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(t.Text)},
			}})
		case "tool":
			blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(t.Results))
			for _, r := range t.Results {
				content := r.Content
				if content == "" {
					content = "(no output)"
				}
				blocks = append(blocks, anthropic.NewBetaToolResultBlock(r.CallID, content, r.IsError))
			}
			out = append(out, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	return out
}

func (m *anthropicModel) Step(ctx context.Context, req StepRequest, onText func(string)) (*StepResult, error) {
	client, err := m.client()
	if err != nil {
		return nil, err
	}
	stream := client.Beta.Messages.NewStreaming(ctx, m.params(req))
	defer stream.Close()
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, fmt.Errorf("Anthropic stream: %w", err)
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if t, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok && t.Text != "" {
				onText(t.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return nil, fmt.Errorf("Anthropic error (HTTP %d): %s", apiErr.StatusCode, truncate(apiErr.Error(), 300))
		}
		return nil, fmt.Errorf("Anthropic unavailable: %w", err)
	}

	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		// Never run tools from a refused step; a tool call can be cut off.
		return nil, errRefused
	case anthropic.BetaStopReasonMaxTokens:
		for _, b := range msg.Content {
			if _, ok := b.AsAny().(anthropic.BetaToolUseBlock); ok {
				return nil, errors.New("the model ran out of output tokens while writing a tool call (raise max_tokens for this provider)")
			}
		}
	}

	res := &StepResult{
		Usage: &Usage{
			PromptTokens:     int(msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens + msg.Usage.CacheCreationInputTokens),
			CompletionTokens: int(msg.Usage.OutputTokens),
		},
		native: msg.ToParam(),
	}
	var text strings.Builder
	for _, b := range msg.Content {
		switch v := b.AsAny().(type) {
		case anthropic.BetaTextBlock:
			text.WriteString(v.Text)
		case anthropic.BetaToolUseBlock:
			args := v.JSON.Input.Raw()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			res.Calls = append(res.Calls, ToolCall{ID: v.ID, Name: v.Name, Args: args})
		}
	}
	res.Text = text.String()
	return res, nil
}
