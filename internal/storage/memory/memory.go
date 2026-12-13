// Package memory Is a copy of the storage memory from the external storage packet as a purpose to test the behavior
// in the unittests when using a storages from these packets
package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
)

// Storage provides an in-memory implementation of the storage interface for
// testing purposes.
// Storage is safe for concurrent use, except when callers keep using the live
// map returned by Conn. Access to that map requires external synchronization.
type Storage struct {
	db         map[string]Entry
	done       chan struct{}
	gcExited   chan struct{}
	gcInterval time.Duration
	mux        sync.RWMutex
	closeOnce  sync.Once
}

// Entry represents a value stored in memory along with its expiration.
type Entry struct {
	data []byte
	// max value is 4294967295 -> Sun Feb 07 2106 06:28:15 GMT+0000
	expiry uint32
}

// New creates a new memory storage.
func New(config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// Create storage
	store := &Storage{
		db:         make(map[string]Entry),
		gcInterval: cfg.GCInterval,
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
	s.db[keyCopy] = e
	s.mux.Unlock()
	return nil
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

// errCounterOverflow leaves the count as it was, as Redis's INCRBY does.
var errCounterOverflow = errors.New("memory storage: increment overflows the counter")

// IncrementWithContext atomically adds delta to the counter under key, the
// optional fiber.IncrementStorage capability: a key without a live counter
// starts one at delta that expires after exp, unless delta is below 1, and the
// expiry of a live counter never changes. Counters expire by whole seconds, as
// every entry does.
func (s *Storage) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	if err := wrapContextError(ctx, "increment"); err != nil {
		return 0, 0, err
	}
	s.mux.Lock()
	defer s.mux.Unlock()
	now := utils.Timestamp()
	if v, ok := s.db[key]; ok && v.expiry > now {
		if count, err := strconv.ParseInt(utils.UnsafeString(v.data), 10, 64); err == nil {
			if (delta > 0 && count > math.MaxInt64-delta) || (delta < 0 && count < math.MinInt64-delta) {
				return 0, 0, errCounterOverflow
			}
			count += delta
			// A string key is stored anew on assignment, so it is copied as Set copies it.
			s.db[utils.CopyString(key)] = Entry{data: strconv.AppendInt(nil, count, 10), expiry: v.expiry}
			return count, timeLeft(v.expiry), nil
		}
	}
	if delta < 1 {
		return 0, 0, nil
	}
	expiry := absoluteExpiry(exp)
	s.db[utils.CopyString(key)] = Entry{data: strconv.AppendInt(nil, delta, 10), expiry: expiry}
	return delta, timeLeft(expiry), nil
}

// timeLeft is the wall-clock time until expiry. The cached timestamp an entry expires by lags the wall
// clock, so the counter lives at least that long, as fiber.IncrementStorage requires of the ttl.
func timeLeft(expiry uint32) time.Duration {
	return max(time.Until(time.Unix(int64(expiry), 0)), 0)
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
