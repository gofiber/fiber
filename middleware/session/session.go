package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	internalcookie "github.com/gofiber/fiber/v3/internal/cookie"
	"github.com/gofiber/fiber/v3/internal/freshness"
	"github.com/gofiber/fiber/v3/internal/personalheader"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// Session represents a user session.
// Session serializes access to its internal state with mutexes, but it is
// request-scoped and must not be used after the request lifecycle ends.
type Session struct {
	ctx fiber.Ctx // fiber context of the request; read it with requestCtx, which answers nil once it is not the session's to use
	// rctx is the request itself, nil for a session that has none or whose request is
	// over. The session writes its cookies there, and only while the handlers of the
	// request run, which is as long as ctx serves that request: the fiber.Ctx goes back
	// to the pool when they return, and serves another request then. Set and cleared
	// under reqMu, with rconn and rnum.
	rctx        *fasthttp.RequestCtx
	config      *Store                  // store configuration
	data        *data                   // key value data
	rawData     []byte                  // snapshot from the last decode, reused by Save while the data is unchanged
	id          string                  // session id
	sent        string                  // the ID the last save wrote to the response
	key         storageKey              // storage key of id, built on first use
	unreadable  storageKey              // key of the record the request named and the store cannot read: Destroy and Reset delete it too
	extractor   extractors.Result       // provenance of the extractor that supplied the session ID
	sink        [1]extractors.Extractor // backs the one-element result of getExtractorInfo
	idleTimeout time.Duration           // idleTimeout of this session
	loadGen     uint64                  // idLock generation when the data was read from storage
	rconn       uint64                  // connection of the request rctx served when it was set, and
	rnum        uint64                  // its number on that connection: rctx serves the requests that follow as well
	mu          sync.RWMutex            // Mutex to protect non-data fields
	reqMu       sync.Mutex              // held while the session touches its request, and by what ends the request for it (leaveCtx); taken after mu
	isFresh     bool                    // if new session
	loaded      bool                    // the data was read from storage under the current id
	dropped     bool                    // another request ended or rotated it: never stored or sent again
	destroyed   bool                    // Destroy deleted it: a save starts it over under a new ID
	left        bool                    // leaveCtx was called: it neither hands out ctx nor caches its ID on the request any more; under reqMu
}

// CtxCopyOmits leaves a session stored as a Local out of a copy of the request (see fiber.CopyCtx): it goes back to
// the pool as the request ends, and then holds the data of another client.
func (*Session) CtxCopyOmits() bool { return true }

type absExpirationKeyType int

const (
	// absExpirationKey is the key the absolute deadline of a session is kept under, with its values.
	absExpirationKey absExpirationKeyType = iota
)

var sessionPool = sync.Pool{
	New: func() any {
		return &Session{}
	},
}

// acquireSession returns a new Session from the pool.
//
// Returns:
//   - *Session: The session object.
//
// Usage:
//
//	s := acquireSession()
func acquireSession() *Session {
	s := sessionPool.Get().(*Session) //nolint:forcetypeassert,errcheck // We store nothing else in the pool
	if s.data == nil {
		s.data = acquireData()
	}
	s.isFresh = true
	return s
}

// Release releases the session back to the pool.
//
// This function should be called after the session is no longer needed.
// This function is used to reduce the number of allocations and
// to improve the performance of the session store.
//
// The session should not be used after calling this function.
//
// Important: The Release function should only be used when accessing the session directly,
// for example, when you have called func (s *Session) Get(ctx) to get the session.
// It should not be used when using the session with a *Middleware handler in the request
// call stack, as the middleware will still need to access the session.
//
// Usage:
//
//	sess := session.Get(ctx)
//	defer sess.Release()
func (s *Session) Release() {
	if s == nil {
		return
	}
	releaseSession(s)
}

func releaseSession(s *Session) {
	s.mu.Lock()
	s.id = ""
	s.sent = ""
	s.key = ""
	s.unreadable = ""
	s.idleTimeout = 0
	s.ctx = nil
	s.reqMu.Lock()
	s.rctx, s.left = nil, false
	s.reqMu.Unlock()
	s.config = nil
	s.extractor = extractors.Result{}
	s.rawData = nil
	s.loaded = false
	s.dropped = false
	s.destroyed = false
	if s.data != nil {
		s.data.reset(gobStream)
	}
	s.mu.Unlock()
	sessionPool.Put(s)
}

// Fresh returns whether the session is new
//
// Returns:
//   - bool: True if the session is fresh; otherwise, false.
//
// Usage:
//
//	isFresh := s.Fresh()
func (s *Session) Fresh() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isFresh
}

// ID returns the session ID
//
// Returns:
//   - string: The session ID.
//
// Usage:
//
//	id := s.ID()
func (s *Session) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.id
}

// identity returns the ID of the session, the provenance of the ID the request named
// when it was loaded, and the record it took the place of.
func (s *Session) identity() sessionIdentity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.identityLocked()
}

// identityLocked is identity for a caller that holds the lock of the session, or holds
// the only reference to it.
func (s *Session) identityLocked() sessionIdentity {
	return sessionIdentity{id: s.id, res: s.extractor, unreadable: s.unreadable}
}

// Set updates or creates a new key-value pair in the session.
//
// Parameters:
//   - key: The key to set.
//   - val: The value to set.
//
// Usage:
//
//	s.Set("key", "value")
func (s *Session) Set(key, val any) {
	if s.data == nil {
		return
	}
	s.data.Set(key, val)
}

