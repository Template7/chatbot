package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/shopspring/decimal"

	"github.com/Template7/chatbot/internal/backend"
)

// Backend is the part of the backend API the tools use. Every call carries the
// caller's own token; the backend decides what it may see and do.
type Backend interface {
	Wallets(ctx context.Context, token string) ([]backend.Wallet, error)
	History(ctx context.Context, token, walletID, cursor string, limit int) (backend.Page[backend.HistoryEntry], error)
	Requests(ctx context.Context, token, kind, status, cursor string, limit int) (backend.Page[backend.WalletRequest], error)

	DashboardSummary(ctx context.Context, token string) (json.RawMessage, error)
	DashboardActivity(ctx context.Context, token string, days int) (json.RawMessage, error)
	Users(ctx context.Context, token, cursor string, limit int) (backend.Page[backend.AdminUser], error)
	UserWallets(ctx context.Context, token, userID string) ([]backend.Wallet, error)
	AnyHistory(ctx context.Context, token, walletID, cursor string, limit int) (backend.Page[backend.HistoryEntry], error)
	AllRequests(ctx context.Context, token, kind, status, userID, cursor string, limit int) (backend.Page[backend.AdminWalletRequest], error)
	AuditLog(ctx context.Context, token, actorID, targetID, cursor string, limit int) (backend.Page[backend.AuditEntry], error)
}

// minorUnits mirrors the backend's currency rules (decimal places per currency).
var minorUnits = map[string]int32{"usd": 2, "ntd": 2, "jpy": 0, "cny": 2}

var maxAmount = decimal.New(1, 11)

// Currencies lists the supported currency codes.
var Currencies = []string{"usd", "ntd", "jpy", "cny"}

// Draft is an action the model proposes. The chatbot never runs it: the app
// shows it, and only the person's own confirmation sends the real request.
//
// User drafts: transfer, deposit, withdraw. Admin drafts: approve and reject (a
// deposit or withdraw request, see RequestKind) and status (an account status).
type Draft struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	FromWalletID string `json:"fromWalletId,omitempty"`
	ToWalletID   string `json:"toWalletId,omitempty"`
	WalletID     string `json:"walletId,omitempty"`
	Currency     string `json:"currency,omitempty"`
	Amount       string `json:"amount,omitempty"`
	Note         string `json:"note,omitempty"`

	RequestKind string `json:"requestKind,omitempty"` // deposit or withdraw
	RequestID   string `json:"requestId,omitempty"`
	UserID      string `json:"userId,omitempty"`
	Username    string `json:"username,omitempty"`
	Status      string `json:"status,omitempty"`         // the new account status
	OldStatus   string `json:"previousStatus,omitempty"` // the account status now
	Reason      string `json:"reason,omitempty"`         // shown to the user on a rejection
}

// toolError is a problem the model should see and can fix (bad input, unknown
// wallet). Other errors are reported to the model as a generic failure.
type toolError struct{ msg string }

func (e toolError) Error() string { return e.msg }

func badInput(format string, a ...any) error { return toolError{fmt.Sprintf(format, a...)} }

type tool struct {
	def anthropic.BetaToolParam
	run func(ctx context.Context, t *turn, input json.RawMessage) (any, error)
}

func schema(props map[string]any, required ...string) anthropic.BetaToolInputSchemaParam {
	return anthropic.BetaToolInputSchemaParam{
		Properties:  props,
		Required:    required,
		ExtraFields: map[string]any{"additionalProperties": false},
	}
}

var (
	str      = map[string]any{"type": "string"}
	currency = map[string]any{"type": "string", "enum": Currencies}
	amount   = map[string]any{"type": "string", "description": "Positive decimal amount as a string, e.g. \"12.50\". usd, ntd and cny allow 2 decimal places, jpy none."}
	note     = map[string]any{"type": "string", "description": "Optional note, at most 255 characters."}
	limit    = map[string]any{"type": "integer", "description": "Page size, 1-50. Defaults to 20."}
	cursor   = map[string]any{"type": "string", "description": "nextCursor from the previous page; omit for the first page."}
)

func def(name, desc string, s anthropic.BetaToolInputSchemaParam) anthropic.BetaToolParam {
	return anthropic.BetaToolParam{
		Name:                name,
		Description:         anthropic.String(desc),
		InputSchema:         s,
		Strict:              anthropic.Bool(true),
		EagerInputStreaming: anthropic.Bool(true),
	}
}

// decode parses tool input strictly: unknown fields and malformed JSON are
// errors, because eager input streaming hands us unvalidated input.
func decode(input json.RawMessage, v any) error {
	d := json.NewDecoder(strings.NewReader(string(input)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return badInput("invalid input: %v", err)
	}
	return nil
}

func clampLimit(n int) int {
	if n <= 0 {
		return 20
	}
	return min(n, 50)
}

func parseAmount(cur, s string) (decimal.Decimal, error) {
	places, ok := minorUnits[cur]
	if !ok {
		return decimal.Zero, badInput("unsupported currency %q; use one of %s", cur, strings.Join(Currencies, ", "))
	}
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero, badInput("invalid amount %q", s)
	}
	switch {
	case !d.IsPositive():
		return decimal.Zero, badInput("amount must be positive")
	case d.GreaterThan(maxAmount):
		return decimal.Zero, badInput("amount is above the %s limit for one action", maxAmount)
	case !d.Equal(d.Truncate(places)):
		return decimal.Zero, badInput("%s allows at most %d decimal places", cur, places)
	}
	return d, nil
}

func balanceOf(w backend.Wallet, cur string) decimal.Decimal {
	for _, b := range w.Balances {
		if b.Currency == cur {
			if d, err := decimal.NewFromString(b.Amount); err == nil {
				return d
			}
		}
	}
	return decimal.Zero
}

