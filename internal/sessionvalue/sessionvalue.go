// Package sessionvalue lets a middleware keep a value of its own in the session of an application, as csrf keeps its token
// there. A save stores the whole session as its request holds it, so a request that has set such a value would take back what
// another one has stored since it loaded the session. Update changes the value alone.
//
// Only package session can do that. It installs the function, as it is none of the methods an application needs.
package sessionvalue

import (
	"context"
	"sync"
)

// Key is a key that such a value is kept under. A save of the session leaves what is stored under it as it is.
type Key interface {
	KeptInSession()
}

// UpdateFunc is what Update calls.
type UpdateFunc func(ctx context.Context, sess any, key Key, change func(value any) (any, bool)) error

var (
	// update is set before the first request: whoever has a session has imported package session, whose init installs it.
	update UpdateFunc
	once   sync.Once
)

// SetUpdate installs what Update calls. The first call wins. Package session calls it from its init, and nothing else should.
func SetUpdate(fn UpdateFunc) { once.Do(func() { update = fn }) }

// Update changes the value under key in sess, a *session.Session, and at once in the storage, where other requests find it
// from then on. The request does not count as one that changed the session by that.
//
// change is given the value, or nil if there is none, and returns the new one, or nil to remove it, and whether to change
// it at all. It is asked about the value the request has loaded and, if that has to change, about the one that is stored
// by now, which the change then applies to. It runs under the lock of the session, so it must not use that.
func Update(ctx context.Context, sess any, key Key, change func(value any) (any, bool)) error {
	return update(ctx, sess, key, change)
}
