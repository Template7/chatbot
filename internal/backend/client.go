// Package backend is a small client for the Template7 backend's user API.
//
// Every call carries the end user's own access token, so the chatbot can only
// see and do what that user could in the app. It never holds admin or database
// credentials.
package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client calls the backend REST API.
type Client struct {
	base string
	http *http.Client
}

// New returns a client for the backend at baseURL (e.g. http://localhost:8080).
func New(baseURL string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: hc}
}

// Error is a non-2xx answer from the backend.
type Error struct {
	Status    int    `json:"-"`
	Code      int    `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("backend %d (code %d): %s", e.Status, e.Code, e.Message)
}

// IsUnauthorized reports whether err means the user's token was rejected.
func IsUnauthorized(err error) bool {
	var be *Error
	return errors.As(err, &be) && be.Status == http.StatusUnauthorized
}

type envelope[T any] struct {
	Data       T      `json:"data"`
	NextCursor string `json:"nextCursor"`
}

func get[T any](ctx context.Context, c *Client, token, path string, q url.Values) (envelope[T], error) {
	var out envelope[T]
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return out, err
	}
	if resp.StatusCode/100 != 2 {
		be := &Error{Status: resp.StatusCode}
		_ = json.Unmarshal(body, be)
		if be.Message == "" {
			be.Message = http.StatusText(resp.StatusCode)
		}
		return out, be
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", path, err)
	}
	return out, nil
}

// User is the signed-in user's profile.
type User struct {
	UserID   string `json:"userId"`
	Nickname string `json:"nickname"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	Status   string `json:"status"`
}

// Balance is one currency held in a wallet. Amount is a decimal string.
type Balance struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
}

// Wallet is one of the user's wallets.
type Wallet struct {
	ID       string    `json:"id"`
	Balances []Balance `json:"balances"`
}

// HistoryEntry is one change to a wallet balance.
type HistoryEntry struct {
	Direction     string `json:"direction"`
	Currency      string `json:"currency"`
	Amount        string `json:"amount"`
	BalanceBefore string `json:"balanceBefore"`
	BalanceAfter  string `json:"balanceAfter"`
	Note          string `json:"note,omitempty"`
	Timestamp     int64  `json:"timestamp"`
}

// WalletRequest is a deposit or withdraw request the user made.
type WalletRequest struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	WalletID   string `json:"walletId"`
	Currency   string `json:"currency"`
	Amount     string `json:"amount"`
	Status     string `json:"status"`
	Note       string `json:"note,omitempty"`
	ReviewNote string `json:"reviewNote,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	ReviewedAt int64  `json:"reviewedAt,omitempty"`
}

// Page is one page of a list and the cursor for the next one ("" on the last).
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// Me returns the user the token belongs to.
func (c *Client) Me(ctx context.Context, token string) (User, error) {
	r, err := get[User](ctx, c, token, "/api/v1/me", nil)
	return r.Data, err
}

// Wallets lists the user's wallets with their balances.
func (c *Client) Wallets(ctx context.Context, token string) ([]Wallet, error) {
	r, err := get[[]Wallet](ctx, c, token, "/api/v1/me/wallets", nil)
	return r.Data, err
}

// History returns a page of a wallet's balance history, newest first
// (backend v2.0.3+); NextCursor pages back in time.
func (c *Client) History(ctx context.Context, token, walletID, cursor string, limit int) (Page[HistoryEntry], error) {
	q := url.Values{"order": {"desc"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	r, err := get[[]HistoryEntry](ctx, c, token, "/api/v1/wallets/"+url.PathEscape(walletID)+"/history", q)
	return Page[HistoryEntry]{Items: r.Data, NextCursor: r.NextCursor}, err
}

// Requests lists the user's deposit or withdraw requests, newest first.
// kind is "deposit" or "withdraw"; status may be empty for all.
func (c *Client) Requests(ctx context.Context, token, kind, status, cursor string, limit int) (Page[WalletRequest], error) {
	if kind != "deposit" && kind != "withdraw" {
		return Page[WalletRequest]{}, fmt.Errorf("unknown request kind %q", kind)
	}
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	r, err := get[[]WalletRequest](ctx, c, token, "/api/v1/me/"+kind+"-requests", q)
	return Page[WalletRequest]{Items: r.Data, NextCursor: r.NextCursor}, err
}