func (t *turn) ownWallet(ctx context.Context, id string) (backend.Wallet, error) {
	ws, err := t.backend.Wallets(ctx, t.token)
	if err != nil {
		return backend.Wallet{}, err
	}
	i := slices.IndexFunc(ws, func(w backend.Wallet) bool { return w.ID == id })
	if i < 0 {
		return backend.Wallet{}, badInput("wallet %q is not one of the user's wallets; call list_wallets", id)
	}
	return ws[i], nil
}

func checkNote(n string) error {
	if len([]rune(n)) > 255 {
		return badInput("note is longer than 255 characters")
	}
	return nil
}

var userTools = []tool{
	{
		def: def("list_wallets", "List the user's wallets and the balance held in each currency.", schema(map[string]any{})),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			if err := decode(in, &struct{}{}); err != nil {
				return nil, err
			}
			return t.backend.Wallets(ctx, t.token)
		},
	},
	{
		def: def("get_wallet_history", "List balance changes of one of the user's wallets, newest first; follow nextCursor for older entries. direction is deposit, withdraw, transferIn or transferOut; timestamp is unix ms.",
			schema(map[string]any{"walletId": str, "limit": limit, "cursor": cursor}, "walletId")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				WalletID string `json:"walletId"`
				Limit    int    `json:"limit"`
				Cursor   string `json:"cursor"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.WalletID == "" {
				return nil, badInput("walletId is required")
			}
			return t.backend.History(ctx, t.token, a.WalletID, a.Cursor, clampLimit(a.Limit))
		},
	},
	{
		def: def("list_requests", "List the user's deposit or withdraw requests, newest first. Times are unix ms.",
			schema(map[string]any{
				"kind":   map[string]any{"type": "string", "enum": []string{"deposit", "withdraw"}},
				"status": map[string]any{"type": "string", "enum": []string{"pending", "approved", "rejected", "cancelled"}, "description": "Omit for every status."},
				"limit":  limit, "cursor": cursor,
			}, "kind")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				Kind   string `json:"kind"`
				Status string `json:"status"`
				Limit  int    `json:"limit"`
				Cursor string `json:"cursor"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.Kind != "deposit" && a.Kind != "withdraw" {
				return nil, badInput("kind must be deposit or withdraw")
			}
			return t.backend.Requests(ctx, t.token, a.Kind, a.Status, a.Cursor, clampLimit(a.Limit))
		},
	},
	{
		def: def("draft_transfer", "Prepare a transfer from one of the user's wallets to another wallet (the user's own or someone else's, by wallet id). This does NOT move money: the app shows the draft and the user confirms or discards it there.",
			schema(map[string]any{"fromWalletId": str, "toWalletId": str, "currency": currency, "amount": amount, "note": note},
				"fromWalletId", "toWalletId", "currency", "amount")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				From     string `json:"fromWalletId"`
				To       string `json:"toWalletId"`
				Currency string `json:"currency"`
				Amount   string `json:"amount"`
				Note     string `json:"note"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			d, err := parseAmount(a.Currency, a.Amount)
			if err != nil {
				return nil, err
			}
			if a.To == "" {
				return nil, badInput("toWalletId is required")
			}
			if a.To == a.From {
				return nil, badInput("source and destination wallets must differ")
			}
			if err := checkNote(a.Note); err != nil {
				return nil, err
			}
			w, err := t.ownWallet(ctx, a.From)
			if err != nil {
				return nil, err
			}
			if have := balanceOf(w, a.Currency); have.LessThan(d) {
				return nil, badInput("insufficient balance: the wallet holds %s %s", have, a.Currency)
			}
			return t.draft(Draft{Kind: "transfer", FromWalletID: a.From, ToWalletID: a.To, Currency: a.Currency, Amount: d.String(), Note: a.Note}), nil
		},
	},
	walletRequestTool("deposit", "Prepare a request to deposit money into one of the user's wallets. An admin approves it later. This does NOT submit anything: the app shows the draft and the user confirms or discards it there."),
	walletRequestTool("withdraw", "Prepare a request to withdraw money from one of the user's wallets. An admin approves it later. This does NOT submit anything: the app shows the draft and the user confirms or discards it there."),
}

func walletRequestTool(kind, desc string) tool {
	return tool{
		def: def("draft_"+kind+"_request", desc,
			schema(map[string]any{"walletId": str, "currency": currency, "amount": amount, "note": note}, "walletId", "currency", "amount")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				WalletID string `json:"walletId"`
				Currency string `json:"currency"`
				Amount   string `json:"amount"`
				Note     string `json:"note"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			d, err := parseAmount(a.Currency, a.Amount)
			if err != nil {
				return nil, err
			}
			if err := checkNote(a.Note); err != nil {
				return nil, err
			}
			w, err := t.ownWallet(ctx, a.WalletID)
			if err != nil {
				return nil, err
			}
			if kind == "withdraw" {
				if have := balanceOf(w, a.Currency); have.LessThan(d) {
					return nil, badInput("insufficient balance: the wallet holds %s %s", have, a.Currency)
				}
			}
			return t.draft(Draft{Kind: kind, WalletID: a.WalletID, Currency: a.Currency, Amount: d.String(), Note: a.Note}), nil
		},
	}
}

// errorText is what the model sees for a failed tool call.
func errorText(err error) string {
	var te toolError
	if errors.As(err, &te) {
		return te.msg
	}
	if backend.IsUnauthorized(err) {
		return "the user's session has expired; ask them to sign in again"
	}
	var be *backend.Error
	if errors.As(err, &be) {
		return "the backend refused: " + be.Message
	}
	return "the tool failed; tell the user to try again later"
}
