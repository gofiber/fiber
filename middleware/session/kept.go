package session

import (
	"bytes"
	"context"

	"github.com/gofiber/fiber/v3/internal/sessionvalue"
)

func init() {
	sessionvalue.SetUpdate(func(ctx context.Context, sess any, key sessionvalue.Key, change func(value any) (any, bool)) error {
		s, ok := sess.(*Session)
		if !ok {
			return ErrTypeAssertionFailed
		}
		return s.update(ctx, key, change)
	})
}

// update is sessionvalue.Update.
func (s *Session) update(ctx context.Context, key sessionvalue.Key, change func(value any) (any, bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	value, changed := change(s.data.getRaw(key))
	if !changed {
		return nil
	}
	if !s.loaded || s.dropped { // no other request uses it, and it is stored by its save, if at all
		s.data.keep(key, value)
		return nil
	}

	// Alone, from the read to the write, so that no other request of this process stores the session in between.
	name := s.storageKey()
	l := name.lock()
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := s.config.Storage.GetWithContext(ctx, string(name))
	if err != nil {
		return err
	}
	stored := acquireData()
	defer releaseData(stored)
	if raw != nil {
		if _, err = stored.decode(raw); err != nil {
			return err
		}
	}
	if value, changed = change(stored.getRaw(key)); !changed {
		value = stored.getRaw(key) // another request, or another instance, was first
	}
	var data []byte
	if changed && raw != nil { // else the session has ended
		if s.idleTimeout <= 0 {
			s.idleTimeout = s.config.IdleTimeout
		}
		stored.keep(key, value)
		if data, err = stored.encode(); err == nil {
			// Waited for when ctx ends, as a save is: the lock is let go after it, and a write that is cut short could still
			// reach the storage after another request has changed or ended the session.
			if ctx.Done() != nil {
				ctx = context.WithoutCancel(ctx)
			}
			err = s.config.Storage.SetWithContext(ctx, string(name), data, s.lifetime())
		}
	}
	// Also when nothing was stored: the save must not write what this request has loaded over what it has found here.
	l.gen.Add(1)
	if err != nil {
		return err
	}
	if data != nil && bytes.Equal(raw, s.rawData) {
		// Nobody else has changed the session since the load, so what is stored now counts as loaded.
		s.rawData, s.loadGen = data, l.gen.Load()
	}
	s.data.keep(key, value)
	return nil
}

// takeKept takes over what middleware keep in the session from raw, which another request has stored since this one
// loaded it, and reports whether it did. The other changes of this request stand, but it has none to those values that
// were not stored at once.
func (s *Session) takeKept(raw []byte) bool {
	if isRecord(raw) || bytes.Equal(raw, s.rawData) {
		return false
	}
	stored := acquireData()
	defer releaseData(stored)
	if _, err := stored.decode(raw); err != nil {
		return false // what this request stores takes its place
	}
	s.data.Lock()
	defer s.data.Unlock()
	if !s.data.heldAsGob() {
		return false // a codec has no such values
	}
	copyKept(s.data.Data, stored.Data)
	return true
}

// keep sets the value that a middleware keeps under key, or removes it if value is nil. The request does not count as one
// that changed the session by it.
func (d *data) keep(key sessionvalue.Key, value any) {
	d.Lock()
	defer d.Unlock()
	if value == nil {
		delete(d.Data, key)
		return
	}
	d.Data[key] = value
}

// copyKept has to keep what from does of the values of middleware, and nothing else of them.
func copyKept(to, from map[any]any) {
	for key := range to {
		if _, ok := key.(sessionvalue.Key); ok {
			delete(to, key)
		}
	}
	for key, value := range from {
		if _, ok := key.(sessionvalue.Key); ok {
			to[key] = value
		}
	}
}
