// Package errorreplay marks a request the server refused while reading it, for which Fiber still runs the middleware,
// so middleware that stores responses can stay out.
package errorreplay

import (
	"context"
	"sync/atomic"

	"github.com/valyala/fasthttp"
)

type key struct{}

// Refusal is what Mark leaves on a request.
type Refusal struct {
	err     error
	inChain atomic.Bool // a handler that flushed may still read the user values, so the end of the chain writes none
}

// Mark flags ctx as refused with err until ctx is reset.
func Mark(ctx *fasthttp.RequestCtx, err error) *Refusal {
	r := &Refusal{err: err}
	ctx.SetUserValue(key{}, r)
	return r
}

// SetInChain says whether the middleware runs now, and not the ErrorHandler.
func (r *Refusal) SetInChain(in bool) { r.inChain.Store(in) }

// CtxCopyClone returns the mark as it is now: a handler that goes on after the middleware was called by the middleware.
func (r *Refusal) CtxCopyClone() any {
	clone := &Refusal{err: r.err}
	clone.inChain.Store(r.inChain.Load())
	return clone
}

// RefusedInFront reports whether outer, the context of a net/http request, is that of a request the server refused.
func RefusedInFront(outer context.Context) bool {
	_, ok := outer.Value(key{}).(*Refusal)
	return ok
}

// Follow flags ctx as refused if outer does, the context of the net/http request that ctx is built of.
func Follow(ctx *fasthttp.RequestCtx, outer context.Context) { //nolint:revive // context-as-argument: as in Mark, it is ctx that changes
	if r, ok := outer.Value(key{}).(*Refusal); ok {
		ctx.SetUserValue(key{}, r)
	}
}

// Active reports whether ctx is a refused request.
func Active(ctx *fasthttp.RequestCtx) bool {
	return Err(ctx) != nil
}

// InChain reports whether ctx is a refused request whose middleware runs now.
func InChain(ctx *fasthttp.RequestCtx) bool {
	r, ok := ctx.UserValue(key{}).(*Refusal)
	return ok && r.inChain.Load()
}

// Err returns the error ctx was refused with, or nil for any other request.
func Err(ctx *fasthttp.RequestCtx) error {
	if r, ok := ctx.UserValue(key{}).(*Refusal); ok {
		return r.err
	}
	return nil
}
