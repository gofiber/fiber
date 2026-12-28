// Package bodyhold keeps the buffer that a response body was in until the request ends, for a middleware that puts
// another body in its place. A handler may still hold what c.Response().Body() returned from the buffer, and must not
// see there what another request writes.
package bodyhold

import (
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
// The pointer is not stored once timeout.New has answered the request (see wiretarget.SetBeforeAnswer).
func Keep[T any, P Buffer[T]](ctx *fasthttp.RequestCtx, key any, buffer P) {
	wiretarget.SetBeforeAnswer(ctx, key, kept[T, P]{weak.Make((*T)(buffer))})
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
