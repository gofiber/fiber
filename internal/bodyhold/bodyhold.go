// Package bodyhold keeps the buffer that a response body was in until the request ends, for a middleware that puts
// another body in its place. A handler may still hold what c.Response().Body() returned from the buffer, and must not
// see there what another request writes.
package bodyhold

import (
	"sync"
	"weak"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// Buffer is a pointer to what has the buffer. GiveBack lets other requests use it.
type Buffer[T any] interface {
	*T
	GiveBack()
}

// Keep has buffer given back once the request of ctx is reset, as fasthttp's server resets it when it ends. Until then the
// request only has a weak pointer to it, as a user value under key, the caller's own. So the garbage collector can free
// the buffer while a slow client receives the new body, unless a handler still uses it.
//
// timeout.New answers a request on another goroutine than the handlers behind it run on, under a lock, and the middleware
// in front may then read the user values. So the pointer is stored under that lock, and not at all after the answer.
func Keep[T any, P Buffer[T]](ctx *fasthttp.RequestCtx, key any, buffer P) {
	if mu, ok := ctx.Value(wiretarget.TimeoutAnswerKey).(*sync.Mutex); ok { // UserValue would read without a lock
		if !mu.TryLock() {
			return
		}
		defer mu.Unlock()
		if ctx.LastTimeoutErrorResponse() != nil {
			return
		}
	}
	ctx.SetUserValue(key, kept[T, P]{weak.Make((*T)(buffer))})
}

type kept[T any, P Buffer[T]] struct{ buffer weak.Pointer[T] }

// Close gives the buffer back. fasthttp calls it when it resets the request.
func (k kept[T, P]) Close() error {
	if buffer := k.buffer.Value(); buffer != nil {
		P(buffer).GiveBack()
	}
	return nil
}

// CtxCopyOmits leaves the buffer out of a copy of the request (see fiber.CopyCtx): it is the request's to give back.
func (kept[T, P]) CtxCopyOmits() bool { return true }
