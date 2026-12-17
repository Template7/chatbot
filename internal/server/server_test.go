package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Template7/chatbot/internal/agent"
	"github.com/Template7/chatbot/internal/backend"
	"github.com/Template7/chatbot/internal/llm"
	"github.com/Template7/chatbot/internal/store"
)

type users map[string]string // token -> userId; "root" is an admin

func (u users) Me(_ context.Context, token string) (backend.User, error) {
	if id, ok := u[token]; ok {
		role := "user"
		if id == "root" {
			role = "admin"
		}
		return backend.User{UserID: id, Role: role}, nil
	}
	return backend.User{}, &backend.Error{Status: http.StatusUnauthorized}
}

// echo replies with the number of messages it was given.
type echo struct{}

func (echo) Run(_ context.Context, p agent.Profile, _ string, _ backend.User, h []llm.Message, msg string, emit func(agent.Event)) ([]llm.Message, error) {
	emit(agent.Event{Type: "text", Text: p.Name + ":" + msg})
	return append(h, llm.Message{Role: llm.RoleUser, Text: msg}), nil
}

type event struct {
	name string
	data map[string]any
}

func post(t *testing.T, h http.Handler, token, body string) (int, []event) {
	t.Helper()
	return postTo(t, h, "/chat/v1/messages", token, body)
}

func postTo(t *testing.T, h http.Handler, path, token, body string) (int, []event) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var evs []event
	sc := bufio.NewScanner(w.Body)
	var name string
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			name = v
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			var d map[string]any
			_ = json.Unmarshal([]byte(v), &d)
			evs = append(evs, event{name, d})
		}
	}
	return w.Code, evs
}

func newServer(perMinute int) http.Handler {
	return New(users{"a": "alice", "b": "bob", "r": "root"}, echo{}, store.New(time.Hour, 5), perMinute, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
}

func TestConversationFlow(t *testing.T) {
	h := newServer(0)
	code, evs := post(t, h, "a", `{"message":"hi"}`)
	if code != 200 || len(evs) != 3 || evs[0].name != "conversation" || evs[1].name != "text" || evs[2].name != "done" {
		t.Fatalf("%d %+v", code, evs)
	}
	id := evs[0].data["conversationId"].(string)

	if code, _ := post(t, h, "a", `{"conversationId":"`+id+`","message":"again"}`); code != 200 {
		t.Fatalf("continue: %d", code)
	}
	// Another user can't use it.
	if code, _ := post(t, h, "b", `{"conversationId":"`+id+`","message":"x"}`); code != 404 {
		t.Fatalf("other user: %d", code)
	}
	r := httptest.NewRequest(http.MethodDelete, "/chat/v1/conversations/"+id, nil)
	r.Header.Set("Authorization", "Bearer a")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
}

func TestRejects(t *testing.T) {
	h := newServer(0)
	for name, c := range map[string]struct {
		token, body string
		want        int
	}{
		"no token":     {"", `{"message":"hi"}`, 401},
		"bad token":    {"zzz", `{"message":"hi"}`, 401},
		"empty":        {"a", `{"message":"  "}`, 400},
		"too long":     {"a", `{"message":"` + strings.Repeat("x", MaxMessageChars+1) + `"}`, 400},
		"bad json":     {"a", `{`, 400},
		"unknown conv": {"a", `{"conversationId":"nope","message":"hi"}`, 404},
	} {
		if code, _ := post(t, h, c.token, c.body); code != c.want {
			t.Errorf("%s: got %d, want %d", name, code, c.want)
		}
	}
}

func TestRateLimit(t *testing.T) {
	h := newServer(2)
	for i, want := range []int{200, 200, 429} {
		if code, _ := post(t, h, "a", `{"message":"hi"}`); code != want {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	if code, _ := post(t, h, "b", `{"message":"hi"}`); code != 200 {
		t.Fatalf("other user limited: %d", code)
	}
}

// panicOnce panics on its first turn, then echoes.
type panicOnce struct{ done bool }

func (p *panicOnce) Run(ctx context.Context, pr agent.Profile, tok string, me backend.User, h []llm.Message, msg string, emit func(agent.Event)) ([]llm.Message, error) {
	if !p.done {
		p.done = true
		panic("tool blew up")
	}
	return echo{}.Run(ctx, pr, tok, me, h, msg, emit)
}

func TestPanicReleasesConversation(t *testing.T) {
	h := New(users{"a": "alice"}, &panicOnce{}, store.New(time.Hour, 5), 0, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()

	// net/http recovers a handler's panic; here the test does
	r := httptest.NewRequest(http.MethodPost, "/chat/v1/messages", strings.NewReader(`{"message":"hi"}`))
	r.Header.Set("Authorization", "Bearer a")
	w := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(w, r)
	}()
	_, after, ok := strings.Cut(w.Body.String(), `"conversationId":"`)
	if !ok {
		t.Fatalf("no conversation event: %q", w.Body.String())
	}
	id, _, _ := strings.Cut(after, `"`)

	// the conversation must not stay busy (409)
	if code, _ := post(t, h, "a", `{"conversationId":"`+id+`","message":"again"}`); code != 200 {
		t.Fatalf("after a panic: %d, want 200", code)
	}
}

func TestAdminRoute(t *testing.T) {
	h := newServer(0)
	if code, _ := postTo(t, h, "/chat/v1/admin/messages", "a", `{"message":"hi"}`); code != 403 {
		t.Fatalf("non-admin: %d", code)
	}
	code, evs := postTo(t, h, "/chat/v1/admin/messages", "r", `{"message":"hi"}`)
	if code != 200 || evs[1].data["text"] != "admin:hi" {
		t.Fatalf("admin: %d %+v", code, evs)
	}
	// an admin conversation can't be continued through the user route
	id := evs[0].data["conversationId"].(string)
	if code, _ := post(t, h, "r", `{"conversationId":"`+id+`","message":"x"}`); code != 404 {
		t.Fatalf("cross-profile: %d", code)
	}
}

func TestUserMessageRateLimited(t *testing.T) {
	if got := userMessage(fmt.Errorf("%w: 429", llm.ErrRateLimited)); got != "the assistant is busy; try again in a moment" {
		t.Fatal(got)
	}
}
