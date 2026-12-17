// Package agent runs the model's tool loop for one chat turn.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/backend"
)

// Event is something the client should see while a turn runs.
type Event struct {
	Type string `json:"type"` // text, tool, draft
	Text string `json:"text,omitempty"`
	Tool string `json:"tool,omitempty"`
	*Draft
}

// Model sends one request and streams its text. It returns the full message.
type Model interface {
	Stream(ctx context.Context, params anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error)
}

// Config sets the model and limits.
type Config struct {
	Model     string
	Effort    string // low, medium, high, xhigh or max
	MaxTokens int64
	MaxSteps  int // model requests per turn
}

// Agent answers chat messages.
type Agent struct {
	model   Model
	backend Backend
	cfg     Config
	log     *slog.Logger
	now     func() time.Time
}

// New returns an agent.
func New(m Model, b Backend, cfg Config, log *slog.Logger) *Agent {
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = 16000
	}
	if cfg.MaxSteps == 0 {
		cfg.MaxSteps = 8
	}
	return &Agent{model: m, backend: b, cfg: cfg, log: log, now: time.Now}
}

// ErrRefused means the model declined to answer.
var ErrRefused = errors.New("the assistant declined to answer this")

// ErrTooManySteps means the turn used up its model requests.
var ErrTooManySteps = errors.New("the assistant took too many steps; try a simpler question")

// ErrTooLong means the reply hit the output limit in the middle of a tool call.
var ErrTooLong = errors.New("the assistant's reply was too long; try a narrower question")

func hasToolUse(m *anthropic.BetaMessage) bool {
	for _, b := range m.Content {
		if _, ok := b.AsAny().(anthropic.BetaToolUseBlock); ok {
			return true
		}
	}
	return false
}

type turn struct {
	backend Backend
	token   string
	me      backend.User
	emit    func(Event)
}

// Profile is a set of tools and instructions: one for users, one for admins.
type Profile struct {
	Name   string
	system string
	tools  []tool
}

// User is the end-user assistant. Admin is the admin console assistant.
var (
	User  = Profile{Name: "user", system: userPrompt, tools: userTools}
	Admin = Profile{Name: "admin", system: adminPrompt, tools: adminTools}
)

func (p Profile) tool(name string) (tool, bool) {
	i := slices.IndexFunc(p.tools, func(t tool) bool { return t.def.Name == name })
	if i < 0 {
		return tool{}, false
	}
	return p.tools[i], true
}

func (t *turn) draft(d Draft) Draft {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	d.ID = hex.EncodeToString(b)
	t.emit(Event{Type: "draft", Draft: &d})
	return d
}

func (a *Agent) params(p Profile, history []anthropic.BetaMessageParam) anthropic.BetaMessageNewParams {
	ts := make([]anthropic.BetaToolUnionParam, len(p.tools))
	for i := range p.tools {
		d := p.tools[i].def
		ts[i] = anthropic.BetaToolUnionParam{OfTool: &d}
	}
	return anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(a.cfg.Model),
		MaxTokens: a.cfg.MaxTokens,
		System:    []anthropic.BetaTextBlockParam{{Text: p.system}},
		Tools:     ts,
		Messages:  history,
		// Caches tools + system + history up to the last message.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(a.cfg.Effort)},
		// A refused request is re-served by a fallback model chosen per refusal category.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
}

// Run answers one user message. history is the conversation so far and is not
// modified; the returned slice is the history including this turn. On error the
// returned history is nil and the conversation should be left as it was.
func (a *Agent) Run(ctx context.Context, p Profile, token string, me backend.User, history []anthropic.BetaMessageParam, message string, emit func(Event)) ([]anthropic.BetaMessageParam, error) {
	t := &turn{backend: a.backend, token: token, me: me, emit: emit}
	blocks := []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(message)}
	if len(history) == 0 {
		// the model has no clock: give it today's date for "yesterday", "last week"
		blocks = append([]anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(contextNote(a.now()))}, blocks...)
	}
	msgs := append(append([]anthropic.BetaMessageParam(nil), history...), anthropic.NewBetaUserMessage(blocks...))

	for range a.cfg.MaxSteps {
		resp, err := a.model.Stream(ctx, a.params(p, msgs), func(s string) { emit(Event{Type: "text", Text: s}) })
		if err != nil {
			return nil, err
		}
		switch resp.StopReason {
		case anthropic.BetaStopReasonRefusal:
			return nil, ErrRefused
		case anthropic.BetaStopReasonToolUse:
		case anthropic.BetaStopReasonMaxTokens:
			// A cut-off tool call can't be run or kept in history unanswered.
			if hasToolUse(resp) {
				return nil, ErrTooLong
			}
			return append(msgs, resp.ToParam()), nil
		default:
			// end_turn, max_tokens, pause_turn...: the reply is final for this turn.
			return append(msgs, resp.ToParam()), nil
		}
		msgs = append(msgs, resp.ToParam())

		// Run every tool call and return all results in one user message.
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range resp.Content {
			use, ok := block.AsAny().(anthropic.BetaToolUseBlock)
			if !ok {
				continue
			}
			results = append(results, a.call(ctx, p, t, use))
		}
		msgs = append(msgs, anthropic.NewBetaUserMessage(results...))
	}
	return nil, ErrTooManySteps
}

func (a *Agent) call(ctx context.Context, p Profile, t *turn, use anthropic.BetaToolUseBlock) anthropic.BetaContentBlockParamUnion {
	tl, ok := p.tool(use.Name)
	if !ok {
		return anthropic.NewBetaToolResultBlock(use.ID, fmt.Sprintf("unknown tool %q", use.Name), true)
	}
	t.emit(Event{Type: "tool", Tool: use.Name})
	out, err := tl.run(ctx, t, json.RawMessage(use.JSON.Input.Raw()))
	if err != nil {
		var te toolError
		if !errors.As(err, &te) {
			a.log.WarnContext(ctx, "tool failed", "tool", use.Name, "err", err)
		}
		return anthropic.NewBetaToolResultBlock(use.ID, errorText(err), true)
	}
	if d, ok := out.(Draft); ok {
		out = map[string]any{"draft": d, "status": "shown to the user to confirm; nothing has been sent"}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return anthropic.NewBetaToolResultBlock(use.ID, "the tool failed", true)
	}
	return anthropic.NewBetaToolResultBlock(use.ID, string(b), false)
}

// Claude is the Model backed by the Anthropic API.
type Claude struct{ Client anthropic.Client }

// Stream implements Model.
func (c Claude) Stream(ctx context.Context, params anthropic.BetaMessageNewParams, onText func(string)) (*anthropic.BetaMessage, error) {
	stream := c.Client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	msg := &anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, err
		}
		if d, ok := ev.AsAny().(anthropic.BetaRawContentBlockDeltaEvent); ok {
			if td, ok := d.Delta.AsAny().(anthropic.BetaTextDelta); ok {
				onText(td.Text)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return msg, nil
}

// contextNote is the per-conversation context put before the first message; the
// system prompt stays fixed so it can be cached.
func contextNote(now time.Time) string {
	return "(Context from the app, not from the user: today is " + now.UTC().Format("Monday, 2006-01-02") + " UTC.)"
}
