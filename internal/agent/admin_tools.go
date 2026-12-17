package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Template7/chatbot/internal/backend"
)

// Admin list routes allow at most 200 rows a page; searches stop after scanPages.
const (
	scanPage  = 200
	scanPages = 10
)

var (
	kindProp      = map[string]any{"type": "string", "enum": []string{"deposit", "withdraw"}}
	reqStatusProp = map[string]any{"type": "string", "enum": []string{"pending", "approved", "rejected", "cancelled"}, "description": "Omit for every status."}
	acctStatus    = map[string]any{"type": "string", "enum": []string{"initialized", "activated", "blocked"}}
)

func noInput(f func(ctx context.Context, t *turn) (any, error)) func(context.Context, *turn, json.RawMessage) (any, error) {
	return func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
		if err := decode(in, &struct{}{}); err != nil {
			return nil, err
		}
		return f(ctx, t)
	}
}

// findUser pages through the user list for one user id.
func (t *turn) findUser(ctx context.Context, userID string) (backend.AdminUser, error) {
	cursor := ""
	for range scanPages {
		p, err := t.backend.Users(ctx, t.token, cursor, scanPage)
		if err != nil {
			return backend.AdminUser{}, err
		}
		for _, u := range p.Items {
			if u.UserID == userID {
				return u, nil
			}
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	return backend.AdminUser{}, badInput("no user with id %q; use find_users", userID)
}

// findPending pages through pending requests of a kind for one request id.
func (t *turn) findPending(ctx context.Context, kind, id string) (backend.AdminWalletRequest, error) {
	cursor := ""
	for range scanPages {
		p, err := t.backend.AllRequests(ctx, t.token, kind, "pending", "", cursor, scanPage)
		if err != nil {
			return backend.AdminWalletRequest{}, err
		}
		for _, r := range p.Items {
			if r.ID == id {
				return r, nil
			}
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	return backend.AdminWalletRequest{}, badInput("no pending %s request with id %q; it may already be reviewed or cancelled", kind, id)
}

func (t *turn) username(ctx context.Context, userID string) string {
	if u, err := t.findUser(ctx, userID); err == nil {
		return u.Username
	}
	return ""
}

var adminTools = []tool{
	{
		def: def("dashboard_summary", "Service totals right now: users by status, money held per currency, pending deposits and withdrawals per currency, and today's activity (UTC).", schema(map[string]any{})),
		run: noInput(func(ctx context.Context, t *turn) (any, error) { return t.backend.DashboardSummary(ctx, t.token) }),
	},
	{
		def: def("dashboard_activity", "Per-day totals of deposits, withdrawals, transfers and new users for the last N UTC days, oldest first.",
			schema(map[string]any{"days": map[string]any{"type": "integer", "description": "1-90, default 7."}})),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				Days int `json:"days"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.Days <= 0 {
				a.Days = 7
			}
			return t.backend.DashboardActivity(ctx, t.token, min(a.Days, 90))
		},
	},
	{
		def: def("find_users", "Find users whose username, nickname or email contains query (case-insensitive), optionally only with one account status. Omit query to list users. Returns at most 25 matches.",
			schema(map[string]any{"query": str, "status": acctStatus})),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				Query  string `json:"query"`
				Status string `json:"status"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			q := strings.ToLower(strings.TrimSpace(a.Query))
			var found []backend.AdminUser
			scanned, cursor, complete := 0, "", false
			for range scanPages {
				p, err := t.backend.Users(ctx, t.token, cursor, scanPage)
				if err != nil {
					return nil, err
				}
				scanned += len(p.Items)
				for _, u := range p.Items {
					hay := strings.ToLower(u.Username + "\n" + u.Nickname + "\n" + u.Email)
					if (q == "" || strings.Contains(hay, q)) && (a.Status == "" || u.Status == a.Status) && len(found) < 25 {
						found = append(found, u)
					}
				}
				if p.NextCursor == "" {
					complete = true
					break
				}
				cursor = p.NextCursor
			}
			return map[string]any{"users": found, "usersScanned": scanned, "searchedAllUsers": complete}, nil
		},
	},
	{
		def: def("get_user_wallets", "List a user's wallets and the balance in each currency.", schema(map[string]any{"userId": str}, "userId")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				UserID string `json:"userId"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.UserID == "" {
				return nil, badInput("userId is required")
			}
			return t.backend.UserWallets(ctx, t.token, a.UserID)
		},
	},
	{
		def: def("get_wallet_history", "List balance changes of any wallet, newest first. direction is deposit, withdraw, transferIn or transferOut; timestamp is a local date and time.",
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
			return t.backend.AnyHistory(ctx, t.token, a.WalletID, a.Cursor, clampLimit(a.Limit))
		},
	},
	{
		def: def("list_requests", "List deposit or withdraw requests from all users (or one user), newest first. Times are local dates and times.",
			schema(map[string]any{"kind": kindProp, "status": reqStatusProp, "userId": str, "limit": limit, "cursor": cursor}, "kind")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				Kind   string `json:"kind"`
				Status string `json:"status"`
				UserID string `json:"userId"`
				Limit  int    `json:"limit"`
				Cursor string `json:"cursor"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.Kind != "deposit" && a.Kind != "withdraw" {
				return nil, badInput("kind must be deposit or withdraw")
			}
			return t.backend.AllRequests(ctx, t.token, a.Kind, a.Status, a.UserID, a.Cursor, clampLimit(a.Limit))
		},
	},
	{
		def: def("audit_log", "List admin actions, newest first, optionally by the admin who acted (actorId) or the user or wallet acted on (targetId).",
			schema(map[string]any{"actorId": str, "targetId": str, "limit": limit, "cursor": cursor})),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				ActorID  string `json:"actorId"`
				TargetID string `json:"targetId"`
				Limit    int    `json:"limit"`
				Cursor   string `json:"cursor"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			return t.backend.AuditLog(ctx, t.token, a.ActorID, a.TargetID, a.Cursor, clampLimit(a.Limit))
		},
	},
	{
		def: def("draft_review_request", "Prepare approving or rejecting a pending deposit or withdraw request. This does NOT change anything: the console shows the draft and the admin confirms or discards it there. A rejection needs a reason, which the user will see.",
			schema(map[string]any{
				"kind":      kindProp,
				"requestId": str,
				"decision":  map[string]any{"type": "string", "enum": []string{"approve", "reject"}},
				"reason":    map[string]any{"type": "string", "description": "Required to reject; at most 255 characters."},
			}, "kind", "requestId", "decision")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				Kind      string `json:"kind"`
				RequestID string `json:"requestId"`
				Decision  string `json:"decision"`
				Reason    string `json:"reason"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			if a.Kind != "deposit" && a.Kind != "withdraw" {
				return nil, badInput("kind must be deposit or withdraw")
			}
			a.Reason = strings.TrimSpace(a.Reason)
			switch a.Decision {
			case "approve":
				a.Reason = ""
			case "reject":
				if a.Reason == "" {
					return nil, badInput("a rejection needs a reason; ask the admin for one")
				}
				if err := checkNote(a.Reason); err != nil {
					return nil, err
				}
			default:
				return nil, badInput("decision must be approve or reject")
			}
			r, err := t.findPending(ctx, a.Kind, a.RequestID)
			if err != nil {
				return nil, err
			}
			return t.draft(Draft{
				Kind: a.Decision, RequestKind: a.Kind, RequestID: r.ID, UserID: r.UserID, Username: t.username(ctx, r.UserID),
				WalletID: r.WalletID, Currency: r.Currency, Amount: r.Amount, Note: r.Note, Reason: a.Reason,
			}), nil
		},
	},
	{
		def: def("draft_set_user_status", "Prepare changing a user's account status (activated, blocked, or initialized). Blocking signs them out everywhere. This does NOT change anything: the console shows the draft and the admin confirms or discards it there.",
			schema(map[string]any{"userId": str, "status": acctStatus}, "userId", "status")),
		run: func(ctx context.Context, t *turn, in json.RawMessage) (any, error) {
			var a struct {
				UserID string `json:"userId"`
				Status string `json:"status"`
			}
			if err := decode(in, &a); err != nil {
				return nil, err
			}
			switch a.Status {
			case "initialized", "activated", "blocked":
			default:
				return nil, badInput("status must be initialized, activated or blocked")
			}
			if a.UserID == t.me.UserID {
				return nil, badInput("admins can't change their own account status")
			}
			u, err := t.findUser(ctx, a.UserID)
			if err != nil {
				return nil, err
			}
			if u.Status == a.Status {
				return nil, badInput("%s is already %s", u.Username, a.Status)
			}
			return t.draft(Draft{Kind: "status", UserID: u.UserID, Username: u.Username, Status: a.Status, OldStatus: u.Status}), nil
		},
	},
}
