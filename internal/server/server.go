// Package server is the chatbot's HTTP API.
//
//	POST   /chat/v1/messages                 {"conversationId"?: "...", "message": "..."} -> text/event-stream
//	POST   /chat/v1/admin/messages           the same, for the admin console (admins only)
//	DELETE /chat/v1/conversations/{id}
//	GET    /healthz, /readyz
//
// Requests carry the user's backend access token (Authorization: Bearer ...).
// The server checks it against the backend's /api/v1/me before every turn.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/agent"
	"github.com/Template7/chatbot/internal/backend"
	"github.com/Template7/chatbot/internal/store"
)

// MaxMessageChars bounds one user message.
const MaxMessageChars = 4000

// Users is how the server identifies the caller.
type Users interface {
	Me(ctx context.Context, token string) (backend.User, error)
}

// Runner answers a message (agent.Agent).
type Runner interface {
	Run(ctx context.Context, p agent.Profile, token string, me backend.User, history []anthropic.BetaMessageParam, message string, emit func(agent.Event)) ([]anthropic.BetaMessageParam, error)
}

// Server serves the chat API.
type Server struct {
	users   Users
	agent   Runner
	store   *store.Store
	limiter *limiter
	log     *slog.Logger
	timeout time.Duration
}

// New returns a server. perMinute limits messages per user per minute.
func New(u Users, a Runner, s *store.Store, perMinute int, log *slog.Logger) *Server {
	return &Server{users: u, agent: a, store: s, limiter: newLimiter(perMinute, time.Minute), log: log, timeout: 3 * time.Minute}
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	mux.HandleFunc("POST /chat/v1/messages", s.postMessage(agent.User))
	mux.HandleFunc("POST /chat/v1/admin/messages", s.postMessage(agent.Admin))
	mux.HandleFunc("DELETE /chat/v1/conversations/{id}", s.deleteConversation)
	return mux
}

func ok(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

// auth resolves the caller. It writes the error response when it fails.
func (s *Server) auth(w http.ResponseWriter, r *http.Request) (string, backend.User, bool) {
	token := bearer(r)
	if token == "" {
		writeJSON(w, http.StatusUnauthorized, apiError{"missing bearer token"})
		return "", backend.User{}, false
	}
	u, err := s.users.Me(r.Context(), token)
	if err != nil {
		if backend.IsUnauthorized(err) {
			writeJSON(w, http.StatusUnauthorized, apiError{"token rejected"})
		} else {
			s.log.ErrorContext(r.Context(), "backend me", "err", err)
			writeJSON(w, http.StatusBadGateway, apiError{"backend unavailable"})
		}
		return "", backend.User{}, false
	}
	return token, u, true
}

type messageReq struct {
	ConversationID string `json:"conversationId"`
	Message        string `json:"message"`
}

func (s *Server) postMessage(p agent.Profile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.turn(p, w, r) }
}

func (s *Server) turn(p agent.Profile, w http.ResponseWriter, r *http.Request) {
	var req messageReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{"invalid JSON body"})
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" || utf8.RuneCountInString(req.Message) > MaxMessageChars {
		writeJSON(w, http.StatusBadRequest, apiError{"message must be 1-4000 characters"})
		return
	}
	token, user, okAuth := s.auth(w, r)
	if !okAuth {
		return
	}
	// the backend checks every admin call too; this just refuses early and clearly
	if p.Name == agent.Admin.Name && user.Role != "admin" {
		writeJSON(w, http.StatusForbidden, apiError{"the admin assistant is for admins only"})
		return
	}
	if !s.limiter.allow(user.UserID) {
		writeJSON(w, http.StatusTooManyRequests, apiError{"too many messages; wait a minute"})
		return
	}
	conv, err := s.store.Begin(user.UserID, p.Name, req.ConversationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, apiError{"conversation not found; start a new one"})
		return
	case errors.Is(err, store.ErrBusy):
		writeJSON(w, http.StatusConflict, apiError{"still answering the previous message"})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, apiError{"internal error"})
		return
	}

	sse, okSSE := newSSE(w)
	if !okSSE {
		s.store.End(conv.ID, nil)
		writeJSON(w, http.StatusInternalServerError, apiError{"streaming unsupported"})
		return
	}
	sse.send("conversation", map[string]string{"conversationId": conv.ID})

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()
	start := time.Now()
	// deferred, so a panic in the turn can't leave the conversation busy for good;
	// history stays nil on error or panic: the failed turn is dropped
	var history []anthropic.BetaMessageParam
	defer func() { s.store.End(conv.ID, history) }()
	history, err = s.agent.Run(ctx, p, token, user, conv.Messages, req.Message, func(e agent.Event) { sse.send(e.Type, e) })
	if err != nil {
		s.log.WarnContext(ctx, "turn failed", "user", user.UserID, "conversation", conv.ID, "err", err)
		sse.send("error", apiError{userMessage(err)})
		return
	}
	s.log.InfoContext(ctx, "turn", "profile", p.Name, "user", user.UserID, "conversation", conv.ID, "ms", time.Since(start).Milliseconds())
	sse.send("done", struct{}{})
}

func userMessage(err error) string {
	var apiErr *anthropic.Error
	switch {
	case errors.Is(err, agent.ErrRefused), errors.Is(err, agent.ErrTooManySteps), errors.Is(err, agent.ErrTooLong):
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "the assistant took too long; try again"
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests:
		return "the assistant is busy; try again in a moment"
	default:
		return "the assistant is unavailable; try again later"
	}
}

func (s *Server) deleteConversation(w http.ResponseWriter, r *http.Request) {
	_, user, okAuth := s.auth(w, r)
	if !okAuth {
		return
	}
	if err := s.store.Delete(user.UserID, r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, apiError{"conversation not found"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sse writes server-sent events.
type sse struct {
	mu sync.Mutex
	w  http.ResponseWriter
	f  http.Flusher
}

func newSSE(w http.ResponseWriter) (*sse, bool) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // nginx: don't buffer the stream
	w.WriteHeader(http.StatusOK)
	return &sse{w: w, f: f}, true
}

func (s *sse) send(event string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write([]byte("event: " + event + "\ndata: " + string(b) + "\n\n"))
	s.f.Flush()
}

// limiter is a fixed-window per-user message counter.
type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	start  time.Time
	counts map[string]int
	now    func() time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, counts: map[string]int{}, now: time.Now}
}

func (l *limiter) allow(key string) bool {
	if l.max <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := l.now(); now.Sub(l.start) >= l.window {
		l.start, l.counts = now, map[string]int{}
	}
	if l.counts[key] >= l.max {
		return false
	}
	l.counts[key]++
	return true
}
