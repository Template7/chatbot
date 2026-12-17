// Package gemini is the llm.Model for Google's Gemini (the Gemini API, as used
// with a Google AI Studio key).
package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"google.golang.org/genai"

	"github.com/Template7/chatbot/internal/llm"
)

// DefaultModel is used when CHAT_MODEL is empty.
const DefaultModel = "gemini-3.5-flash-lite"

// Model calls generateContent.
type Model struct {
	Client    *genai.Client
	Model     string
	Effort    string // low, medium, high, xhigh or max; mapped to a thinking level
	MaxTokens int32
}

// New returns a Model. The key comes from GEMINI_API_KEY (or GOOGLE_API_KEY).
func New(ctx context.Context, model, effort string) (*Model, error) {
	c, err := genai.NewClient(ctx, &genai.ClientConfig{Backend: genai.BackendGeminiAPI})
	if err != nil {
		return nil, err
	}
	if model == "" {
		model = DefaultModel
	}
	return &Model{Client: c, Model: model, Effort: effort, MaxTokens: 16000}, nil
}

// thinkingLevel maps CHAT_EFFORT. Models that think by budget instead of level
// (Gemini 2.5) get no thinking config and use their default.
func (m *Model) thinking() *genai.ThinkingConfig {
	if strings.HasPrefix(m.Model, "gemini-2") {
		return nil
	}
	levels := map[string]genai.ThinkingLevel{
		"low": genai.ThinkingLevelLow, "medium": genai.ThinkingLevelMedium,
		"high": genai.ThinkingLevelHigh, "xhigh": genai.ThinkingLevelHigh, "max": genai.ThinkingLevelHigh,
	}
	l, ok := levels[m.Effort]
	if !ok {
		return nil
	}
	return &genai.ThinkingConfig{ThinkingLevel: l}
}

// Config builds the request config. Exported for tests.
func (m *Model) Config(req llm.Request) *genai.GenerateContentConfig {
	decls := make([]*genai.FunctionDeclaration, len(req.Tools))
	for i, t := range req.Tools {
		props := t.Properties
		if props == nil {
			props = map[string]any{}
		}
		s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(t.Required) > 0 {
			s["required"] = t.Required
		}
		decls[i] = &genai.FunctionDeclaration{Name: t.Name, Description: t.Description, ParametersJsonSchema: s}
	}
	return &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(req.System, genai.RoleUser),
		Tools:             []*genai.Tool{{FunctionDeclarations: decls}},
		MaxOutputTokens:   m.MaxTokens,
		ThinkingConfig:    m.thinking(),
	}
}

// Contents converts the conversation. Exported for tests.
func Contents(msgs []llm.Message) ([]*genai.Content, error) {
	out := make([]*genai.Content, 0, len(msgs))
	for _, msg := range msgs {
		if c, ok := msg.Native.(*genai.Content); ok {
			if len(c.Parts) > 0 { // an empty reply can't be sent back
				out = append(out, c)
			}
			continue
		}
		c := &genai.Content{Role: genai.RoleUser}
		if msg.Role == llm.RoleAssistant {
			c.Role = genai.RoleModel
		}
		if msg.Text != "" {
			c.Parts = append(c.Parts, &genai.Part{Text: msg.Text})
		}
		for _, tc := range msg.ToolCalls {
			var args map[string]any
			if err := json.Unmarshal(tc.Input, &args); err != nil {
				return nil, fmt.Errorf("tool call %s: %w", tc.Name, err)
			}
			c.Parts = append(c.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: tc.ID, Name: tc.Name, Args: args}})
		}
		for _, r := range msg.ToolResults {
			resp := map[string]any{"output": json.RawMessage(r.Content)}
			if r.IsError || !json.Valid([]byte(r.Content)) {
				key := "output"
				if r.IsError {
					key = "error"
				}
				resp = map[string]any{key: r.Content}
			}
			c.Parts = append(c.Parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: r.CallID, Name: r.Name, Response: resp}})
		}
		if len(c.Parts) > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// refusals are finish reasons where a filter or the model declined.
var refusals = map[genai.FinishReason]bool{
	genai.FinishReasonSafety: true, genai.FinishReasonRecitation: true, genai.FinishReasonBlocklist: true,
	genai.FinishReasonProhibitedContent: true, genai.FinishReasonSPII: true, genai.FinishReasonLanguage: true,
}

