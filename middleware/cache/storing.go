package cache

import (
	"context"
	"sync"
	"time"
)

// storingKeys lets one request at a time write a key to an external Storage, whose body and metadata are two writes, and
// keeps an older response from replacing a newer one. Its times are those of the purgeTable clock.
type storingKeys struct {
	ended       *purgeTable // when each key was last written
	began       *purgeTable // when the newest request that wrote it began
	invalidated *purgeTable // when the app last ended its entry
	kept        *purgeTable // the same, for an entry the Storage failed to delete
	writing     map[string]*storingKey
	mu          sync.Mutex
}

// storingKey is a request that writes a key, or waits to.
type storingKey struct {
	next     *storingKey // the newest refresh that came meanwhile, which waits
	turn     chan bool   // tells a request that waits whether it may write
	began    uint64
	answered uint64 // when its handler returned
	refresh  bool   // it asked for a fresh response, or the app ended the entry for it
	dropped  bool   // the app ended the entry while it was written
}

func newStoringKeys(now func() time.Time) *storingKeys {
	return &storingKeys{
		ended: newPurgeTable(now), began: newPurgeTable(now), invalidated: newPurgeTable(now), kept: newPurgeTable(now),
		writing: make(map[string]*storingKey),
	}
}

// follows reports whether k may have a newer response than earlier. Those that ran side by side are not told apart.
func (k *storingKey) follows(earlier *storingKey) bool { return k.began >= earlier.answered }

// begin reports whether a request may write key, which end has to follow. While another one writes, the newest of those
// that ask for a fresh response waits for its turn. Any other could have been served the entry being written, and gives up:
// a page asked for all the time would be written over and over otherwise. The same goes for an entry written since.
func (s *storingKeys) begin(ctx context.Context, key string, request *storingKey) bool {
	if !s.claim(key, request) {
		return false
	}
	if request.turn == nil {
		return true
	}
	select {
	case mayWrite := <-request.turn:
		return mayWrite
	case <-ctx.Done():
		return !s.withdraw(key, request) && <-request.turn
	}
}

// withdraw reports whether request was still waiting for key, and ends that. Otherwise it has been told already.
func (s *storingKeys) withdraw(key string, request *storingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.writing[key]
	if current == nil || current.next != request {
		return false
	}
	current.next = nil
	return true
}

// claim reports whether request may write key, now or, when it has a turn, once told.
func (s *storingKeys) claim(key string, request *storingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.superseded(key, request) {
		return false
	}
	current := s.writing[key]
	if current == nil {
		s.writing[key] = request
		return true
	}
	if !request.refresh || !request.follows(current) || (current.next != nil && !request.follows(current.next)) {
		return false
	}
	if current.next != nil {
		current.next.turn <- false
	}
	request.turn = make(chan bool, 1)
	current.next = request
	return true
}

// superseded reports whether the app ended the entry since request began, or key was written meanwhile, for a refresh by a
// request that began after its handler returned. The stamp is one later than asked about, as one taken at the same time settles nothing.
func (s *storingKeys) superseded(key string, request *storingKey) bool {
	if s.invalidatedSince(key, request.began) {
		return true
	}
	if request.refresh {
		return s.began.ends(s.began.slot("", key), request.answered+1)
	}
	return s.ended.ends(s.ended.slot("", key), request.began+1)
}

// busy reports whether a request is writing key.
func (s *storingKeys) busy(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writing[key] != nil
}

// dropped reports whether the entry being written for key was ended meanwhile.
func (s *storingKeys) dropped(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.writing[key]
	return current != nil && current.dropped
}

// invalidate ends what requests that began before now store for key: the entry being written, and what has yet to be.
func (s *storingKeys) invalidate(key string, now uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidated.mark(s.invalidated.slot("", key), now)
	current := s.writing[key]
	if current == nil {
		return
	}
	current.dropped = true
	if current.next != nil {
		current.next.turn <- false
		current.next = nil
	}
}

// keep records that the entry of key is still there, though ended for having been stored by a request that began before at.
// Apart from invalidated, whose every mark would end the older entries of the keys that share its slot.
func (s *storingKeys) keep(key string, at uint64) { s.kept.mark(s.kept.slot("", key), at) }

// keeps reports whether the entry of key stored by a request that began at stored is one that keep recorded.
func (s *storingKeys) keeps(key string, stored uint64) bool {
	return s.kept.slots.Load() != nil && s.kept.ends(s.kept.slot("", key), stored+1)
}

// invalidatedSince reports whether the app ended the entry of key after a request that began at began.
func (s *storingKeys) invalidatedSince(key string, began uint64) bool {
	return s.invalidated.ends(s.invalidated.slot("", key), began+1)
}

func (s *storingKeys) end(key string, now uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.writing[key]
	s.ended.mark(s.ended.slot("", key), now)
	s.began.mark(s.began.slot("", key), current.began)
	if current.next == nil {
		delete(s.writing, key)
		return
	}
	s.writing[key] = current.next
	current.next.turn <- true
}
