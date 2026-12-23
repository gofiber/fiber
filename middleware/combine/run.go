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

// run is a group that runs its handlers for a request, which makes it what their c.Next() runs.
type run struct {
	c        fiber.Ctx     // what the handlers get
	given    fiber.Ctx     // what the group got, if that may have a Next of its own, nil otherwise
	ctx      nexthook.Ctx  // where c holds its hook
	outer    nexthook.Hook // the group this one is a handler of, nil for none
	handlers []fiber.Handler
	abandons uint32 // of the context, before the first handler
}

// enter installs self, the group r belongs to, on c. When a timeout answered the request before it got to the group, it
// stops the chain instead, for nothing else to get past the group, and reports false.
func (r *run) enter(self nexthook.Hook, c fiber.Ctx, handlers []fiber.Handler) bool {
	r.c, r.ctx, r.handlers = c, nexthook.Of(c), handlers
	// In this order: a timeout whose answer timedOut does not see yet moves the count from here on.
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

// wrapped is what the handlers get in place of a context that something wrapped before it ran the group. The Next of
// that one stands for what comes after the group, and need not lead to the hook.
type wrapped struct {
	fiber.Ctx
	ctx nexthook.Ctx
}

// Next runs what the hook does.
func (c *wrapped) Next() error {
	return c.ctx.Next()
}

// givenUp reports whether the context was abandoned while the group ran, as timeout.New abandons that of a handler it
// no longer waits for. That handler still runs on the context, so the one that returns has to leave the group alone.
//
// It does not count when the context was abandoned in front of the group: whoever did went on with the request.
func (r *run) givenUp() bool {
	return r.ctx.Abandons() != r.abandons
}

// errGivenUp is what a group returns, and c.Next() in it, once the request was given up on. The client has its answer,
// and c.Next() cannot tell whether it is called by the handler that still runs, or by one before it that would go past
// that one.
var errGivenUp = fiber.ErrServiceUnavailable

// proceed runs what comes after the group: the next handler of the chain, or what c.Next() runs in the outer group.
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
	index int // of the handler that runs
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

// Next runs the handler after the one that calls c.Next(), and what comes after the group once the last one does.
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

// back returns to the handler before, which may call c.Next() again.
func (r *allRun) back() {
	if r.ctx.Resume(r, r.abandons) {
		r.index--
	}
}

// end puts the outer group back, and r where another request finds it. A handler that still runs keeps both.
func (r *allRun) end() {
	if r.ctx.Resume(r.outer, r.abandons) {
		*r = allRun{}
		allRuns.Put(r)
	}
}

// anyRun is a run of Any.
type anyRun struct {
	run
	before     snapshot                // the request as it was before the first handler
	failure    *failure                // the answer of the last handler that failed, nil for none
	challenges fasthttp.ResponseHeader // of the handlers that refused the request
	restarts   int                     // of the context, before the first handler
	passed     bool                    // a handler let the request through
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
		// fasthttp has no way to set the stream aside, so a refusal leaves the next handler a response without content.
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

// settled reports whether what the handler that returned did to the request is final: it let the request through, or
// it did not, but the request is dealt with, so that no other handler may.
func (r *anyRun) settled() bool {
	// Whether the request was given up on goes first, since a handler may still write the rest then. One that had the
	// request routed again answers with what that came to.
	if r.givenUp() || r.passed || r.ctx.Restarts() != r.restarts {
		return true
	}
	// The connection is closed or taken over, or a timeout answers.
	fctx := r.c.RequestCtx()
	return unsent.Is(fctx) || unsent.Ended(fctx) || timedOut(r.c)
}

// timedOut reports whether fasthttp was given an answer to send in place of the response, as after a timeout.
func timedOut(c fiber.Ctx) bool {
	// A timeout.New in front answers from another goroutine and holds this mutex while it does, as it may now.
	if mu, ok := c.Locals(wiretarget.TimeoutAnswerKey).(*sync.Mutex); ok {
		if !mu.TryLock() {
			return true
		}
		defer mu.Unlock()
	}
	return c.RequestCtx().LastTimeoutErrorResponse() != nil
}

// undo takes what the handler that refused the request with err changed off the request, for the next one to find it
// as the first did.
func (r *anyRun) undo(err error) {
	fctx := r.c.RequestCtx()
	r.challenge(&fctx.Response.Header)
	if failed(&fctx.Response, err) {
		r.failure = newFailure(err, r.c, r.ctx, &r.before)
	}
	r.before.discard(fctx)
	r.before.restore(r.c, r.ctx)
}

// answer returns the error to answer a request with that every handler refused, the last one with err. The response is
// the last one's, or that of the last one that failed, and has the challenges of all of them: each names credentials
// that may let the client in (RFC 9110 Section 11.6.1).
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

// challenge adds the challenges in h to those of the handlers before, each once.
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

// failed reports whether a handler that answered with resp and err broke, rather than refused the request: the answer
// is a 5xx, as is the one to an error that has no status of its own.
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

// end puts the outer group back, and r where another request finds it. A handler that still runs keeps both.
func (r *anyRun) end() {
	if r.ctx.Resume(r.outer, r.abandons) {
		r.run, r.failure, r.passed = run{}, nil, false
		r.before.drop()
		r.challenges.Reset()
		anyRuns.Put(r)
	}
}
