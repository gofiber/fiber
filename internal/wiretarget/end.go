package wiretarget

import (
	"bufio"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/valyala/fasthttp"
)

// End is a response that c.End sends itself. A timeout.New in front whose time is over meanwhile waits until it was sent, as the
// handler has finished it in time. One with a body stream, which may not end, is cut off after endGrace, or if nothing of it was sent
// yet, the client gets the timeout response instead.
type End struct {
	ctx      *fasthttp.RequestCtx
	inFront  *TimeoutAnswer // of the timeout.New in front, nil without one
	record   *answer.Ended
	wrote    chan struct{} // closed once the first write to the connection is over, for a stream behind a timeout.New
	done     chan struct{} // closed by Finish
	state    atomic.Int32
	isStream bool
}

const (
	endBegun = iota // nothing was sent yet
	endUsed         // the connection was written to, or is about to be
	endFinished
	endCut // by a timeout
)

const endGrace = 50 * time.Millisecond

// BeginEnd has c.End send the response of ctx, until Finish is called. It returns nil if a timeout has answered.
func BeginEnd(ctx *fasthttp.RequestCtx) *End {
	var e *End
	beforeAnswer(ctx, func(inFront *TimeoutAnswer) {
		e = &End{ctx: ctx, inFront: inFront, record: answer.RecordEnd(ctx), isStream: ctx.Response.IsBodyStream()}
		if inFront == nil {
			return
		}
		e.wrote, e.done, inFront.end = make(chan struct{}), make(chan struct{}), e
		if !e.isStream {
			e.state.Store(endUsed)
		}
	})
	return e
}

// Use calls write, which is the first to write to the connection of the request, unless a timeout answers there, which it reports
// with false. One whose time is over meanwhile goes by the state.
func (e *End) Use(write func()) bool {
	if e.isStream {
		if !beforeAnswer(e.ctx, func(*TimeoutAnswer) { e.state.Store(endUsed) }) {
			return false
		}
		if e.wrote != nil {
			defer close(e.wrote)
		}
	}
	sendHeldBack(e.ctx)
	write()
	return true
}

// heldBack is the writer in which fasthttp's server holds back the responses to requests that the client has sent ahead of this one.
var heldBack = field[fasthttp.RequestCtx, *bufio.Writer]("bw")

// sendHeldBack sends them, unless a fasthttp.TimeoutHandler runs: once that gives up, the server may use the writer itself.
func sendHeldBack(ctx *fasthttp.RequestCtx) {
	writer, handlers := heldBack(ctx), timeoutHandlers(ctx)
	if writer == nil || *writer == nil || handlers == nil || handlers.Load() > 0 {
		return
	}
	_ = (*writer).Flush() //nolint:errcheck // what is written next fails, too
}

// Finish records the response as it is now if isSent tells that it was sent, as far as the client took it. It reports false if a
// timeout has cut it off.
func (e *End) Finish(isSent bool) bool { //nolint:revive // flag-parameter: what became of the response
	if e.inFront != nil {
		defer close(e.done)
	}
	if e.state.Swap(endFinished) == endCut {
		return false
	}
	if isSent {
		e.record.Sent(&e.ctx.Response)
	}
	return true
}

// Begin has the caller, a timeout.New whose time is over, answer the request of ctx until it unlocks Mu. See End for a response that
// is being sent.
func (a *TimeoutAnswer) Begin(ctx *fasthttp.RequestCtx) {
	a.Mu.Lock()
	for e := a.end; e != nil && e.state.Load() != endBegun; { // also for one that is about to be recorded
		a.Mu.Unlock()
		var limit <-chan time.Time
		if e.isStream {
			limit = time.After(endGrace)
		}
		select {
		case <-e.done:
		case <-limit:
			isCut := e.state.CompareAndSwap(endUsed, endCut)
			if isCut {
				// The client would take the timeout response for the rest of the other.
				_ = ctx.Conn().Close() //nolint:errcheck // what is still to be written to it fails
			}
			if isCut || e.state.Load() == endCut { // maybe by another timeout.New
				<-e.wrote // it may have used the writer of the server, see sendHeldBack
			} else {
				<-e.done // Finish is about to record the response
			}
		}
		a.Mu.Lock()
		if a.end == e {
			return
		}
		e = a.end
	}
}
