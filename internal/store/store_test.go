package store

import (
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

func TestBusyAndExpiry(t *testing.T) {
	s := New(time.Minute, 5)
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }

	c, err := s.Begin("u", "user", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Begin("u", "user", c.ID); err != ErrBusy {
		t.Fatalf("want busy, got %v", err)
	}
	s.End(c.ID, []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("hi"))})
	c2, err := s.Begin("u", "user", c.ID)
	if err != nil || len(c2.Messages) != 1 {
		t.Fatalf("resume: %v %d", err, len(c2.Messages))
	}
	s.End(c.ID, nil) // failed turn keeps the old history
	now = now.Add(2 * time.Minute)
	if _, err := s.Begin("u", "user", c.ID); err != ErrNotFound {
		t.Fatalf("want expired, got %v", err)
	}
}

func TestPerUserCap(t *testing.T) {
	s := New(time.Hour, 2)
	var ids []string
	for range 3 {
		c, _ := s.Begin("u", "user", "")
		s.End(c.ID, nil)
		ids = append(ids, c.ID)
	}
	if _, err := s.Begin("u", "user", ids[0]); err != ErrNotFound {
		t.Fatalf("oldest should be evicted, got %v", err)
	}
	if _, err := s.Begin("u", "user", ids[2]); err != nil {
		t.Fatal(err)
	}
}

func TestProfileIsolation(t *testing.T) {
	s := New(time.Hour, 5)
	c, _ := s.Begin("u", "user", "")
	s.End(c.ID, nil)
	if _, err := s.Begin("u", "admin", c.ID); err != ErrNotFound {
		t.Fatalf("a user conversation must not open as admin, got %v", err)
	}
}
