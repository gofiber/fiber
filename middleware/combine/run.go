package combine

import (
	"bytes"
	"errors"
	"slices"
	"sync"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/nexthook"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// run is a group that is running its handlers for a request. It is installed as the hook that their c.Next() calls.
type run struct {
	c        fiber.Ctx     // what the handlers get
	given    fiber.Ctx     // what the group got, if its Next may not lead to the hook; nil otherwise
	ctx      nexthook.Ctx  // where c holds its hook
	outer    nexthook.Hook // the group that this one is nested in, nil for none
	handlers []fiber.Handler
	abandons uint32 // how often the context had been abandoned before the first handler ran
}

// enter installs self, the group that r belongs to, as the hook of c. If a timeout answered the request before it got
// to the group, enter stops the chain instead, so that nothing gets past the group, and returns false.
func (r *run) enter(self nexthook.Hook, c fiber.Ctx, handlers []fiber.Handler) bool {
	r.c, r.ctx, r.handlers = c, nexthook.Of(c), handlers
	// Count first: a timeout that answers too late for timedOut to see it raises the count after this.
	r.abandons = r.ctx.Abandons()
	if c.IsAbandoned() && timedOut(c) {
		r.ctx.Stop()
		return false
	}
	if !r.ctx.Is(c) {
		r.c, r.given = &wrapped{Ctx: c, ctx: r.ctx}, c
	}
	r.outer = r.ctx.Hook()
	r.ctx.SetHook(self)
	return true
}

// wrapped is what the handlers get when the group was called with something other than the app's own context, such as a
// wrapper around it. The Next of such a context is what comes after the group, and it may not lead to the hook.
type wrapped struct {
	fiber.Ctx
	ctx nexthook.Ctx
}

// Next calls the Next of the context that holds the hook.
func (c *wrapped) Next() error {
	return c.ctx.Next()
}

// givenUp reports whether the context was abandoned while the group ran, as timeout.New does when it stops waiting for
// a handler. That handler still runs on the context, so whatever returns in the meantime has to leave the group alone.
//
// A context that was abandoned in front of the group does not count, since the request went on after that.
func (r *run) givenUp() bool {
	return r.ctx.Abandons() != r.abandons
}

// errGivenUp is what a group, and c.Next() in it, returns once the request was given up on. The client already has its
// answer. Besides, c.Next() cannot tell whether the late handler calls it, or a handler before it that would then skip
// the late one.
var errGivenUp = fiber.ErrServiceUnavailable

// proceed runs what comes after the group: the next handler of the chain, or the next step of the outer group.
func (r *run) proceed(self nexthook.Hook) error {
	r.ctx.SetHook(r.outer)
	defer r.ctx.Resume(self, r.abandons)
	if r.given != nil {
		return r.given.Next()
	}
	return r.ctx.Next()
}

// allRun is a run of All.
type allRun struct {
	run
	index int // of the handler that is running
}

var allRuns sync.Pool

func serveAll(c fiber.Ctx, handlers []fiber.Handler) error {
	r, ok := allRuns.Get().(*allRun)
	if !ok {
		r = new(allRun)
	}
	if !r.enter(r, c, handlers) {
		return errGivenUp
	}
	defer r.end()
	return handlers[0](r.c)
}

// Next runs the handler after the one that called c.Next(). If that was the last one, it runs what comes after the
// group.
func (r *allRun) Next() error {
	if r.givenUp() {
		return errGivenUp
	}
	if r.index == len(r.handlers)-1 {
		return r.proceed(r)
	}
	r.index++
	defer r.back()
	return r.handlers[r.index](r.c)
}

// back returns to the handler that called c.Next(), which may call it again.
func (r *allRun) back() {
	if r.ctx.Resume(r, r.abandons) {
		r.index--
	}
}

// end puts the outer group back and r into the pool. If the request was given up on, a handler may still be using both,
// so end leaves them alone.
func (r *allRun) end() {
	if r.ctx.Resume(r.outer, r.abandons) {
		*r = allRun{}
		allRuns.Put(r)
	}
}

// anyRun is a run of Any.
type anyRun struct {
	run
	before     snapshot                // the request as it was before the first handler ran
	failure    *failure                // the answer of the last handler that failed, nil for none
	challenges fasthttp.ResponseHeader // the challenges of the handlers that refused the request
	restarts   int                     // how often the routing had been restarted before the first handler ran
	passed     bool                    // whether a handler let the request through
}

var anyRuns sync.Pool

func serveAny(c fiber.Ctx, handlers []fiber.Handler) error {
	r, ok := anyRuns.Get().(*anyRun)
	if !ok {
		r = new(anyRun)
	}
	if !r.enter(r, c, handlers) {
		return errGivenUp
	}
	defer r.end()

	r.before.take(c, r.ctx)
	if c.RequestCtx().Response.IsBodyStream() {
		// fasthttp cannot set the stream aside, so after a refusal the next handler gets a response without a body.
		filestream.DropBodyFields(&r.before.resp.Header)
	}
	r.restarts = r.ctx.Restarts()
	last := len(handlers) - 1
	for _, handler := range handlers[:last] {
		err := handler(r.c)
		if r.settled() {
			return err
		}
		r.undo(err)
	}
	err := handlers[last](r.c)
	if r.settled() {
		return err
	}
	return r.answer(err)
}

// settled reports whether the group ends with the handler that just returned: either it let the request through, or the
// request is already dealt with, so no other handler may let it through.
func (r *anyRun) settled() bool {
	// givenUp goes first, since a handler that still runs may be writing the other fields. If a handler restarted the
	// routing, the result of that is the answer.
	if r.givenUp() || r.passed || r.ctx.Restarts() != r.restarts {
		return true
	}
	// The connection was closed or taken over, or a timeout answers.
	fctx := r.c.RequestCtx()
	return unsent.Is(fctx) || unsent.Ended(fctx) || timedOut(r.c)
}

// timedOut reports whether fasthttp was given an answer to send in place of the response, as after a timeout.
func timedOut(c fiber.Ctx) bool {
	// A timeout.New in front answers on another goroutine, possibly right now, and holds this mutex while it does.
	if mu, ok := c.Locals(wiretarget.TimeoutAnswerKey).(*sync.Mutex); ok {
		if !mu.TryLock() {
			return true
		}
		defer mu.Unlock()
	}
	return c.RequestCtx().LastTimeoutErrorResponse() != nil
}

// undo takes back what a handler changed before it refused the request with err, so the next handler finds the request
// as the first one did.
func (r *anyRun) undo(err error) {
	fctx := r.c.RequestCtx()
	r.challenge(&fctx.Response.Header)
	if failed(&fctx.Response, err) {
		r.failure = newFailure(err, r.c, r.ctx, &r.before)
	}
	r.before.discard(fctx)
	r.before.restore(r.c, r.ctx)
}

// answer prepares the answer to a request that every handler refused, the last one with err, and returns the error to
// go with it. The answer is that of the last handler, or of the last one that failed. It gets the challenges of all the
// handlers, since each one names credentials that may let the client in (RFC 9110 Section 11.6.1).
func (r *anyRun) answer(err error) error {
	fctx := r.c.RequestCtx()
	h := &fctx.Response.Header
	r.challenge(h)
	if r.failure != nil && !failed(&fctx.Response, err) {
		r.before.discard(fctx)
		r.failure.restore(r.c, r.ctx)
		err = r.failure.err
	}
	canonical := fieldname.Canonical(h)
	for _, field := range challengeFields {
		fieldname.Del(h, field, canonical)
		for _, line := range r.challenges.PeekAll(field) {
			h.AddBytesV(field, line)
		}
	}
	return err
}

// challengeFields are the fields that tell a client how to authenticate.
var challengeFields = [...]string{fiber.HeaderWWWAuthenticate, fiber.HeaderProxyAuthenticate}

// challenge adds the challenges in h to those of the handlers before, without duplicates.
func (r *anyRun) challenge(h *fasthttp.ResponseHeader) {
	canonical := fieldname.Canonical(h)
	for _, field := range challengeFields {
		for _, line := range fieldname.Lines(h, field, canonical) {
			sent := func(challenge []byte) bool { return bytes.Equal(challenge, line) }
			if !slices.ContainsFunc(r.challenges.PeekAll(field), sent) {
				r.challenges.AddBytesV(field, line)
			}
		}
	}
}

// failed reports whether a handler that answered with resp and err broke instead of refusing the request. It did if the
// answer is a 5xx, which is also the answer to an error without a status of its own.
func failed(resp *fasthttp.Response, err error) bool {
	status := resp.StatusCode()
	if err != nil {
		fiberErr, ok := errors.AsType[*fiber.Error](err)
		if !ok || fiberErr == nil {
			return true
		}
		status = fiberErr.Code
	}
	return status >= fiber.StatusInternalServerError
}

// Next lets the request through.
func (r *anyRun) Next() error {
	if r.givenUp() {
		return errGivenUp
	}
	r.passed = true
	return r.proceed(r)
}

// end puts the outer group back and r into the pool. If the request was given up on, a handler may still be using both,
// so end leaves them alone.
func (r *anyRun) end() {
	if r.ctx.Resume(r.outer, r.abandons) {
		r.run, r.failure, r.passed = run{}, nil, false
		r.before.drop()
		r.challenges.Reset()
		anyRuns.Put(r)
	}
}