// Delete removes the key-value pair from the session.
//
// Parameters:
//   - key: The key to delete.
//
// Usage:
//
//	s.Delete("key")
func (s *Session) Delete(key any) {
	if s.data == nil {
		return
	}
	s.data.Delete(key)
}

// Destroy deletes the session from storage and expires the session cookie.
//
// Returns:
//   - error: An error if the destruction fails.
//
// Usage:
//
//	err := s.Destroy()
func (s *Session) Destroy() error {
	return s.DestroyWithContext(s.resolveContext())
}

// DestroyWithContext deletes the session from storage and expires the session cookie,
// using the provided context for cancellation and timeout control.
//
// Parameters:
//   - ctx: The context to use for the storage operation.
//
// Returns:
//   - error: An error if the destruction fails.
//
// Usage:
//
//	err := s.DestroyWithContext(ctx)
func (s *Session) DestroyWithContext(ctx context.Context) error {
	ctx = backgroundIfNil(ctx)

	if s.data == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The record the session took the place of goes first: a storage that fails there
	// fails the call before the session's own record is touched. A destroy that fails
	// sends no cookie, and the middleware saves no destroyed session: mark the response.
	if err := s.deleteUnreadable(ctx); err != nil {
		s.markPersonal()
		return err
	}
	// Use external Storage if exist
	if err := s.config.deleteKey(ctx, s.storageKey()); err != nil {
		s.markPersonal()
		return err
	}

	// Reset local data only after the storage delete succeeded, so a
	// canceled/failed delete leaves the session data intact.
	s.resetData()
	s.armAbsExpiration()
	s.loaded = false
	s.destroyed = true

	// Expire session
	s.delSession()
	return nil
}

// Regenerate generates a new session id and deletes the old one from storage.
//
// Returns:
//   - error: An error if the regeneration fails.
//
// Usage:
//
//	err := s.Regenerate()
func (s *Session) Regenerate() error {
	return s.RegenerateWithContext(s.resolveContext())
}

