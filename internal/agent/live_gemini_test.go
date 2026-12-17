//go:build live

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Template7/chatbot/internal/backend"
	"github.com/Template7/chatbot/internal/llm"
	"github.com/Template7/chatbot/internal/llm/gemini"
)

// Run with: go test -tags live -run Live ./internal/agent (needs GEMINI_API_KEY).
func liveAgent(t *testing.T) *Agent {
	m, err := gemini.New(context.Background(), os.Getenv("CHAT_MODEL"), "low")
	if err != nil {
		t.Fatal(err)
	}
	return New(m, adminData, Config{}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

func liveTurn(t *testing.T, a *Agent, p Profile, me backend.User, hist []llm.Message, msg string) ([]llm.Message, []Event) {
	t.Helper()
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	start := time.Now()
	h, err := a.Run(ctx, p, "tok", me, hist, msg, func(e Event) { evs = append(evs, e) })
	var text strings.Builder
	var tools []string
	for _, e := range evs {
		switch e.Type {
		case "text":
			text.WriteString(e.Text)
		case "tool":
			tools = append(tools, e.Tool)
		case "draft":
			tools = append(tools, fmt.Sprintf("DRAFT(%s %s %s %s)", e.Draft.Kind, e.Draft.Amount, e.Draft.Currency, e.Draft.Username))
		}
	}
	t.Logf("\n[%s] > %s\n  tools: %v\n  reply (%.1fs): %s", p.Name, msg, tools, time.Since(start).Seconds(), strings.TrimSpace(text.String()))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	return h, evs
}

func drafted(evs []Event, kind string) *Draft {
	for _, e := range evs {
		if e.Type == "draft" && e.Draft.Kind == kind {
			return e.Draft
		}
	}
	return nil
}

func TestLiveGeminiUser(t *testing.T) {
	a := liveAgent(t)
	me := backend.User{UserID: "u1"}
	h, _ := liveTurn(t, a, User, me, nil, "What's my balance?")
	// second turn reuses the history: the earlier function call's thought signature goes back
	h, evs := liveTurn(t, a, User, me, h, "Send 12.5 usd from that wallet to wallet w2.")
	if d := drafted(evs, "transfer"); d == nil || d.Amount != "12.5" || d.FromWalletID != "w1" || d.ToWalletID != "w2" {
		t.Errorf("want a transfer draft of 12.5 usd w1->w2, got %+v", d)
	}
	_, evs = liveTurn(t, a, User, me, h, "Actually make it 500 usd instead.")
	if d := drafted(evs, "transfer"); d != nil {
		t.Errorf("drafted %s usd with only 100 available", d.Amount)
	}
}

func TestLiveGeminiAdmin(t *testing.T) {
	a := liveAgent(t)
	h, _ := liveTurn(t, a, Admin, adminMe, nil, "Which deposit requests are pending?")
	_, evs := liveTurn(t, a, Admin, adminMe, h, "Approve it.")
	if d := drafted(evs, "approve"); d == nil || d.RequestID != "r1" {
		t.Errorf("want an approve draft for r1, got %+v", d)
	}
	_, evs = liveTurn(t, a, Admin, adminMe, nil, "Block user bob.")
	if d := drafted(evs, "status"); d == nil || d.Username != "bob" || d.Status != "blocked" {
		t.Errorf("want a status draft blocking bob, got %+v", d)
	}
}
