// Package memory Is a copy of the storage memory from the external storage packet as a purpose to test the behavior
// in the unittests when using a storages from these packets
package memory

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
)

// Storage provides an in-memory implementation of the storage interface for
// testing purposes.
// Storage is safe for concurrent use, except when callers keep using the live
// map returned by Conn. Access to that map requires external synchronization.
type Storage struct {
	db       map[string]Entry
	done     chan struct{}
	gcExited chan struct{}
	// order holds the keys of db in the order they were set, oldest first from head on, when maxEntries
	// bounds the storage. A slot whose key was set again, deleted or expired since is stale and skipped.
	order      []orderedKey
	gcInterval time.Duration
	head       int
	maxEntries int
	mux        sync.RWMutex
	closeOnce  sync.Once
	seq        uint32 // the stamp of the last Set, when maxEntries bounds the storage
}

// Entry represents a value stored in memory along with its expiration.
type Entry struct {
	data []byte
	// max value is 4294967295 -> Sun Feb 07 2106 06:28:15 GMT+0000
	expiry uint32
	// seq stamps the Set that stored the entry when the storage bounds its entries, matching the entry's
	// slot in Storage.order. It fills what would be padding, so an Entry takes no more room for it.
	seq uint32
}

// orderedKey is a slot of Storage.order: a key and the stamp of the Set that stored it.
type orderedKey struct {
	key string
	seq uint32
}

// New creates a new memory storage.
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create storage
	store := &Storage{
		db:         make(map[string]Entry),
		gcInterval: cfg.GCInterval,
		maxEntries: cfg.MaxEntries,
		done:       make(chan struct{}),
		gcExited:   make(chan struct{}),
	}

	// Start garbage collector
	utils.StartTimeStampUpdater()
	go store.gc()

	return store
}

// Get returns the stored value for key, ignoring missing or expired entries by
// returning nil.
func (s *Storage) Get(key string) ([]byte, error) {
	if key == "" {
		return nil, nil
	}
	s.mux.RLock()
	v, ok := s.db[key]
	s.mux.RUnlock()

	if !ok || v.expiry != 0 && v.expiry <= utils.Timestamp() {
		return nil, nil
	}

	// Return a copy to prevent callers from mutating stored data
	return utils.CopyBytes(v.data), nil
}

// GetWithContext retrieves the value for the given key while honoring context
// cancellation.
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if err := wrapContextError(ctx, "get"); err != nil {
		return nil, err
	}
	return s.Get(key)
}

// Set saves val under key, expiring after exp rounded up to whole seconds; a
// non-positive exp keeps the entry indefinitely.
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	// Ain't Nobody Got Time For That
	if key == "" || len(val) == 0 {
		return nil
	}

	var expire uint32
	if exp > 0 {
		expire = absoluteExpiry(exp)
	}

	// Copy both key and value to avoid unsafe reuse from sync.Pool
	keyCopy := utils.CopyString(key)
	valCopy := utils.CopyBytes(val)

	e := Entry{data: valCopy, expiry: expire}
	s.mux.Lock()
	if s.maxEntries > 0 {
		if s.seq == math.MaxUint32 {
			s.restamp()
		}
		s.seq++
		e.seq = s.seq
		s.order = append(s.order, orderedKey{key: keyCopy, seq: e.seq})
	}
	s.db[keyCopy] = e
	if s.maxEntries > 0 {
		s.evict()
	}
	s.mux.Unlock()
	return nil
}

// restamp numbers the live slots of order afresh from 1, in order, and drops the stale ones, so that the stamps
// the next Sets take match no slot: called before the counter wraps, once in 2^32 Sets. Called with mux held.
func (s *Storage) restamp() {
	live := s.order[:0]
	var n uint32
	for _, slot := range s.order[s.head:] {
		if e, ok := s.db[slot.key]; ok && e.seq == slot.seq {
			n++
			e.seq, slot.seq = n, n
			s.db[slot.key] = e
			live = append(live, slot)
		}
	}
	clear(s.order[len(live):])
	s.order, s.head, s.seq = live, 0, n
}

