// Package answer tells a middleware what became of the response once c.Next() returned.
//
//   - Timed out: timeout.New, or a fasthttp handler such as fasthttp.TimeoutHandler, answered in place of the handler,
//     and the client gets that timeout response.
//   - Unfinished: a handler behind the caller was given up on and may still write the response. A timeout in front of
//     the caller leaves none: c.Next() returns there once the handlers are done.
//   - Abandoned: the context outlives the handlers, after a timeout or for a stream such as that of sse. Without a
//     timeout the response is still the one the client gets.
//   - Dropped: the connection was closed without a response, as c.Drop() does.
//
// A middleware that reads or writes the response after c.Next() asks before and after:
//
//	before := answer.Before(c.RequestCtx())
//	err := c.Next()
//	after := before.After(c.IsAbandoned())
//	if err != nil || after.Unfinished() {
//		return err
//	}
//
// One that only asks what the client gets uses Of. The value of c.IsAbandoned() is passed in, as its atomic load has to
// come before the timeout response is read.
package answer

import (
	"github.com/valyala/fasthttp"
)

// Answer is what the client of a request gets.
type Answer struct {
	ctx     *fasthttp.RequestCtx
	timeout *fasthttp.Response // the timeout response, or nil
}

// Of returns the answer to the request of ctx, where abandoned is c.IsAbandoned().
func Of(abandoned bool, ctx *fasthttp.RequestCtx) Answer { //nolint:revive // abandoned is what the request is, no mode
	if !abandoned {
		return Answer{ctx: ctx}
	}
	return Answer{ctx: ctx, timeout: ctx.LastTimeoutErrorResponse()}
}

// TimedOut reports whether the client gets a timeout response instead of the one the handlers wrote.
func (a Answer) TimedOut() bool { return a.timeout != nil }

// Response returns the response the client gets: that of the timeout, or the one the handlers wrote.
func (a Answer) Response() *fasthttp.Response {
	if a.timeout != nil {
		return a.timeout
	}
	return &a.ctx.Response
}

// Dropped reports whether the client gets nothing at all. A hijack does not count: its handler usually writes the
// answer itself.
func (a Answer) Dropped() bool { return a.timeout == nil && dropped(a.ctx) }

// NoFinal reports whether the client gets no final response, where status is the one of the answer: the connection was
// dropped, or hijacked with HijackSetNoResponse(true) or after MarkHijack, after a 1xx such as an upgrade, or after a
// 2xx to CONNECT.
func (a Answer) NoFinal(status int) bool {
	if a.timeout != nil {
		return false
	}
	if a.ctx.Hijacked() && (a.ctx.HijackNoResponse() || a.ctx.UserValue(hijackKey{}) != nil || status < fasthttp.StatusOK ||
		(status < fasthttp.StatusMultipleChoices && a.ctx.IsConnect())) {
		return true
	}
	return dropped(a.ctx)
}

// Pending is a request whose handlers are about to run.
type Pending struct {
	ctx *fasthttp.RequestCtx
	run *Run
}

// Before is called before c.Next(): after it, a handler that was given up on may write the locals this reads.
func Before(ctx *fasthttp.RequestCtx) Pending { return Pending{ctx: ctx, run: RunOf(ctx)} }

// After is called once c.Next() returned, where abandoned is c.IsAbandoned().
func (p Pending) After(abandoned bool) Result {
	return Result{Answer: Of(abandoned, p.ctx), run: p.run}
}

// Result is the Answer to a request, and what the caller may do with the response the handlers wrote.
type Result struct {
	run *Run // the one the caller is part of, or nil if no timeout.New is in front of it
	Answer
}

// Unfinished reports whether a handler behind the caller was given up on: it may still write the response.
func (r Result) Unfinished() bool {
	if r.run != nil {
		return r.run.gaveUp
	}
	return r.timeout != nil
}

// MaybeUnfinished is Unfinished, but also true if nothing tells whether a fasthttp handler still runs (see Run.Doubt).
func (r Result) MaybeUnfinished() bool { return r.Unfinished() || r.run != nil && r.run.doubt }

// Unsent reports whether the response the handlers wrote may not be sent as it is, so that it is none to store: the
// connection was dropped, or hijacked, as the adaptor also does for an aborted net/http handler. fasthttp sends the
// response before a hijack handler unless HijackSetNoResponse(true) was set, and what the hijack handler writes is not
// in it, so every hijack counts.
func (r Result) Unsent() bool { return r.ctx.Hijacked() || dropped(r.ctx) }

type (
	dropKey   struct{}
	hijackKey struct{}
)

// MarkDropped records that the client of ctx is sent no response.
func MarkDropped(ctx *fasthttp.RequestCtx) { ctx.SetUserValue(dropKey{}, true) }

// MarkHijack records that a hijack of ctx sends no response, whatever the handler passes to HijackSetNoResponse.
func MarkHijack(ctx *fasthttp.RequestCtx) { ctx.SetUserValue(hijackKey{}, true) }

func dropped(ctx *fasthttp.RequestCtx) bool { return ctx.UserValue(dropKey{}) != nil }
