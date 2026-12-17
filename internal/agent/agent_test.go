package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/llm"
	"github.com/Template7/chatbot/internal/llm/claude"

	"github.com/Template7/chatbot/internal/backend"
)

type fakeBackend struct {
	wallets  []backend.Wallet
	users    []backend.AdminUser
	requests []backend.AdminWalletRequest
}

func (f fakeBackend) Wallets(context.Context, string) ([]backend.Wallet, error) {
	return f.wallets, nil
}
func (f fakeBackend) History(context.Context, string, string, string, int) (backend.Page[backend.HistoryEntry], error) {
	return backend.Page[backend.HistoryEntry]{}, nil
}
func (f fakeBackend) Requests(context.Context, string, string, string, string, int) (backend.Page[backend.WalletRequest], error) {
	return backend.Page[backend.WalletRequest]{}, nil
}
func (f fakeBackend) DashboardSummary(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (f fakeBackend) DashboardActivity(context.Context, string, int) (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}

// Users pages one user at a time, to exercise the paging loops.
func (f fakeBackend) Users(_ context.Context, _ string, cursor string, _ int) (backend.Page[backend.AdminUser], error) {
	i := 0
	if cursor != "" {
		i = int(cursor[0] - '0')
	}
	if i >= len(f.users) {
		return backend.Page[backend.AdminUser]{}, nil
	}
	next := ""
	if i+1 < len(f.users) {
		next = string(rune('0' + i + 1))
	}
	return backend.Page[backend.AdminUser]{Items: f.users[i : i+1], NextCursor: next}, nil
}
func (f fakeBackend) UserWallets(context.Context, string, string) ([]backend.Wallet, error) {
	return f.wallets, nil
}
func (f fakeBackend) AnyHistory(context.Context, string, string, string, int) (backend.Page[backend.HistoryEntry], error) {
	return backend.Page[backend.HistoryEntry]{}, nil
}
func (f fakeBackend) AllRequests(_ context.Context, _, kind, status, _, _ string, _ int) (backend.Page[backend.AdminWalletRequest], error) {
	var out []backend.AdminWalletRequest
	for _, r := range f.requests {
		if r.Kind == kind && (status == "" || r.Status == status) {
			out = append(out, r)
		}
	}
	return backend.Page[backend.AdminWalletRequest]{Items: out}, nil
}
func (f fakeBackend) AuditLog(context.Context, string, string, string, string, int) (backend.Page[backend.AuditEntry], error) {
	return backend.Page[backend.AuditEntry]{}, nil
}

// scripted returns canned replies (Messages API JSON, converted by the Claude
// provider) and records each request.
type scripted struct {
	replies []string
	seen    []llm.Request
}

func (s *scripted) Stream(_ context.Context, req llm.Request, onText func(string)) (llm.Message, llm.Stop, error) {
	s.seen = append(s.seen, req)
	var m anthropic.BetaMessage
	if err := json.Unmarshal([]byte(s.replies[len(s.seen)-1]), &m); err != nil {
		return llm.Message{}, "", err
	}
	out, stop := claude.FromMessage(&m)
	if out.Text != "" {
		onText(out.Text)
	}
	return out, stop, nil
}

func reply(stop string, content ...string) string {
	return `{"id":"msg","type":"message","role":"assistant","model":"m","stop_reason":"` + stop +
		`","content":[` + strings.Join(content, ",") + `],"usage":{"input_tokens":1,"output_tokens":1}}`
}

func text(s string) string {
	b, _ := json.Marshal(s)
	return `{"type":"text","text":` + string(b) + `}`
}
func use(id, name, input string) string {
	return `{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}`
}

var wallets = []backend.Wallet{{ID: "w1", Balances: []backend.Balance{{Currency: "usd", Amount: "100"}}}}

var adminData = fakeBackend{
	wallets: wallets,
	users: []backend.AdminUser{
		{UserID: "admin1", Username: "admin", Role: "admin", Status: "activated"},
		{UserID: "u1", Username: "alice", Email: "alice@example.com", Status: "activated"},
		{UserID: "u2", Username: "bob", Status: "initialized"},
	},
	requests: []backend.AdminWalletRequest{
		{WalletRequest: backend.WalletRequest{ID: "r1", Kind: "deposit", WalletID: "w1", Currency: "usd", Amount: "50", Status: "pending"}, UserID: "u1"},
		{WalletRequest: backend.WalletRequest{ID: "r2", Kind: "deposit", Status: "approved"}, UserID: "u1"},
	},
}

var adminMe = backend.User{UserID: "admin1", Role: "admin"}

func newAgent(m llm.Model) *Agent {
	return New(m, adminData, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func toolResults(t *testing.T, req llm.Request) []llm.ToolResult {
	t.Helper()
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser || len(last.ToolResults) == 0 {
		t.Fatalf("last message is not tool results: %+v", last)
	}
	return last.ToolResults
}

func TestRunDraftsTransfer(t *testing.T) {
	m := &scripted{replies: []string{
		reply("tool_use", text("Preparing."), use("t1", "draft_transfer", `{"fromWalletId":"w1","toWalletId":"w2","currency":"usd","amount":"12.50"}`)),
		reply("end_turn", text("Confirm it below.")),
	}}
	var events []Event
	hist, err := newAgent(m).Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "send 12.5 usd to w2", func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	// user, assistant(tool_use), user(tool_result), assistant(text)
	if len(hist) != 4 {
		t.Fatalf("history has %d messages, want 4", len(hist))
	}
	var draft *Draft
	for _, e := range events {
		if e.Type == "draft" {
			draft = e.Draft
		}
	}
	if draft == nil || draft.Kind != "transfer" || draft.Amount != "12.5" || draft.ID == "" {
		t.Fatalf("draft event = %+v", draft)
	}
	res := toolResults(t, m.seen[1])
	if len(res) != 1 || res[0].IsError || res[0].CallID != "t1" || res[0].Name != "draft_transfer" {
		t.Fatalf("tool result = %+v", res)
	}
	// Request shape: system prompt and the user tools.
	p := m.seen[0]
	if len(p.Tools) != len(userTools) || p.System != userPrompt {
		t.Fatalf("request = %+v", p)
	}
}

func TestRunToolErrorsGoBackToModel(t *testing.T) {
	cases := map[string]string{
		"insufficient": `{"fromWalletId":"w1","toWalletId":"w2","currency":"usd","amount":"500"}`,
		"not own":      `{"fromWalletId":"zz","toWalletId":"w2","currency":"usd","amount":"1"}`,
		"jpy decimals": `{"fromWalletId":"w1","toWalletId":"w2","currency":"jpy","amount":"1.5"}`,
		"same wallet":  `{"fromWalletId":"w1","toWalletId":"w1","currency":"usd","amount":"1"}`,
		"extra field":  `{"fromWalletId":"w1","toWalletId":"w2","currency":"usd","amount":"1","x":1}`,
		"truncated":    `{"fromWalletId":"w1"`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			m := &scripted{replies: []string{
				reply("tool_use", `{"type":"tool_use","id":"t1","name":"draft_transfer","input":{}}`),
				reply("end_turn", text("sorry")),
			}}
			// Replace the input with the raw (possibly invalid) JSON.
			m.replies[0] = strings.Replace(m.replies[0], `"input":{}`, `"input":`+jsonOrString(input), 1)
			drafts := 0
			if _, err := newAgent(m).Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "x", func(e Event) {
				if e.Type == "draft" {
					drafts++
				}
			}); err != nil {
				t.Fatal(err)
			}
			if drafts != 0 {
				t.Fatal("drafted despite invalid input")
			}
			if res := toolResults(t, m.seen[1]); !res[0].IsError {
				t.Fatalf("want error result, got %+v", res)
			}
		})
	}
}