// Collector accumulates a streamed reply. Exported for tests.
type Collector struct {
	content *genai.Content
	finish  genai.FinishReason
	blocked bool
}

// Add takes one streamed chunk and returns its visible text.
func (c *Collector) Add(chunk *genai.GenerateContentResponse) string {
	if c.content == nil {
		c.content = &genai.Content{Role: genai.RoleModel}
	}
	if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
		c.blocked = true
	}
	if len(chunk.Candidates) == 0 {
		return ""
	}
	cand := chunk.Candidates[0]
	if cand.FinishReason != "" {
		c.finish = cand.FinishReason
	}
	var text strings.Builder
	if cand.Content != nil {
		for _, p := range cand.Content.Parts {
			c.addPart(p)
			if p.Text != "" && !p.Thought {
				text.WriteString(p.Text)
			}
		}
	}
	return text.String()
}

// plainText reports whether p is reply text and nothing else.
func plainText(p *genai.Part) bool {
	q := *p
	q.Text, q.ThoughtSignature = "", nil
	return !p.Thought && reflect.ValueOf(q).IsZero()
}

// addPart keeps the reply as Gemini sent it, thought signatures included (it
// rejects function calls without theirs), but as parts it accepts back: streamed
// text pieces join into one part, and a signature that arrives alone in an empty
// text chunk goes on the part before it. An empty part is rejected
// ("required oneof field 'data'").
func (c *Collector) addPart(p *genai.Part) {
	parts := c.content.Parts
	var last *genai.Part
	if len(parts) > 0 {
		last = parts[len(parts)-1]
	}
	if plainText(p) && last != nil && plainText(last) && last.ThoughtSignature == nil {
		last.Text += p.Text
		last.ThoughtSignature = p.ThoughtSignature
		return
	}
	if plainText(p) && p.Text == "" {
		if last != nil && p.ThoughtSignature != nil && last.ThoughtSignature == nil {
			last.ThoughtSignature = p.ThoughtSignature
		}
		return // nothing Gemini would accept back
	}
	cp := *p
	c.content.Parts = append(parts, &cp)
}

// Result returns the reply.
func (c *Collector) Result() (llm.Message, llm.Stop, error) {
	if c.content == nil {
		c.content = &genai.Content{Role: genai.RoleModel}
	}
	out := llm.Message{Role: llm.RoleAssistant, Native: c.content}
	for _, p := range c.content.Parts {
		switch {
		case p.FunctionCall != nil:
			in, err := json.Marshal(p.FunctionCall.Args)
			if err != nil {
				return llm.Message{}, "", err
			}
			if p.FunctionCall.Args == nil {
				in = []byte("{}")
			}
			out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: p.FunctionCall.ID, Name: p.FunctionCall.Name, Input: in})
		case p.Text != "" && !p.Thought:
			out.Text += p.Text
		}
	}
	switch {
	case c.blocked || refusals[c.finish]:
		return out, llm.StopRefusal, nil
	case c.finish == genai.FinishReasonMalformedFunctionCall:
		return llm.Message{}, "", errors.New("gemini: the model wrote a malformed tool call")
	case len(out.ToolCalls) > 0:
		return out, llm.StopToolUse, nil
	case c.finish == genai.FinishReasonMaxTokens:
		return out, llm.StopMaxTokens, nil
	default:
		return out, llm.StopEnd, nil
	}
}

// Stream implements llm.Model.
func (m *Model) Stream(ctx context.Context, req llm.Request, onText func(string)) (llm.Message, llm.Stop, error) {
	contents, err := Contents(req.Messages)
	if err != nil {
		return llm.Message{}, "", err
	}
	var col Collector
	for chunk, err := range m.Client.Models.GenerateContentStream(ctx, m.Model, contents, m.Config(req)) {
		if err != nil {
			var apiErr genai.APIError
			if errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests {
				return llm.Message{}, "", fmt.Errorf("%w: %w", llm.ErrRateLimited, err)
			}
			return llm.Message{}, "", err
		}
		if t := col.Add(chunk); t != "" {
			onText(t)
		}
	}
	return col.Result()
}