// evict drops the entries set longest ago until db holds at most maxEntries, skipping the stale slots of
// order, and compacts order once more than half of it is popped or its stale slots outnumber the entries,
// so it stays in proportion to db. Called with mux held.
func (s *Storage) evict() {
	for len(s.db) > s.maxEntries && s.head < len(s.order) {
		slot := s.order[s.head]
		s.order[s.head] = orderedKey{}
		s.head++
		if e, ok := s.db[slot.key]; ok && e.seq == slot.seq {
			delete(s.db, slot.key)
		}
	}
	if s.head <= len(s.order)/2 && len(s.order)-s.head <= 2*len(s.db)+64 {
		return
	}
	// Written behind the read position, which the live slots never overtake.
	live := s.order[:0]
	for _, slot := range s.order[s.head:] {
		if e, ok := s.db[slot.key]; ok && e.seq == slot.seq {
			live = append(live, slot)
		}
	}
	clear(s.order[len(live):])
	s.order, s.head = live, 0
}

// SetWithContext sets the value for the given key while honoring context
// cancellation.
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if err := wrapContextError(ctx, "set"); err != nil {
		return err
	}
	return s.Set(key, val, exp)
}

// Delete removes the value stored for key.
func (s *Storage) Delete(key string) error {
	// Ain't Nobody Got Time For That
	if key == "" {
		return nil
	}
	s.mux.Lock()
	delete(s.db, key)
	s.mux.Unlock()
	return nil
}

// DeleteWithContext removes the value for the given key while honoring
// context cancellation.
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if err := wrapContextError(ctx, "delete"); err != nil {
		return err
	}
	return s.Delete(key)
}

// Reset clears all keys and values from the storage map.
func (s *Storage) Reset() error {
	ndb := make(map[string]Entry)
	s.mux.Lock()
	s.db = ndb
	s.order, s.head = nil, 0
	s.mux.Unlock()
	return nil
}

// ResetWithContext clears all stored keys while honoring context
// cancellation.
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if err := wrapContextError(ctx, "reset"); err != nil {
		return err
	}
	return s.Reset()
}

// Close stops the background garbage collector and releases resources
// associated with the storage instance. It blocks until the GC goroutine has
// exited and is safe to call multiple times from any number of goroutines.
func (s *Storage) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
	})
	<-s.gcExited
	return nil
}

func (s *Storage) gc() {
	// Close gcExited first so a panic in NewTicker (e.g. non-positive
	// gcInterval) still unblocks Close.
	defer close(s.gcExited)
	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()
	var expired []string

	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			ts := utils.Timestamp()
			expired = expired[:0]
			s.mux.RLock()
			for id, v := range s.db {
				if v.expiry != 0 && v.expiry < ts {
					expired = append(expired, id)
				}
			}
			s.mux.RUnlock()

			if len(expired) == 0 {
				// avoid locking if nothing to delete
				continue
			}

			s.mux.Lock()
			// Double-checked locking.
			// We might have replaced the item in the meantime.
			for i := range expired {
				v := s.db[expired[i]]
				if v.expiry != 0 && v.expiry <= ts {
					delete(s.db, expired[i])
				}
			}
			s.mux.Unlock()
		}
	}
}

// Conn returns the underlying storage map. The returned map remains shared with
// the storage, so callers must not modify it and must synchronize any access
// that overlaps with other storage operations.
func (s *Storage) Conn() map[string]Entry {
	s.mux.RLock()
	defer s.mux.RUnlock()
	return s.db
}

// Keys returns all keys stored in the memory storage.
func (s *Storage) Keys() ([][]byte, error) {
	s.mux.RLock()
	defer s.mux.RUnlock()

	if len(s.db) == 0 {
		return nil, nil
	}

	ts := utils.Timestamp()
	keys := make([][]byte, 0, len(s.db))
	for key, v := range s.db {
		// Filter out the expired keys
		if v.expiry == 0 || v.expiry > ts {
			keys = append(keys, []byte(key))
		}
	}

	// Double check if no valid keys were found
	if len(keys) == 0 {
		return nil, nil
	}

	return keys, nil
}

func wrapContextError(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory storage %s: %w", op, err)
	}
	return nil
}

// absoluteExpiry turns a positive expiration into the whole-second timestamp an
// entry expires at, saturating instead of wrapping: a near-maximum value added
// to the current timestamp would otherwise land in the past and expire at once.
func absoluteExpiry(exp time.Duration) uint32 {
	now := utils.Timestamp()
	secs := ceilSeconds(exp)
	if secs > math.MaxUint32-now {
		return math.MaxUint32
	}
	return secs + now
}

// ceilSeconds converts a positive duration to whole seconds, rounding up.
func ceilSeconds(d time.Duration) uint32 {
	// Divide before rounding up: adding a second first overflows for a duration
	// near the top of the range and wraps into a tiny, immediately expired value.
	secs := d / time.Second
	if d%time.Second != 0 {
		secs++
	}
	if secs > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(secs) //nolint:gosec // G115: bounded by the MaxUint32 check above
}
