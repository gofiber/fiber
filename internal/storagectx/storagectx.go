// Package storagectx makes the context that middleware gives its storage in place of the fiber.Ctx.
//
// A fiber.Ctx is a context that never ends, so a storage given one waits past the deadline of the request. The contexts
// of this package end with c.Context() and have the values of c, by which a storage may keep its entries apart:
//
//	ctx, release := storagectx.New(c)
//	defer release()
//	raw, err := storage.GetWithContext(ctx, key)
//
// A call that returns at the deadline can leave a goroutine of the driver running, such as one that opens a connection
// for its pool. It still has the context, while c goes on to other code and then to another request. After release it
// no longer reads c.
package storagectx

import (
	"context"
	"sync"

	"github.com/gofiber/fiber/v3"
)

// ReleaseFunc is called once the storage call has returned. From then on the context has no values, and no goroutine
// reads the fiber.Ctx through it.
type ReleaseFunc func()

// storageContext ends with the context it embeds and has the values of c until release.
type storageContext struct {
	context.Context            //nolint:containedctx // c.Context(), for its end
	c               fiber.Ctx  // nil once released
	mu              sync.Mutex // guards c, which a driver may ask for a value from any goroutine
	both            bool       // the embedded context is asked for a value too, after c
}

// New returns a context that ends with c.Context() and has the values of c. It is c itself when c.Context() never ends.
func New(c fiber.Ctx) (context.Context, ReleaseFunc) {
	ctx := c.Context()
	if ctx.Done() == nil {
		return c, func() {}
	}
	s := &storageContext{Context: ctx, c: c}
	return s, s.release
}

// NewWithContextValues is New with the values of c.Context() too, for the keys c has no value for. Middleware uses it
// for all of its storage calls or for none: a storage that keeps its entries apart by a value would otherwise look for
// one in the wrong place.
func NewWithContextValues(c fiber.Ctx) (context.Context, ReleaseFunc) {
	ctx := c.Context()
	if ctx == context.Background() {
		return c, func() {}
	}
	s := &storageContext{Context: ctx, c: c, both: true}
	return s, s.release
}

// cancelerKey is the key under which the context package asks a context for its own canceler. It is not exported, but
// context.Cause asks a context that has ended for it.
var cancelerKey = func() any {
	r := &keyRecorder{Context: context.Background()}
	_ = context.Cause(r) //nolint:errcheck // only the key it asks for matters
	return r.key
}()

// keyRecorder is an ended context that keeps the key it was last asked for.
type keyRecorder struct {
	context.Context //nolint:containedctx // for the other methods of a context
	key             any
}

func (*keyRecorder) Err() error { return context.Canceled }

func (r *keyRecorder) Value(key any) any {
	r.key = key
	return nil
}

// Value returns the value c has for key, and nil once c is released.
func (s *storageContext) Value(key any) any {
	// With the canceler, a context derived from this one ends together with it, and needs no goroutine to wait for that.
	if key == cancelerKey {
		return s.Context.Value(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil
	}
	if value := s.c.Value(key); value != nil || !s.both {
		return value
	}
	return s.Context.Value(key)
}

// release is the ReleaseFunc of the context.
func (s *storageContext) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.c = nil
}