// jsonOrString keeps valid JSON as-is and wraps invalid JSON in a string, which
// still fails strict decoding into the input struct.
func jsonOrString(s string) string {
	if json.Valid([]byte(s)) {
		return s
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func TestRunRefusal(t *testing.T) {
	m := &scripted{replies: []string{reply("refusal")}}
	if _, err := newAgent(m).Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "x", func(Event) {}); err != ErrRefused {
		t.Fatalf("err = %v", err)
	}
}

func TestRunStepLimit(t *testing.T) {
	r := reply("tool_use", use("t", "list_wallets", `{}`))
	m := &scripted{replies: []string{r, r, r, r, r, r, r, r, r}}
	if _, err := newAgent(m).Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "x", func(Event) {}); err != ErrTooManySteps {
		t.Fatalf("err = %v", err)
	}
}

func TestRunMaxTokensMidToolCall(t *testing.T) {
	m := &scripted{replies: []string{reply("max_tokens", use("t", "list_wallets", `{}`))}}
	if _, err := newAgent(m).Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "x", func(Event) {}); err != ErrTooLong {
		t.Fatalf("err = %v", err)
	}
}

func TestToolSchemasAreObjects(t *testing.T) {
	for _, tl := range append(append([]tool(nil), userTools...), adminTools...) {
		if tl.def.Name == "" || tl.def.Description == "" || tl.def.Properties == nil {
			t.Errorf("%+v", tl.def)
		}
		for _, r := range tl.def.Required {
			if _, ok := tl.def.Properties[r]; !ok {
				t.Errorf("%s: required %q is not a property", tl.def.Name, r)
			}
		}
	}
}

