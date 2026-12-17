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

	"github.com/Template7/chatbot/internal/backend"
	"github.com/Template7/chatbot/internal/llm"
)

// Event is something the client should see while a turn runs.
type Event struct {
	Type string `json:"type"` // text, tool, draft
	Text string `json:"text,omitempty"`
	Tool string `json:"tool,omitempty"`
	*Draft
}

// Config sets the limits. The model itself is chosen by the llm.Model.
type Config struct {
	MaxSteps int // model requests per turn
}

// Agent answers chat messages.
type Agent struct {
	model   llm.Model
	backend Backend
	cfg     Config
	log     *slog.Logger
	now     func() time.Time
}

// New returns an agent.
func New(m llm.Model, b Backend, cfg Config, log *slog.Logger) *Agent {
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

func (p Profile) request(history []llm.Message) llm.Request {
	ts := make([]llm.Tool, len(p.tools))
	for i := range p.tools {
		ts[i] = p.tools[i].def
	}
	return llm.Request{System: p.system, Tools: ts, Messages: history}
}

// Run answers one user message. history is the conversation so far and is not
// modified; the returned slice is the history including this turn. On error the
// returned history is nil and the conversation should be left as it was.
func (a *Agent) Run(ctx context.Context, p Profile, token string, me backend.User, history []llm.Message, message string, emit func(Event)) ([]llm.Message, error) {
	t := &turn{backend: a.backend, token: token, me: me, emit: emit}
	text := message
	if len(history) == 0 {
		// the model has no clock: give it today's date for "yesterday", "last week"
		text = contextNote(a.now()) + "\n\n" + message
	}
	msgs := append(append([]llm.Message(nil), history...), llm.Message{Role: llm.RoleUser, Text: text})

	for range a.cfg.MaxSteps {
		resp, stop, err := a.model.Stream(ctx, p.request(msgs), func(s string) { emit(Event{Type: "text", Text: s}) })
		if err != nil {
			return nil, err
		}
		switch stop {
		case llm.StopRefusal:
			return nil, ErrRefused
		case llm.StopToolUse:
		case llm.StopMaxTokens:
			// A cut-off tool call can't be run or kept in history unanswered.
			if len(resp.ToolCalls) > 0 {
				return nil, ErrTooLong
			}
			return append(msgs, resp), nil
		default:
			return append(msgs, resp), nil
		}
		msgs = append(msgs, resp)

		// Run every tool call and return all results in one user message.
		results := make([]llm.ToolResult, 0, len(resp.ToolCalls))
		for _, call := range resp.ToolCalls {
			results = append(results, a.call(ctx, p, t, call))
		}
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, ToolResults: results})
	}
	return nil, ErrTooManySteps
}

func (a *Agent) call(ctx context.Context, p Profile, t *turn, call llm.ToolCall) llm.ToolResult {
	res := llm.ToolResult{CallID: call.ID, Name: call.Name}
	tl, ok := p.tool(call.Name)
	if !ok {
		res.Content, res.IsError = fmt.Sprintf("unknown tool %q", call.Name), true
		return res
	}
	t.emit(Event{Type: "tool", Tool: call.Name})
	out, err := tl.run(ctx, t, call.Input)
	if err != nil {
		var te toolError
		if !errors.As(err, &te) {
			a.log.WarnContext(ctx, "tool failed", "tool", call.Name, "err", err)
		}
		res.Content, res.IsError = errorText(err), true
		return res
	}
	if d, ok := out.(Draft); ok {
		out = map[string]any{"draft": d, "status": "shown to the user to confirm; nothing has been sent"}
	}
	b, err := json.Marshal(out)
	if err != nil {
		res.Content, res.IsError = "the tool failed", true
		return res
	}
	res.Content = string(b)
	return res
}

// contextNote is the per-conversation context put before the first message; the
// system prompt stays fixed so it can be cached.
func contextNote(now time.Time) string {
	return "(Context from the app, not from the user: today is " + now.Local().Format("Monday, 2006-01-02 (time zone UTC-07:00)") + ".)"
}
