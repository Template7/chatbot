// Package store keeps conversations in memory.
//
// Conversations are tied to the user who started them and expire after a
// period without activity. A restart forgets them; a shared store (Redis or
// Postgres) can replace this behind the same methods when the service runs
// more than one replica.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

var (
	// ErrNotFound means there is no such conversation for this user.
	ErrNotFound = errors.New("conversation not found")
	// ErrBusy means the conversation is already answering a message.
	ErrBusy = errors.New("conversation is busy")
)

// Conversation is the message history the model sees. History is append-only:
// earlier turns are never edited, so prompt caching and thinking blocks stay valid.
type Conversation struct {
	ID       string
	UserID   string
	Profile  string // which assistant (user or admin) the conversation belongs to
	Messages []anthropic.BetaMessageParam
	Updated  time.Time
	busy     bool
}

// Store holds conversations.
type Store struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	convs map[string]*Conversation
	now   func() time.Time
}

// New returns a store that forgets conversations idle for ttl and keeps at most
// maxPerUser conversations for each user (the oldest is dropped first).
func New(ttl time.Duration, maxPerUser int) *Store {
	return &Store{ttl: ttl, max: maxPerUser, convs: map[string]*Conversation{}, now: time.Now}
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Begin claims a conversation for one turn and returns a copy of its history.
// An empty id starts a new conversation. Call End when the turn is over. A
// conversation is found only by its owner and only in the profile it began in.
func (s *Store) Begin(userID, profile, id string) (*Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	if id == "" {
		s.evict(userID)
		c := &Conversation{ID: newID(), UserID: userID, Profile: profile, Updated: s.now(), busy: true}
		s.convs[c.ID] = c
		return &Conversation{ID: c.ID, UserID: userID, Profile: profile}, nil
	}
	c, ok := s.convs[id]
	if !ok || c.UserID != userID || c.Profile != profile {
		return nil, ErrNotFound
	}
	if c.busy {
		return nil, ErrBusy
	}
	c.busy = true
	return &Conversation{ID: c.ID, UserID: c.UserID, Profile: c.Profile, Messages: append([]anthropic.BetaMessageParam(nil), c.Messages...)}, nil
}

// End releases the conversation. When messages is non-nil it replaces the history.
func (s *Store) End(id string, messages []anthropic.BetaMessageParam) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[id]
	if !ok {
		return
	}
	c.busy = false
	c.Updated = s.now()
	if messages != nil {
		c.Messages = messages
	}
}

// Delete forgets a conversation.
func (s *Store) Delete(userID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.convs[id]
	if !ok || c.UserID != userID {
		return ErrNotFound
	}
	delete(s.convs, id)
	return nil
}

func (s *Store) sweep() {
	cut := s.now().Add(-s.ttl)
	for id, c := range s.convs {
		if !c.busy && c.Updated.Before(cut) {
			delete(s.convs, id)
		}
	}
}

// evict drops the user's oldest idle conversations so a new one fits.
func (s *Store) evict(userID string) {
	for {
		var oldest *Conversation
		n := 0
		for _, c := range s.convs {
			if c.UserID != userID {
				continue
			}
			n++
			if !c.busy && (oldest == nil || c.Updated.Before(oldest.Updated)) {
				oldest = c
			}
		}
		if n < s.max || oldest == nil {
			return
		}
		delete(s.convs, oldest.ID)
	}
}
