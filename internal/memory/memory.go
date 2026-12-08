// Package memory provides a high-performance in-memory storage that can store
// any type without encoding overhead. Unlike the standard storage interface,
// this storage works directly with Go types for maximum speed.
//
// # Safety Considerations
//
// This storage automatically performs defensive copying for:
//   - String keys: Copied to prevent corruption from pooled buffers
//   - []byte values: Copied on both Set and Get to prevent external mutation
//
// For other types (structs, ints, etc.), Go's value semantics provide natural
// protection. However, if storing pointers or slices of non-byte types,
// callers are responsible for not mutating the underlying data.
//
// This storage is primarily used internally by middleware for performance-
// critical operations where the stored data types are known and controlled.
package memory

import (
	"math"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
)

// Storage stores arbitrary values in memory for use in tests and benchmarks.
// Storage is safe for concurrent use.
type Storage struct {
	// data holds a pointer to each item so that Set can replace the value of a key
	// that is already stored in place. Assigning to a map entry replaces its string
	// key as well, so a map of values needed a fresh copy of the key on every Set,
	// which was the one allocation a rate-limited request made here. An item is only
	// read or written with mu held.
	data map[string]*item
	mu   sync.RWMutex
}

type item struct {
	v any // val
	// max value is 4294967295 -> Sun Feb 07 2106 06:28:15 GMT+0000
	e uint32 // exp
}

// New constructs an in-memory Storage initialized with a background GC loop.
func New() *Storage {
	store := &Storage{
		data: make(map[string]*item),
	}
	utils.StartTimeStampUpdater()
	go store.gc(1 * time.Second)
	return store
}

// Get retrieves the value stored under key, returning nil when the entry does
// not exist or has expired.
//
// For []byte values, this returns a defensive copy to prevent callers from
// mutating the stored data. Other types are returned as-is.
func (s *Storage) Get(key string) any {
	var v item
	s.mu.RLock()
	stored, ok := s.data[key]
	if ok {
		// Copied under the lock: Set writes the item in place.
		v = *stored
	}
	s.mu.RUnlock()
	if !ok || v.e != 0 && v.e <= utils.Timestamp() {
		return nil
	}

	// Defensive copy for byte slices to prevent external mutation
	if b, ok := v.v.([]byte); ok {
		return utils.CopyBytes(b)
	}

	return v.v
}

// Set stores val under key and applies the optional ttl before expiring the
// entry. A non-positive ttl keeps the item forever.
//
// String keys are defensively copied to prevent corruption from pooled buffers,
// once: a key that is already stored keeps the copy it was first stored under.
// []byte values are also copied to prevent external mutation of stored data.
// Other types are stored as-is (structs are copied by value automatically).
func (s *Storage) Set(key string, val any, ttl time.Duration) {
	var exp uint32
	if ttl > 0 {
		exp = absoluteExpiry(ttl)
	}

	// Copy byte slices to prevent external mutation
	if b, ok := val.([]byte); ok {
		val = utils.CopyBytes(b)
	}

	s.mu.Lock()
	if stored, ok := s.data[key]; ok {
		stored.v, stored.e = val, exp
	} else {
		// Defensive copy to prevent unsafe reuse from sync.Pool
		s.data[utils.CopyString(key)] = &item{e: exp, v: val}
	}
	s.mu.Unlock()
}

// Delete removes key and its associated value from the storage.
func (s *Storage) Delete(key string) {
	s.mu.Lock()
	delete(s.data, key)
	s.mu.Unlock()
}

// DeleteIf removes key only when matches accepts its current value. The
// predicate runs under the storage lock and must not call back into Storage.
func (s *Storage) DeleteIf(key string, matches func(any) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.data[key]
	if !ok || !matches(entry.v) {
		return false
	}

	delete(s.data, key)
	return true
}

// Reset clears the storage by dropping every stored key.
func (s *Storage) Reset() {
	nd := make(map[string]*item)
	s.mu.Lock()
	s.data = nd
	s.mu.Unlock()
}

func (s *Storage) gc(sleep time.Duration) {
	ticker := time.NewTicker(sleep)
	defer ticker.Stop()
	var expired []string

	for range ticker.C {
		ts := utils.Timestamp()
		expired = expired[:0]
		s.mu.RLock()
		for key, v := range s.data {
			if v.e != 0 && v.e <= ts {
				expired = append(expired, key)
			}
		}
		s.mu.RUnlock()

		if len(expired) == 0 {
			// avoid locking if nothing to delete
			continue
		}

		s.mu.Lock()
		// Double-checked locking.
		// We might have replaced the item in the meantime.
		for i := range expired {
			if v, ok := s.data[expired[i]]; ok && v.e != 0 && v.e <= ts {
				delete(s.data, expired[i])
			}
		}
		s.mu.Unlock()
	}
}

// absoluteExpiry turns a positive TTL into the whole-second timestamp an entry
// expires at, saturating instead of wrapping: a near-maximum TTL added to the
// current timestamp would otherwise land in the past and expire at once.
func absoluteExpiry(ttl time.Duration) uint32 {
	now := utils.Timestamp()
	secs := ceilSeconds(ttl)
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
