// Package answer tells a middleware what became of the response once c.Next() returned.
//
//   - Timed out: timeout.New, or a fasthttp handler such as fasthttp.TimeoutHandler, answered in place of the handler,
//     and the client gets that timeout response.
//   - Unfinished: a handler behind the caller was given up on and may still write the response. A timeout in front of
//     the caller leaves none: c.Next() returns there once the handlers are done.
//   - Abandoned: the context outlives the handlers, after a timeout or for a stream such as that of sse. Without a
//     timeout the response is still the one the client gets.
//   - Dropped: the connection was closed without a response, as c.Drop() does.
//   - Ended: c.End() has sent the response already, whatever the handlers have done to it since.
//   - Replayed: the response answers an earlier request, as one of the idempotency middleware does.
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
	"fmt"
	"net"
	"sync/atomic"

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

// Response returns the response the client gets: see Settled, or else the one the handlers wrote.
func (a Answer) Response() *fasthttp.Response {
	if settled := a.Settled(); settled != nil {
		return settled
	}
	return &a.ctx.Response
}

// Settled returns the response that the client gets whatever the handlers still do to theirs: that of the timeout, or the one
// c.End has sent, without a body stream. It is nil if there is none.
func (a Answer) Settled() *fasthttp.Response {
	if a.timeout != nil {
		return a.timeout
	}
	return a.Ended()
}

// Ended returns the response that c.End has sent before any timeout, or nil.
func (a Answer) Ended() *fasthttp.Response {
	if e := a.record(); e != nil && e.isSent.Load() {
		return &e.resp
	}
	return nil
}

func (a Answer) record() *Ended {
	if a.ctx == nil {
		return nil
	}
	e, ok := a.ctx.Value(endedKey{}).(*Ended) // UserValue would read without a lock
	if !ok {
		return nil
	}
	return e
}

// Dropped reports whether the client gets nothing at all. A hijack does not count: its handler usually writes the
// answer itself.
func (a Answer) Dropped() bool { return a.timeout == nil && dropped(a.ctx) }

// Nothing reports whether the client gets nothing at all, where status is the one of the answer: also of a hijack if net/http's
// server has the connection, and over HTTP/2 of an interim status, for which that ends the request.
func (a Answer) Nothing(status int) bool {
	if a.Dropped() || a.timeout != nil || a.ctx.UserValue(hijackKey{}) == nil {
		return a.Dropped()
	}
	return a.ctx.Hijacked() || (status < fasthttp.StatusOK && !a.ctx.Request.Header.IsHTTP11())
}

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

// Unsent reports whether the response the handlers wrote may not be sent as it is, so that it is none to store: the
// connection was dropped, or hijacked, as the adaptor also does for an aborted net/http handler. fasthttp sends the
// response before a hijack handler unless HijackSetNoResponse(true) was set, and what the hijack handler writes is not
// in it, so every hijack counts.
func (a Answer) Unsent() bool { return a.ctx.Hijacked() || dropped(a.ctx) }

// Replayed reports whether the response is one stored for an earlier request, whose query, body or user may be another.
func (a Answer) Replayed() bool { return a.ctx.UserValue(replayKey{}) != nil }

// Gone reports whether c.End has taken the body stream of the response, sent or not, so that nothing is left of it to store. Only a
// caller whose handlers are done asks, see Unfinished.
func (a Answer) Gone() bool {
	e := a.record()
	if e == nil || !e.isStream {
		return false
	}
	resp := &a.ctx.Response // the handler may have written another one if it was not sent
	return e.isSent.Load() || (!resp.IsBodyStream() && len(resp.Body()) == 0)
}

// Pending is a request whose handlers are about to run.
type Pending struct {
	ctx  *fasthttp.RequestCtx
	run  *Run
	late bool // the timeout.New in front of the caller had timed out before
}

// Before is called before c.Next(): after it, a handler that was given up on may write the locals this reads.
func Before(ctx *fasthttp.RequestCtx) Pending {
	run := RunOf(ctx)
	return Pending{ctx: ctx, run: run, late: run.join()}
}

// After is called once c.Next() returned, where abandoned is c.IsAbandoned().
func (p Pending) After(abandoned bool) Result {
	return Result{Answer: Of(abandoned, p.ctx), run: p.run, late: p.late}
}

// Result is the Answer to a request, and what the caller may do with the response the handlers wrote.
type Result struct {
	run *Run // the one the caller is part of, or nil if no timeout.New is in front of it
	Answer
	late bool
}

// Unfinished reports whether a handler behind the caller was given up on: it may still write the response. Finding out
// can take a second after a timeout in front of the caller, but then nobody waits for the caller (see Run.GiveUpIf).
func (r Result) Unfinished() bool {
	if r.run != nil {
		return r.run.unfinished(r.late)
	}
	return r.timeout != nil
}

type (
	dropKey   struct{}
	hijackKey struct{}
	endedKey  struct{}
	replayKey struct{}
)

// CombineKeeps makes middleware/combine leave the response on record when it undoes what a handler did that refused the request.
func (endedKey) CombineKeeps() {}

// Ended is a response that c.End sends.
type Ended struct {
	resp     fasthttp.Response // set before isSent
	isSent   atomic.Bool
	isStream bool // it has a body stream, which is not in resp
}

// CtxCopyOmits leaves it out of a copy of the request, which has a response of its own.
func (*Ended) CtxCopyOmits() bool { return true }

// RecordEnd leaves a record on ctx that c.End sends its response from now on.
func RecordEnd(ctx *fasthttp.RequestCtx) *Ended {
	e := &Ended{isStream: ctx.Response.IsBodyStream()}
	ctx.SetUserValue(endedKey{}, e)
	return e
}

// Sent records that c.End has sent resp, which has no body stream any more, as it is now.
func (e *Ended) Sent(resp *fasthttp.Response) {
	resp.Header.CopyTo(&e.resp.Header)
	e.resp.SetBody(resp.Body()) // a copy, as a handler can still change that one
	e.isSent.Store(true)
}

// ErrEndedLate is what c.End returns if a timeout has answered the request before. The response of the handler is complete, which a
// middleware behind the timeout goes by that stores it.
var ErrEndedLate = fmt.Errorf("the request has timed out: %w", net.ErrClosed)

// MarkDropped records that the client of ctx is sent no response.
func MarkDropped(ctx *fasthttp.RequestCtx) { ctx.SetUserValue(dropKey{}, true) }

// MarkHijack records that a hijack of ctx sends no response, whatever the handler passes to HijackSetNoResponse.
func MarkHijack(ctx *fasthttp.RequestCtx) { ctx.SetUserValue(hijackKey{}, true) }

// MarkReplayed records that the response on ctx was stored for an earlier request.
func MarkReplayed(ctx *fasthttp.RequestCtx) { ctx.SetUserValue(replayKey{}, true) }

func dropped(ctx *fasthttp.RequestCtx) bool { return ctx.UserValue(dropKey{}) != nil }
