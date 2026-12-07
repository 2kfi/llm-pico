package responses

import (
	"sync"
	"time"
)

// Store keeps recent Responses API replies in memory so previous_response_id
// and GET /v1/responses/{id} work. The proxy has no database by design: state
// is per process, bounded, and expires, and a restart loses it.
type Store struct {
	mu      sync.Mutex
	entries map[string]*Entry
	order   []string
	max     int
	ttl     time.Duration
}

// Entry is one stored response: its wire body for retrieval, the chat messages
// a follow-up turn replays upstream, and the input items the request submitted.
type Entry struct {
	Response []byte
	Messages []any
	Input    []any
	Created  time.Time
}

// NewStore builds a store holding at most max replies for ttl.
func NewStore(max int, ttl time.Duration) *Store {
	if max <= 0 {
		max = 256
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &Store{entries: map[string]*Entry{}, max: max, ttl: ttl}
}

// Put stores a response, evicting the oldest entry when the store is full.
func (s *Store) Put(id string, response []byte, messages, input []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[id]; !exists {
		s.order = append(s.order, id)
	}
	s.entries[id] = &Entry{Response: response, Messages: messages, Input: input, Created: time.Now()}
	for len(s.order) > s.max {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
}

// Get returns a stored response unless it has expired.
func (s *Store) Get(id string) (*Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return nil, false
	}
	if time.Since(entry.Created) > s.ttl {
		delete(s.entries, id)
		return nil, false
	}
	return entry, true
}

// Delete removes a stored response.
func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return false
	}
	delete(s.entries, id)
	return true
}