func TestRunGivesTodaysDateOnFirstMessage(t *testing.T) {
	m := &scripted{replies: []string{reply("end_turn", text("Hi.")), reply("end_turn", text("Again."))}}
	a := newAgent(m)
	local := time.Local
	time.Local = time.FixedZone("TST", 8*3600) // as with TZ=Asia/Taipei
	t.Cleanup(func() { time.Local = local })
	a.now = func() time.Time { return time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC) } // already the 17th in Taipei

	hist, err := a.Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, nil, "hello", func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := json.Marshal(m.seen[0].Messages[0])
	if !strings.Contains(string(first), "today is Thursday, 2026-12-17 (time zone UTC+08:00)") || !strings.Contains(string(first), "hello") {
		t.Fatalf("first message = %s", first)
	}

	if _, err := a.Run(context.Background(), User, "tok", backend.User{UserID: "u1"}, hist, "more", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	later, _ := json.Marshal(m.seen[1].Messages[len(m.seen[1].Messages)-1])
	if strings.Contains(string(later), "today is") {
		t.Fatalf("date repeated on a later message: %s", later)
	}
}

// runTool runs one admin tool call through the loop and returns its result and any draft.
func runAdminTool(t *testing.T, name, input string) (llm.ToolResult, *Draft) {
	t.Helper()
	m := &scripted{replies: []string{reply("tool_use", use("t1", name, input)), reply("end_turn", text("ok"))}}
	var draft *Draft
	if _, err := newAgent(m).Run(context.Background(), Admin, "tok", adminMe, nil, "x", func(e Event) {
		if e.Type == "draft" {
			draft = e.Draft
		}
	}); err != nil {
		t.Fatal(err)
	}
	return toolResults(t, m.seen[1])[0], draft
}

func TestAdminDrafts(t *testing.T) {
	_, d := runAdminTool(t, "draft_review_request", `{"kind":"deposit","requestId":"r1","decision":"approve"}`)
	if d == nil || d.Kind != "approve" || d.Username != "alice" || d.Amount != "50" || d.RequestKind != "deposit" {
		t.Fatalf("approve draft = %+v", d)
	}
	_, d = runAdminTool(t, "draft_review_request", `{"kind":"deposit","requestId":"r1","decision":"reject","reason":"no bank transfer"}`)
	if d == nil || d.Kind != "reject" || d.Reason != "no bank transfer" {
		t.Fatalf("reject draft = %+v", d)
	}
	_, d = runAdminTool(t, "draft_set_user_status", `{"userId":"u2","status":"activated"}`)
	if d == nil || d.Kind != "status" || d.Username != "bob" || d.OldStatus != "initialized" {
		t.Fatalf("status draft = %+v", d)
	}
}

func TestAdminDraftsRefused(t *testing.T) {
	for name, c := range map[string][2]string{
		"no reason":    {"draft_review_request", `{"kind":"deposit","requestId":"r1","decision":"reject"}`},
		"not pending":  {"draft_review_request", `{"kind":"deposit","requestId":"r2","decision":"approve"}`},
		"wrong kind":   {"draft_review_request", `{"kind":"withdraw","requestId":"r1","decision":"approve"}`},
		"self":         {"draft_set_user_status", `{"userId":"admin1","status":"blocked"}`},
		"same status":  {"draft_set_user_status", `{"userId":"u1","status":"activated"}`},
		"unknown user": {"draft_set_user_status", `{"userId":"zz","status":"blocked"}`},
		"bad status":   {"draft_set_user_status", `{"userId":"u1","status":"deleted"}`},
	} {
		t.Run(name, func(t *testing.T) {
			res, d := runAdminTool(t, c[0], c[1])
			if d != nil || !res.IsError {
				t.Fatalf("draft=%+v result=%v", d, res)
			}
		})
	}
}

func TestFindUsersPages(t *testing.T) {
	res, _ := runAdminTool(t, "find_users", `{"query":"ALICE"}`)
	var out struct {
		Users    []backend.AdminUser `json:"users"`
		Scanned  int                 `json:"usersScanned"`
		Complete bool                `json:"searchedAllUsers"`
	}
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Users) != 1 || out.Users[0].UserID != "u1" || out.Scanned != 3 || !out.Complete {
		t.Fatalf("%+v", out)
	}
}

func TestUserProfileHasNoAdminTools(t *testing.T) {
	for _, tl := range adminTools {
		if _, ok := User.tool(tl.def.Name); ok && tl.def.Name != "get_wallet_history" && tl.def.Name != "list_requests" {
			t.Errorf("user profile has admin tool %s", tl.def.Name)
		}
	}
	// same-named tools must be the user versions
	ut, _ := User.tool("list_requests")
	if _, ok := ut.def.Properties["userId"]; ok {
		t.Error("user list_requests exposes userId")
	}
}
