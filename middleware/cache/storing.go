package cache

import (
	"sync"
)

// storingKeys are the keys that requests are writing to an external Storage, each from one request at a time.
type storingKeys struct {
	keys map[string]*storingKey
	mu   sync.Mutex
}

type storingKey struct {
	answered uint64 // when the handler of the request that writes returned
	outdated bool
}

// begin reports whether the request may write key. One that may not, and began after the handler of the one that writes
// had returned, may have a newer response: what is being written is outdated then. Requests that ran side by side are not
// told apart, so that a burst of misses leaves an entry.
func (s *storingKeys) begin(key string, began, answered uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if writing := s.keys[key]; writing != nil {
		writing.outdated = writing.outdated || began >= writing.answered
		return false
	}
	if s.keys == nil {
		s.keys = make(map[string]*storingKey)
	}
	s.keys[key] = &storingKey{answered: answered}
	return true
}

// finished ends the write of key unless it is outdated: its entry has to be removed before end.
func (s *storingKeys) finished(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys[key].outdated {
		return false
	}
	delete(s.keys, key)
	return true
}

func (s *storingKeys) end(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, key)
}
