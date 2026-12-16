package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"code":1024,"message":"token unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/api/v1/me/wallets":
			_, _ = w.Write([]byte(`{"code":3000,"data":[{"id":"w1","balances":[{"currency":"usd","amount":"5"}]}]}`))
		case "/api/v1/wallets/w1/history":
			if r.URL.Query().Get("limit") != "5" || r.URL.Query().Get("cursor") != "c1" || r.URL.Query().Get("order") != "desc" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":[{"direction":"deposit","amount":"5"}],"nextCursor":"c2"}`))
		case "/api/v1/me/withdraw-requests":
			_, _ = w.Write([]byte(`{"data":[{"id":"r1","status":"pending"}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/", nil)
	ctx := context.Background()

	ws, err := c.Wallets(ctx, "good")
	if err != nil || len(ws) != 1 || ws[0].Balances[0].Amount != "5" {
		t.Fatalf("wallets: %v %+v", err, ws)
	}
	h, err := c.History(ctx, "good", "w1", "c1", 5)
	if err != nil || h.NextCursor != "c2" || len(h.Items) != 1 {
		t.Fatalf("history: %v %+v", err, h)
	}
	rq, err := c.Requests(ctx, "good", "withdraw", "pending", "", 0)
	if err != nil || rq.Items[0].ID != "r1" {
		t.Fatalf("requests: %v %+v", err, rq)
	}
	if _, err := c.Me(ctx, "bad"); !IsUnauthorized(err) {
		t.Fatalf("want unauthorized, got %v", err)
	}
	if _, err := c.Requests(ctx, "good", "loan", "", "", 0); err == nil {
		t.Fatal("unknown kind accepted")
	}
}