// RegenerateWithContext generates a new session id and deletes the old one from storage,
// using the provided context for cancellation and timeout control.
//
// Like Save, it tells the request of the session about the new ID, so a store that is
// asked again finds the session under it: call it from the goroutine that serves the request.
//
// Parameters:
//   - ctx: The context to use for the storage operation.
//
// Returns:
//   - error: An error if the regeneration fails.
//
// Usage:
//
//	err := s.RegenerateWithContext(ctx)
func (s *Session) RegenerateWithContext(ctx context.Context) error {
	ctx = backgroundIfNil(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()

	// Delete old id from storage
	var (
		stored    []byte
		overtaken []byte // stored, when whether the session yields to it is left to the save
		ended     bool
		err       error
	)
	loaded := s.loaded
	if loaded {
		// Held until the rotated session is stored, so a store.Reset comes before both or after both.
		l := s.storageKey().lock()
		l.mu.Lock()
		defer l.mu.Unlock()
		stored, ended, err = s.config.deleteLoadedKey(ctx, s.storageKey(), s.loadGen)
	} else {
		err = s.config.deleteKey(ctx, s.storageKey())
	}
	if err != nil {
		return err
	}
	// Another request ended or rotated it: still rotate, as another instance may write
	// the old ID back, but store and send nothing.
	if ended {
		s.dropped = true
	}
	// Another request changed it since the load and this one changed nothing, in place
	// included: the rotated session carries that change, not the snapshot this request loaded.
	if stored != nil {
		if s.overtakenBy(stored) {
			// Rotated even when the decode fails: the old key is already gone, so the save
			// stores this request's snapshot, which a failed decode leaves as it was, under
			// the new ID rather than nothing.
			var yielded bool
			if yielded, err = s.yieldTo(stored); !yielded {
				overtaken = stored
			}
		} else {
			s.takeKept(stored)
		}
	}

	// Generate a new session, and set session.isFresh to true
	s.refresh()

	switch {
	case s.dropped:
	case overtaken != nil:
		if err = s.storeOvertaken(ctx, overtaken); err != nil {
			s.dropped = true // a save would undo the change of the other request
		}
	case loaded:
		_ = s.storeRotated(ctx) //nolint:errcheck // the rotation stands; the save stores the session again
	}
	return err
}

// yieldTo takes over raw, which another request changed, and reports whether it did. It does not if a value that the
// handler has read is another one there, as what the handler sets next may rest on it, but then drops what the other
// request deleted. The caller holds s.mu.
func (s *Session) yieldTo(raw []byte) (bool, error) {
	own, snapshot := s.data.hold(), s.rawData
	if err := s.decodeSessionData(raw); err != nil || s.data.sameReads(own.values) {
		return true, err
	}
	dropped := s.data.dropMissing(own.values)
	s.data.putBack(own)
	s.rawData = snapshot
	if !dropped {
		return false, nil
	}
	// Or the save takes the dropped keys for an edit of this request.
	s.data.RLock()
	defer s.data.RUnlock()
	if encoded, err := s.data.encode(); err == nil { // the save reports the error
		s.rawData = encoded
	}
	return false, nil
}

// storeOvertaken stores raw, which another request changed, under the new ID and keeps the snapshot of this one: the save
// finds raw there, and yields to it unless the session was changed by then. The caller holds s.mu.
func (s *Session) storeOvertaken(ctx context.Context, raw []byte) error {
	if s.idleTimeout <= 0 {
		s.idleTimeout = s.config.IdleTimeout
	}
	snapshot := s.rawData
	if err := s.store(ctx, s.storageKey(), raw, s.lifetime()); err != nil {
		return err
	}
	s.rawData = snapshot
	s.loadGen-- // so that the save looks
	return nil
}

// storeRotated stores the session Regenerate rotated under its new ID and marks it loaded there, so its save
// sees a store.Delete or store.Reset that ended it since. The caller holds s.mu.
func (s *Session) storeRotated(ctx context.Context) error {
	data, _, err := s.encode()
	if err != nil {
		return err
	}
	if s.idleTimeout <= 0 {
		s.idleTimeout = s.config.IdleTimeout
	}
	return s.store(ctx, s.storageKey(), data, s.lifetime())
}

// store writes data under key and marks the session loaded there, so its next save sees a store.Delete or
// store.Reset that ended it since. The caller holds s.mu.
func (s *Session) store(ctx context.Context, key storageKey, data []byte, ttl time.Duration) error {
	// Read before the write, as a load does: a change in the shard in between costs the next save a read, no more.
	gen := key.lock().gen.Load()
	if err := s.config.Storage.SetWithContext(ctx, string(key), data, ttl); err != nil {
		return err
	}
	s.rawData, s.loaded, s.loadGen = data, true, gen
	return nil
}

// Reset generates a new session id, deletes the old one from storage, and resets the associated data.
//
// Returns:
//   - error: An error if the reset fails.
//
// Usage:
//
//	err := s.Reset()
func (s *Session) Reset() error {
	return s.ResetWithContext(s.resolveContext())
}

// ResetWithContext generates a new session id, deletes the old one from storage, and resets the associated data,
// using the provided context for cancellation and timeout control.
//
// Like Save, it tells the request of the session about the new ID, so a store that is
// asked again finds the session under it: call it from the goroutine that serves the request.
//
// Parameters:
//   - ctx: The context to use for the storage operation.
//
// Returns:
//   - error: An error if the reset fails.
//
// Usage:
//
//	err := s.ResetWithContext(ctx)
func (s *Session) ResetWithContext(ctx context.Context) error {
	ctx = backgroundIfNil(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()

	// The record the session took the place of goes first: a storage that fails there
	// fails the call before the session's own record is touched.
	if err := s.deleteUnreadable(ctx); err != nil {
		return err
	}
	// Delete old id from storage
	if err := s.config.deleteKey(ctx, s.storageKey()); err != nil {
		return err
	}

	// Reset local state only after the storage delete succeeded, so a
	// canceled/failed delete leaves the session data intact.
	if s.data != nil {
		s.resetData()
		s.armAbsExpiration()
	}
	s.idleTimeout = 0

	// Expire session
	s.delSession()

	// Generate a new session, and set session.isFresh to true
	s.refresh()

	return nil
}

// deleteUnreadable deletes the record the request named and the store cannot read, if
// there is one. The session took its place, so ending the session ends that one too: a
// logout holds on whichever instance it lands, and not only on one that reads the record.
// A request that does not end its session leaves the record alone, for the instance that
// reads it. The caller holds s.mu.
func (s *Session) deleteUnreadable(ctx context.Context) error {
	if s.unreadable == "" {
		return nil
	}
	if err := s.config.deleteKey(ctx, s.unreadable); err != nil {
		return err
	}
	s.unreadable = ""
	return nil
}

// disclaim forgets the record the session took the place of when it is the one under
// key: another store of the request has loaded it as its session, so it is not a record
// that only another instance reads, and not this session's to end.
func (s *Session) disclaim(key storageKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadable == key {
		s.unreadable = ""
	}
}

// resetData empties the data. A session of a store with a codec starts over as a
// session of the store, which one that was stored as gob did not belong to.
func (s *Session) resetData() {
	s.data.reset(s.config.sessionFormat())
	s.rawData = nil
}

// armAbsExpiration sets the absolute deadline again after resetData wiped it: the session starts over.
func (s *Session) armAbsExpiration() {
	if s.config != nil && s.config.AbsoluteTimeout > 0 {
		s.setAbsExpiration(time.Now().Add(s.config.AbsoluteTimeout))
	}
}

// refresh generates a new session, and sets session.isFresh to be true.
func (s *Session) refresh() {
	old := s.id
	s.id = s.config.KeyGenerator()
	s.key = ""
	s.isFresh = true
	s.loaded = false
	s.destroyed = false
	s.recache(old)
}

// valuesMu serializes what this package writes to the values of a request. Some of those
// writes come from a goroutine that need not be the one serving it: the new ID that
// Regenerate and Reset cache there, the entry that ends the request for the session of
// an unwound middleware, and the marks a cache reads (the header a session ID travels
// in, and a response that holds the session). The writes of the goroutine serving the
// request take it too, or they would race those: the session ID and the middleware that
// the session middleware stores, clears and restores, the context it shadows, and what
// Store.Get keeps there, the ID it issued and the entry that ends the request for its
// sessions. fasthttp appends to those values without a lock, so of two writes at once one
// is lost: a session whose entry is lost is never told that its request ended, a lost mark
// lets the cache store the response, and a lost session ID or middleware breaks the lookup
// of the session. Two sessions of a request have a lock each for their own writes (reqMu),
// which is why this one is shared; nothing but those writes, and the reads that go with
// them, is done under it, so it is taken under the lock of a session, a middleware or a
// storage shard, never around one. What Fiber and the application read or write in the
// same values is not covered.
var valuesMu sync.Mutex

// recache tells the request of the session that its ID is no longer old: a store that is
// asked again in this request finds the session under its new ID, not under the one that
// was just deleted. Like a Save, this uses the request of the session, so Regenerate and
// Reset belong to the goroutine that serves it. Once the fiber.Ctx is no longer the
// session's to use, no store asks the request for the session again. The caller holds
// s.mu.
func (s *Session) recache(old string) {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if s.left || !s.handlersRun() {
		return
	}
	ident := s.identityLocked()
	valuesMu.Lock()
	defer valuesMu.Unlock()
	recacheID(s.rctx, s.config, old, &ident)
}

// storageKey returns the key the session is stored under; the caller holds s.mu.
func (s *Session) storageKey() storageKey {
	if s.key == "" {
		s.key = s.config.storageKey(s.id)
	}
	return s.key
}

// Save saves the session data and updates the cookie
//
// Note: If the session is being used in the handler, calling Save will have
// no effect and the session will automatically be saved when the handler returns.
//
// Returns:
//   - error: An error if the save operation fails.
//
// Usage:
//
//	err := s.Save()
func (s *Session) Save() error {
	c := s.requestCtx()
	return s.saveUnlessManaged(c, c)
}

// SaveWithContext saves the session data and updates the cookie,
// using the provided context for cancellation and timeout control.
//
// Note: If the session is being used in the handler, calling SaveWithContext will have
// no effect and the session will automatically be saved when the handler returns.
// To tell, it takes the read lock of the session middleware, which is held while
// that middleware destroys, resets or regenerates its session, and the lock of the
// session, to read its context, which is held while it saves: do not call it from
// a Storage then.
//
// Parameters:
//   - ctx: The context to use for the storage operation.
//
// Returns:
//   - error: An error if the save operation fails.
//
// Usage:
//
//	err := s.SaveWithContext(ctx)
func (s *Session) SaveWithContext(ctx context.Context) error {
	return s.saveUnlessManaged(ctx, s.requestCtx())
}

// saveUnlessManaged saves the session through ctx, a background context when it is nil,
// unless a session middleware manages it and will save it when its handler returns. c is
// the request the session belongs to, nil if it has none, and is read once by the callers.
func (s *Session) saveUnlessManaged(ctx context.Context, c fiber.Ctx) error {
	if c != nil {
		// If the session is being used in the handler, it should not be saved. With
		// several session middleware registered, the one managing s may be an outer one.
		if current := currentMiddleware(c); current != nil &&
			current.find(func(m *Middleware) bool { return m.Session == s }) != nil {
			// Session is in use, so we do nothing and return
			return nil
		}
	}

	return s.saveSessionWithContext(backgroundIfNil(ctx))
}

// saveSessionWithContext encodes session data and saves it to storage using the provided context.
func (s *Session) saveSessionWithContext(ctx context.Context) error {
	if s.data == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dropped {
		s.withdraw()
		return nil
	}
	// Under the destroyed ID it would be read as a change by a request that loaded the session before.
	if s.destroyed {
		s.refresh()
	}

	// Set idleTimeout if not already set
	if s.idleTimeout <= 0 {
		s.idleTimeout = s.config.IdleTimeout
	}

	// Neither the record nor the cookie may outlive the absolute deadline.
	ttl := s.lifetime()

	data, changed, err := s.encode()
	if err != nil {
		s.markPersonal()
		return err
	}

	key := s.storageKey()
	if s.loaded {
		l := key.lock()
		if changed {
			// Held alone, so no write-back of an older snapshot lands after this change.
			l.mu.Lock()
			defer l.mu.Unlock()
		} else {
			l.mu.RLock()
			defer l.mu.RUnlock()
		}
		raw, moved, err := s.config.storedSince(ctx, key, s.loadGen)
		if err != nil {
			s.markPersonal()
			return err
		}
		if moved {
			if raw == nil {
				s.withdraw()
				return nil // ended by another request: neither store it nor send its cookie again
			}
			if s.overtakenBy(raw) {
				s.setSession(ttl)
				return nil // changed by another request: a snapshot this one did not change must not undo that
			}
			if s.takeKept(raw) {
				if data, _, err = s.encode(); err != nil {
					s.markPersonal()
					return err
				}
			}
		}
		if changed {
			defer l.gen.Add(1) // before the unlock: the shard changed, which a save that stored nothing leaves as it was
		}
	}

	// Update client cookie
	s.setSession(ttl)
	return s.store(ctx, key, data, ttl)
}

// encode returns what a save stores and whether it differs from the snapshot of the load. The caller holds s.mu.
//
//nolint:gocritic // returning explicit values keeps the signature concise while avoiding unnecessary named results
func (s *Session) encode() ([]byte, bool, error) {
	// Unchanged since the decode: write the snapshot back so the idle timeout still
	// slides. Lock-free is enough; the flags are set before what they report.
	data := s.rawData
	// Set, Delete or Reset changed the session. A read of a value the caller may change
	// in place only makes the snapshot stale: the data is encoded again, and whether it
	// changed is asked only once another request's change is there to yield to.
	if data != nil && !s.data.mutated.Load() && !s.data.dirty.Load() {
		return data, false, nil
	}
	s.data.RLock()
	encoded, err := s.data.encode()
	if err != nil && s.data.heldAsGob() {
		err = s.config.gobUnderCodec(err)
	}
	s.data.RUnlock()
	if err != nil {
		return nil, true, fmt.Errorf("failed to encode data: %w", err)
	}
	return encoded, true, nil
}

// overtakenBy reports whether raw, what the storage holds now, is a change another request
// stored since the load that this one must not undo: one that neither called Set, Delete or
// Reset nor changed a value Get returned in place. Such an edit counts as the request's own
// change, as a Set does; it is told from a read by decoding the snapshot again, which only the
// rare save that a concurrent change reaches pays for.
func (s *Session) overtakenBy(raw []byte) bool {
	if s.data.mutated.Load() || bytes.Equal(raw, s.rawData) {
		return false
	}
	return !s.data.dirty.Load() || !s.data.editedSince(s.rawData)
}

// Keys retrieves all keys in the current session.
//
// Returns:
//   - []any: A slice of all keys in the session. The internal key that holds
//     the absolute expiration is left out.
//
// Note: a key that can alias the session has the same effect as in Get.
//
// Usage:
//
//	keys := s.Keys()
func (s *Session) Keys() []any {
	if s.data == nil {
		return []any{}
	}
	return s.data.Keys()
}

// SetIdleTimeout used when saving the session on the next call to `Save()`.
//
// Parameters:
//   - idleTimeout: The duration for the idle timeout.
//
// Usage:
//
//	s.SetIdleTimeout(time.Hour)
func (s *Session) SetIdleTimeout(idleTimeout time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idleTimeout = idleTimeout
}

// getExtractorInfo returns the cookie and header extractors the session ID is
// written to. The slice is only good until the next call, and must not be
// modified: it is the store's own, or backed by the session.
func (s *Session) getExtractorInfo() []extractors.Extractor {
	if s.config == nil {
		return []extractors.Extractor{{Source: extractors.SourceCookie, Key: "session_id"}} // Safe default
	}

	// Prefer the extractor that actually supplied the incoming session ID.
	//
	// Gated on Value, not Key: Key is the sink's name, and a keyless extractor
	// — a hand-rolled child, or FromCustom("") — would otherwise skip this
	// guard entirely and let a read-only ID reach the sinks below.
	if s.extractor.Value != "" {
		// Only observed provenance names a sink. A chain whose own Extract
		// answered without a child winning reports its first child's declared
		// metadata, which says nothing about where the value came from.
		// Key must name a sink for it to be writable at all.
		if s.extractor.Resolved && s.extractor.Key != "" && writesBack(s.extractor.Source) {
			// The ID came from a writable sink; write it back to the same place. Any
			// other source is read-only: fall through to the refusal below.
			s.sink[0] = extractors.Extractor{Key: s.extractor.Key, Source: s.extractor.Source}
			return s.sink[:]
		}
		// Read-only, or an origin we cannot attribute. For an existing session
		// either would be an attacker-controlled ID, so it must not be promoted
		// into cookies/headers (session fixation). A fresh session's ID is
		// server-generated, so it may still fall through to the sinks below.
		if !s.isFresh {
			return nil
		}
	}

	return s.config.places().sinks
}

// setSession writes the session ID to the response, with a lifetime of ttl.
func (s *Session) setSession(ttl time.Duration) {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	_, resp := s.requestResponse()
	if resp == nil {
		return
	}
	s.sent = s.id

	// Get all relevant extractors
	relevantExtractors := s.getExtractorInfo()

	// Set session ID for each extractor type
	for _, ext := range relevantExtractors {
		switch ext.Source {
		case extractors.SourceHeader:
			resp.Header.SetBytesV(ext.Key, utils.UnsafeBytes(s.id))
			// The header holds this client's session, so a middleware that keeps the
			// response for other clients must leave it out, as it does Set-Cookie.
			// Under valuesMu, as the mark of markPersonal: a session may run on a goroutine of its own.
			valuesMu.Lock()
			personalheader.Mark(s.rctx, s.config.places().headers)
			isCached := personalheader.IsCached(s.rctx)
			valuesMu.Unlock()
			if !isCached { // a cache outside of the app knows nothing of the mark
				freshness.Private(&resp.Header)
			}
		case extractors.SourceCookie:
			fcookie := fasthttp.AcquireCookie()

			fcookie.SetKey(ext.Key)
			fcookie.SetValue(s.id)
			fcookie.SetPath(s.config.CookiePath)
			fcookie.SetDomain(s.config.CookieDomain)
			// Cookies are also session cookies if they do not specify the Expires or Max-Age attribute.
			// refer: https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Set-Cookie
			if !s.config.CookieSessionOnly {
				fcookie.SetMaxAge(int(ttl.Seconds()))
				fcookie.SetExpire(time.Now().Add(ttl))
			}

			s.setCookieAttributes(fcookie)
			internalcookie.DropPartitionedExpiry(&resp.Header, ext.Key)
			resp.Header.SetCookie(fcookie)
			fasthttp.ReleaseCookie(fcookie)
		default:
			// For non-cookie/header sources, do nothing (read-only)
		}
	}
}

// markPersonal tells a cache in front that the response is this client's although the save sends no cookie: the
// handler may have shown the session. The caller holds s.mu.
func (s *Session) markPersonal() {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if _, resp := s.requestResponse(); resp != nil {
		valuesMu.Lock()
		defer valuesMu.Unlock()
		personalheader.MarkResponse(s.rctx)
	}
}

// withdraw takes the ID an earlier save sent off the response of a session another request ended, so it neither
// revives nor overwrites a newer one in the client; a value written since is left. The caller holds s.mu.
func (s *Session) withdraw() {
	s.markPersonal()
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	_, resp := s.requestResponse()
	if resp == nil || s.sent == "" {
		return
	}
	for _, ext := range s.getExtractorInfo() {
		switch ext.Source {
		case extractors.SourceHeader:
			if string(resp.Header.Peek(ext.Key)) == s.sent {
				resp.Header.Del(ext.Key)
			}
		case extractors.SourceCookie:
			fcookie := fasthttp.AcquireCookie()
			fcookie.SetKey(ext.Key)
			if resp.Header.Cookie(fcookie) && string(fcookie.Value()) == s.sent {
				resp.Header.DelCookie(ext.Key)
			}
			fasthttp.ReleaseCookie(fcookie)
		default:
			// Other sources are read-only
		}
	}
}

func (s *Session) delSession() {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	req, resp := s.requestResponse()
	if resp == nil {
		return
	}

	// Get all relevant extractors
	relevantExtractors := s.getExtractorInfo()

	// Delete session ID for each extractor type
	for _, ext := range relevantExtractors {
		switch ext.Source {
		case extractors.SourceHeader:
			req.Header.Del(ext.Key)
			resp.Header.Del(ext.Key)
		case extractors.SourceCookie:
			req.Header.DelCookie(ext.Key)
			resp.Header.DelCookie(ext.Key)

			fcookie := fasthttp.AcquireCookie()

			fcookie.SetKey(ext.Key)
			fcookie.SetPath(s.config.CookiePath)
			fcookie.SetDomain(s.config.CookieDomain)
			fcookie.SetMaxAge(-1)
			fcookie.SetExpire(time.Now().Add(-1 * time.Minute))

			s.setCookieAttributes(fcookie)
			resp.Header.SetCookie(fcookie)
			fasthttp.ReleaseCookie(fcookie)
		default:
			// For non-cookie/header sources, do nothing (read-only)
		}
	}
}

// setCookieAttributes sets the cookie attributes based on the session config.
func (s *Session) setCookieAttributes(fcookie *fasthttp.Cookie) {
	sameSite, _ := internalcookie.ParseSameSite(s.config.CookieSameSite)
	fcookie.SetSameSite(sameSite.FastHTTPMode)
	// The Secure attribute is required for SameSite=None; every other mode
	// preserves the configured value.
	fcookie.SetSecure(s.config.CookieSecure || sameSite.RequiresSecure)

	fcookie.SetHTTPOnly(s.config.CookieHTTPOnly)
}

// decodeSessionData replaces the data of the session with the stored session rawData and
// keeps the snapshot it was decoded from, which a save writes back while the data is
// unchanged. It takes the lock of the data. The data is left as it was when the decode
// fails.
//
// Parameters:
//   - rawData: The raw byte data to decode.
//
// Returns:
//   - error: An error if the decoding fails.
//
// Usage:
//
//	err := s.decodeSessionData(rawData)
func (s *Session) decodeSessionData(rawData []byte) error {
	s.data.Lock()
	defer s.data.Unlock()
	snapshot, err := s.data.decode(rawData)
	// Asked only of a decode that failed: errors.Is is a call, and every load decodes.
	if err != nil && errors.Is(err, errRecordNeedsCodec) {
		// The data is held as gob, and rawData is a record: only a Regenerate meets one,
		// since a load reads a record into a session of the store. Whether the store can
		// read it is for its codec to say.
		snapshot, err = s.data.decodeRecord(rawData, s.config.recordCodec())
	}
	if err != nil {
		if !isRecord(rawData) {
			err = s.config.gobUnderCodec(err)
		}
		return err
	}
	s.rawData = snapshot
	return nil
}

// isEmptyFresh reports whether the session is new and holds nothing a handler
// stored in it. The absolute-timeout bookkeeping, which every new session of a
// store with an AbsoluteTimeout carries, does not count. A stored session that
// Regenerate gave a new ID is not new, although it is fresh: its record was
// deleted under the old ID, and skipping the save would end it. It still holds
// the snapshot it was loaded from, which a session that was never stored, or
// was reset, does not.
//
// Returns:
//   - bool: True if the session was never stored and has no data of its own; otherwise, false.
func (s *Session) isEmptyFresh() bool {
	s.mu.RLock()
	fresh := s.isFresh && s.rawData == nil
	s.mu.RUnlock()
	return fresh && s.data != nil && s.data.isEmpty()
}

// bind makes the session one of store: its configuration, and the format its data
// holds. It is for a session that was just acquired, which nothing else refers to
// yet, so the data needs no lock.
func (s *Session) bind(store *Store) {
	s.config = store
	s.data.format = store.sessionFormat()
}

// absExpiration returns the session absolute expiration time or a zero time if not set.
//
// Returns:
//   - time.Time: The session absolute expiration time. Zero time if not set.
//
// Usage:
//
//	expiration := s.absExpiration()
func (s *Session) absExpiration() time.Time {
	if s.data == nil {
		return time.Time{}
	}
	absExpiration, ok := s.data.getRaw(absExpirationKey).(time.Time)
	if ok {
		return absExpiration
	}
	return time.Time{}
}

// isAbsExpired returns true if the session is expired.
//
// If the session has an absolute expiration time set, this function will return true if the
// current time is after the absolute expiration time.
//
// Returns:
//   - bool: True if the session is expired; otherwise, false.
func (s *Session) isAbsExpired() bool {
	absExpiration := s.absExpiration()
	return !absExpiration.IsZero() && time.Now().After(absExpiration)
}

// setAbsExpiration sets the absolute session expiration time.
//
// Parameters:
//   - expiration: The session expiration time.
//
// Usage:
//
//	s.setAbsExpiration(time.Now().Add(time.Hour))
func (s *Session) setAbsExpiration(absExpiration time.Time) {
	if s.data == nil {
		return
	}
	s.data.setRaw(absExpirationKey, absExpiration)
}

// backgroundIfNil returns ctx unchanged when it is non-nil, and
// context.Background() otherwise. It normalizes a caller-supplied context for
// the *WithContext methods so a nil context never reaches storage.
func backgroundIfNil(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// resolveContext returns the session's stored fiber context if available,
// otherwise returns context.Background().
// fiber.Ctx implements context.Context directly, so no allocation is needed.
// This is used as the default context for the non-WithContext variants of
// Destroy, Regenerate and Reset. Save reads the context itself, since it needs
// the request as well to tell whether a middleware manages the session.
func (s *Session) resolveContext() context.Context {
	if c := s.requestCtx(); c != nil {
		return c
	}
	return context.Background()
}

// Get returns the value associated with the given key.
//
// Parameters:
//   - key: The key to retrieve.
//
// Returns:
//   - any: The value associated with the key.
//
// Note: returning a value that can alias the session (map, slice, array,
// pointer, struct) makes every later Save re-encode, since the caller may
// mutate it in place without calling Set. Such an edit counts as the request's
// own change, as a Set does, so its save stands over a change another request
// stored meanwhile; a read alone yields to it.
//
// Usage:
//
//	value := s.Get("key")
func (s *Session) Get(key any) any {
	if s.data == nil {
		return nil
	}
	value := s.data.Get(key)
	s.data.noteRead(key)
	return value
}

// fetch returns what is stored under key, as it is held, and whether there is a value.
// See data.fetch.
func (s *Session) fetch(key any) (any, bool) {
	if s.data == nil {
		return nil, false
	}
	value, ok := s.data.fetch(key)
	s.data.noteRead(key)
	return value, ok
}

// GetAs returns the value stored under key as a V, and whether it is one: ok is
// false when the key is absent or holds a value of another type, and the zero
// value is returned with it. It spares the type assertion, and with it the
// panic of an unchecked one.
//
// src is a *Session or a *Middleware. A nil one finds nothing, so the result of
// FromContext can be passed as it is.
//
// Without a Codec the value is the one that was stored, and like Get, GetAs gives
// up the saved snapshot when it could share memory with the session (a map,
// slice, array, pointer or struct). With a Codec the value is decoded into a new
// V, ok is false when that fails, and nothing is shared: V is what the stored
// value decodes into, not a check that this is what it was stored as.
//
// Parameters:
//   - src: The session or middleware to read from.
//   - key: The key to retrieve.
//
// Returns:
//   - V: The value, or the zero value of V.
//   - bool: True if the key holds a V; otherwise, false.
//
// Usage:
//
//	name, ok := session.GetAs[string](session.FromContext(c), "name")
func GetAs[V any, S *Session | *Middleware](src S, key any) (V, bool) {
	var held any
	switch typed := any(src).(type) {
	case *Middleware:
		if typed != nil {
			held, _ = typed.fetch(key)
		}
	case *Session:
		if typed != nil {
			held, _ = typed.fetch(key)
		}
	}

	if e, ok := held.(*encodedValue); ok {
		return decodeAs[V](e)
	}
	value, ok := held.(V)
	return value, ok
}

// GetInto stores the value under key into target, a non-nil pointer, and reports
// why it could not: ErrKeyNotFound when there is no such key, in which case target
// is left as it is.
//
// With a Codec, only that value is decoded, and nothing is shared with the
// session: the other values are not touched. A target that holds its zero value,
// as a fresh variable does, is decoded into directly, so nothing is copied. One
// that holds something is replaced by a new value, so that nothing of the old value
// is merged into the result. Either way a failure leaves target as it was.
// Without a Codec, the stored value is assigned to target, which has to be able to
// hold it, and like Get, GetInto gives up the saved snapshot when the value could
// share memory with the session.
//
// Parameters:
//   - key: The key to retrieve.
//   - target: A pointer to the variable to fill.
//
// Returns:
//   - error: ErrKeyNotFound, or why the value could not be decoded or assigned.
//
// Usage:
//
//	var user User
//	err := s.GetInto("user", &user)
func (s *Session) GetInto(key, target any) error {
	return getInto(s.fetch, key, target)
}

// keyNotFound is the error of GetInto for a key that the session holds no value under.
func keyNotFound(key any) error {
	return keyNotFoundError{key: key}
}

// keyNotFoundError formats its message when it is asked for it: a missing key is an ordinary
// answer, which callers test for with errors.Is and seldom print. The key is quoted, so that
// one that came from a client cannot forge a line of a log.
type keyNotFoundError struct{ key any }

func (e keyNotFoundError) Error() string { return fmt.Sprintf("%v: %#v", ErrKeyNotFound, e.key) }
func (keyNotFoundError) Unwrap() error   { return ErrKeyNotFound }

// minLifetime is the shortest lifetime the absolute deadline cuts a save down
// to. Storages count whole seconds, and a shorter one could round down to zero,
// which many of them read as "never expires".
const minLifetime = time.Second

// lifetime returns how long a save keeps the record and the cookie: the idle
// timeout, cut down to the time left until the absolute deadline, but never
// below minLifetime. A save in the last second before the deadline, or after it,
// therefore keeps the record for minLifetime, not for less, and never leaves one
// that does not expire.
//
// Returns:
//   - time.Duration: The time to live for the storage and the cookie.
func (s *Session) lifetime() time.Duration {
	if s.config.AbsoluteTimeout <= 0 {
		return s.idleTimeout
	}
	return s.cappedLifetime()
}

// cappedLifetime is lifetime for a store with an absolute timeout.
func (s *Session) cappedLifetime() time.Duration {
	ttl := s.idleTimeout
	deadline := s.absExpiration()
	if deadline.IsZero() {
		return ttl
	}
	return min(ttl, max(time.Until(deadline), minLifetime))
}

// IdleTimeout returns the idle timeout of the session: the one set with
// SetIdleTimeout, or else the store's. A save applies it, cut down to the time
// left until the absolute deadline. A timeout set with SetIdleTimeout holds for
// every later save of this session in the request, unless the session is reset,
// but is not kept between requests, so the next request has to set it again.
//
// Returns:
//   - time.Duration: The idle timeout of this session.
//
// Usage:
//
//	timeout := s.IdleTimeout()
func (s *Session) IdleTimeout() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.idleTimeout > 0 || s.config == nil {
		return s.idleTimeout
	}
	return s.config.IdleTimeout
}

// AbsoluteExpiry returns the time at which the session ends however active it
// is, and whether it has such a time at all: a store without an AbsoluteTimeout
// hands out sessions that only the idle timeout ends.
//
// Returns:
//   - time.Time: The absolute expiration time, or the zero time.
//   - bool: True if the session has an absolute expiration time; otherwise, false.
//
// Usage:
//
//	if expiry, ok := s.AbsoluteExpiry(); ok {
//	    // warn the user when time.Until(expiry) is short
//	}
func (s *Session) AbsoluteExpiry() (time.Time, bool) {
	expiry := s.absExpiration()
	return expiry, !expiry.IsZero()
}

// requestCtx returns the context of the request the session belongs to, or nil if it
// has none, was told to leave it (leaveCtx), or the handlers have returned: the fiber.Ctx
// may serve another request by then, and is no longer asked which middleware manages the
// session, or given to the storage as the context of a call.
func (s *Session) requestCtx() fiber.Ctx {
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if s.left || !s.handlersRun() {
		return nil
	}
	return s.ctx
}

// requestResponse returns the request and the response the session writes its ID to, and
// nil when it has none, or the handlers of its request have returned (handlersRun): the
// response is being sent then, and the request is reused after that. The caller holds
// s.mu and s.reqMu.
func (s *Session) requestResponse() (*fasthttp.Request, *fasthttp.Response) {
	if !s.handlersRun() {
		return nil, nil
	}
	return &s.rctx.Request, &s.rctx.Response
}

// handlersRun reports whether the handlers of the session's request can still be running,
// which a session can only tell by its fiber.Ctx: that goes back to the pool when they
// return, and serves another request then. It still serves this one when it holds the same
// fasthttp context under the same connection and request number; the context alone does not
// say, since it serves the next request of the connection as well, and another connection
// after that. The caller holds s.mu and s.reqMu.
//
// The question keeps the session out of other requests. It does not make its own safe to
// share: while the handlers run they write to the response, and read the values of the
// request, without a lock the session could take, so a call from a goroutine of its own
// races with them whatever the answer is. Nothing orders the question after their return
// either, which gives the fiber.Ctx back without a lock: such a goroutine can be told
// that they still run just as they return, and then writes to the response while it is
// sent. That write does not reach another request: the end of the request waits for it
// (leaveCtx, endRequest) and comes before the response is reset. A fiber.Ctx that was
// abandoned is not given back when the handlers return, so for such a request the answer
// stays yes until the request ends.
//
// The end of the request is what stops the session for good (requestEnd, and
// Middleware.endUnwound), and this question only stands in for it should the session never
// be told. It has a gap then: the server numbers a request once it has read it, so what it
// answers to one it could not read, an oversized body or a broken header, is written on the
// context under the numbers of the request before, which is the session's own to this
// question.
func (s *Session) handlersRun() bool {
	if s.ctx == nil || s.rctx == nil {
		return false
	}
	rctx := s.ctx.RequestCtx()
	return rctx == s.rctx && rctx.ConnID() == s.rconn && rctx.ConnRequestNum() == s.rnum
}

// leaveCtx tells the session that the fiber.Ctx of its request is no longer its to use
// as it was: from now on it writes to rctx, the request itself as it is served now, and
// only while the handlers of that request still run (see handlersRun), or to nothing
// when rctx is nil. The session of an abandoned or unwound request is not recycled,
// since a handler that outlives the request may still be using it, but the fiber.Ctx is:
// it is reused for another request as soon as the handlers have returned, and whoever
// still holds the session must not write to that request's response. A session a panic
// unwound the middleware of still writes its cookies to its own request, for whatever
// recovers the panic.
//
// It takes reqMu and no other lock. reqMu is held while the session touches its request,
// to write the cookies and headers that carry its ID or to cache its ID there, and for
// nothing else, so this does not wait for a call that holds the session across the
// storage, as mu and the lock of the middleware are held: it waits for a write to the
// request that is under way, and when it returns none is, and none follows that goes to
// anything but rctx. Letting go of the request altogether is final: a rctx that comes
// after it is not taken up, so the order in which the two reach a session that is busy
// does not matter.
func (s *Session) leaveCtx(rctx *fasthttp.RequestCtx) {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	s.left = true
	if rctx == nil || s.rctx == nil {
		s.rctx = nil
		return
	}
	s.setRequest(rctx)
}

// endRequest is leaveCtx(nil) for a session of Store.Get, told by the end of the request of
// rctx (see requestEnd). The session may have been released since, and belong to another one.
func (s *Session) endRequest(rctx *fasthttp.RequestCtx) {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	if s.rctx == rctx {
		s.rctx = nil
	}
}

// setRequest makes the request that rctx serves now the one of the session. The caller
// holds s.reqMu.
func (s *Session) setRequest(rctx *fasthttp.RequestCtx) {
	s.rctx, s.rconn, s.rnum = rctx, rctx.ConnID(), rctx.ConnRequestNum()
}
