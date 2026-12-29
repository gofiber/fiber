package answer

import (
	"sync/atomic"

	"github.com/valyala/fasthttp"
)

type runKey struct{}

// RunKey is the request local under which timeout.New leaves the *Run of the handlers behind it.
var RunKey any = runKey{}

// Run is the handlers one timeout.New runs on a goroutine of its own. When that timeout.New answers, c.Next still
// returns there only once the handlers behind are done, so their response is finished and the caller's to use.
type Run struct {
	gaveUp atomic.Bool // a handler that a fasthttp.TimeoutHandler gave up on may still set it
	left   atomic.Bool // the timeout.New does not wait for the handlers any more
}

// RunOf returns the run c.Next is about to be called in, or nil if no timeout.New is in front.
func RunOf(ctx *fasthttp.RequestCtx) *Run {
	run, ok := ctx.UserValue(RunKey).(*Run)
	if !ok {
		return nil
	}
	return run
}

// CtxCopyOmits keeps the run out of a CtxCopy, whose handlers are not part of it.
func (*Run) CtxCopyOmits() bool { return true }

// GiveUp records that a handler behind the caller was given up on and may still run.
func (r *Run) GiveUp() {
	if r != nil {
		r.gaveUp.Store(true)
	}
}

// Leave records that the timeout.New of r timed out and does not wait for its handlers any more.
func (r *Run) Leave() { r.left.Store(true) }

// Left reports whether Leave was called.
func (r *Run) Left() bool { return r != nil && r.left.Load() }

// Inherit records what inner, a run the caller waited for, did. It reports whether a handler behind inner was given up on.
func (r *Run) Inherit(inner *Run) bool {
	gaveUp := inner.gaveUp.Load()
	if gaveUp {
		r.GiveUp()
	}
	return gaveUp
}
