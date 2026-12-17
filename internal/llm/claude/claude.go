// Package claude is the llm.Model for Anthropic's Claude.
package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/llm"
)

// DefaultModel is used when CHAT_MODEL is empty.
const DefaultModel = "claude-opus-5-5"

// Model calls the Messages API.
type Model struct {
	Client    anthropic.Client
	Model     string
	Effort    string // low, medium, high, xhigh or max
	MaxTokens int64
}

// New returns a Model. The client reads ANTHROPIC_API_KEY (or an `ant auth login` profile).
func New(model, effort string) *Model {
	if model == "" {
		model = DefaultModel
	}
	return &Model{Client: anthropic.NewClient(), Model: model, Effort: effort, MaxTokens: 16000}
}

// Params builds the request. Exported for tests.
func (m *Model) Params(req llm.Request) anthropic.BetaMessageNewParams {
	tools := make([]anthropic.BetaToolUnionParam, len(req.Tools))
	for i, t := range req.Tools {
		tools[i] = anthropic.BetaToolUnionParam{OfTool: &anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{
				Properties:  t.Properties,
				Required:    t.Required,
				ExtraFields: map[string]any{"additionalProperties": false},
			},
			Strict: anthropic.Bool(true),
			// Inputs stream as they are written; the tools validate them.
			EagerInputStreaming: anthropic.Bool(true),
		}}
	}
	msgs := make([]anthropic.BetaMessageParam, 0, len(req.Messages))
	for _, msg := range req.Messages {
		msgs = append(msgs, toParam(msg))
	}
	return anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(m.Model),
		MaxTokens: m.MaxTokens,
		System:    []anthropic.BetaTextBlockParam{{Text: req.System}},
		Tools:     tools,
		Messages:  msgs,
		// Caches tools + system + history up to the last message.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(m.Effort)},
		// A refused request is re-served by a fallback model chosen per refusal category.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
}

func toParam(msg llm.Message) anthropic.BetaMessageParam {
	if p, ok := msg.Native.(anthropic.BetaMessageParam); ok {
		return p
	}
	var blocks []anthropic.BetaContentBlockParamUnion
	if msg.Text != "" {
		blocks = append(blocks, anthropic.NewBetaTextBlock(msg.Text))
	}
	for _, r := range msg.ToolResults {
		blocks = append(blocks, anthropic.NewBetaToolResultBlock(r.CallID, r.Content, r.IsError))
	}
	for _, c := range msg.ToolCalls {
		blocks = append(blocks, anthropic.NewBetaToolUseBlock(c.ID, c.Input, c.Name))
	}
	if msg.Role == llm.RoleAssistant {
		return anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}}
	}
	return anthropic.NewBetaUserMessage(blocks...)
}

// FromMessage converts a reply. Exported for tests.
func FromMessage(resp *anthropic.BetaMessage) (llm.Message, llm.Stop) {
	out := llm.Message{Role: llm.RoleAssistant, Native: resp.ToParam()}
	for _, b := range resp.Content {
		switch b := b.AsAny().(type) {
		case anthropic.BetaTextBlock:
			out.Text += b.Text
		case anthropic.BetaToolUseBlock:
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: b.ID, Name: b.Name, Input: []byte(b.JSON.Input.Raw())})
		}
	}
	switch resp.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return out, llm.StopRefusal
	case anthropic.BetaStopReasonToolUse:
		return out, llm.StopToolUse
	case anthropic.BetaStopReasonMaxTokens:
		return out, llm.StopMaxTokens
	default: // end_turn, pause_turn, ...: the reply is final for this turn
		return out, llm.StopEnd
	}
}

// Stream implements llm.Model.
func (m *Model) Stream(ctx context.Context, req llm.Request, onText func(string)) (llm.Message, llm.Stop, error) {
	stream := m.Client.Beta.Messages.NewStreaming(ctx, m.Params(req))
	defer stream.Close()
	msg := &anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return llm.Message{}, "", err
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if td, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok {
				onText(td.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
			return llm.Message{}, "", fmt.Errorf("%w: %w", llm.ErrRateLimited, err)
		}
		return llm.Message{}, "", err
	}
	out, stop := FromMessage(msg)
	return out, stop, nil
}
