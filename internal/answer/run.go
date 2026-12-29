package answer

import (
	"github.com/valyala/fasthttp"
)

type runKey struct{}

// RunKey is the request local under which timeout.New leaves the *Run of the handlers behind it.
var RunKey any = runKey{}

// Run is the handlers one timeout.New runs on a goroutine of its own. When that timeout.New answers, c.Next still
// returns there only once the handlers behind are done, so their response is finished and the caller's to use.
type Run struct {
	// Only the goroutine of the run uses these.
	gaveUp bool
	doubt  bool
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
		r.gaveUp = true
	}
}

// Doubt records that a fasthttp handler behind the caller may have been given up on, which nothing tells.
func (r *Run) Doubt() {
	if r != nil {
		r.doubt = true
	}
}

// Inherit records what inner, a run the caller waited for, did.
func (r *Run) Inherit(inner *Run) {
	if inner.gaveUp {
		r.GiveUp()
	}
	if inner.doubt {
		r.Doubt()
	}
}
