package combine

import (
	"bytes"
	"errors"
	"slices"
	"sync"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/nexthook"
	"github.com/gofiber/fiber/v3/internal/unsent"
)

// run is a group that runs its handlers for a request, which makes it what their c.Next() runs.
type run struct {
	c        fiber.Ctx
	ctx      nexthook.Ctx  // where c holds its hook
	outer    nexthook.Hook // the group this one is a handler of, nil for none
	handlers []fiber.Handler
}

// enter installs self, the group r belongs to, on c.
func (r *run) enter(self nexthook.Hook, c fiber.Ctx, handlers []fiber.Handler) {
	r.c, r.ctx, r.handlers = c, nexthook.Of(c), handlers
	r.outer = r.ctx.Hook()
	r.ctx.SetHook(self)
}

// proceed runs what comes after the group: the next handler of the chain, or what c.Next() runs in the outer group.
func (r *run) proceed(self nexthook.Hook) error {
	r.ctx.SetHook(r.outer)
	defer r.swap(r.outer, self)
	return r.c.Next()
}

// leave puts the outer group back in the place of self, the group r belongs to. It reports whether r can be used for
// another request.
func (r *run) leave(self nexthook.Hook) bool {
	return r.swap(self, r.outer)
}

// swap installs next in the place of hook, and does nothing when a handler had the request routed again with
// c.RestartRouting(), which answered it and took every group off.
//
// It reports false, and does nothing either, for a context that was given up on, as timeout.New does with that of a
// handler it no longer waits for. That handler still runs on the context and may yet call c.Next(), which has to find
// the group as it was: the group taken off, the call would go past the handlers it has not run.
func (r *run) swap(hook, next nexthook.Hook) bool {
	if r.c.IsAbandoned() {
		return false
	}
	if r.ctx.Hook() == hook {
		r.ctx.SetHook(next)
	}
	return true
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
	r.enter(r, c, handlers)
	defer r.end()
	return handlers[0](c)
}

// Next runs the handler after the one that calls c.Next(), and what comes after the group once the last one does.
func (r *allRun) Next() error {
	if r.index == len(r.handlers)-1 {
		return r.proceed(r)
	}
	r.index++
	defer r.back()
	return r.handlers[r.index](r.c)
}

// back returns to the handler before, which may call c.Next() again.
func (r *allRun) back() {
	if !r.c.IsAbandoned() { // see swap
		r.index--
	}
}

func (r *allRun) end() {
	if r.leave(r) {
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
	passed     bool                    // a handler let the request through
}

var anyRuns sync.Pool

func serveAny(c fiber.Ctx, handlers []fiber.Handler) error {
	r, ok := anyRuns.Get().(*anyRun)
	if !ok {
		r = new(anyRun)
	}
	r.enter(r, c, handlers)
	defer r.end()

	r.before.take(c.RequestCtx(), r.ctx)
	last := len(handlers) - 1
	for _, handler := range handlers[:last] {
		err := handler(c)
		if r.settled() {
			return err
		}
		r.undo(err)
	}
	err := handlers[last](c)
	if r.settled() {
		return err
	}
	return r.answer(err)
}

// settled reports whether what the handler that returned did to the request is final: it let the request through, or
// it did not, but the request is dealt with, so that no other handler may.
func (r *anyRun) settled() bool {
	if r.c.IsAbandoned() || r.passed || r.ctx.Hook() != r { // in this order, and for these reasons, see swap
		return true
	}
	// The connection is closed or taken over, or fasthttp sends the answer it was given in place of the response.
	fctx := r.c.RequestCtx()
	return unsent.Is(fctx) || fctx.LastTimeoutErrorResponse() != nil
}

// undo takes what the handler that refused the request with err changed off the request, for the next one to find it
// as the first did.
func (r *anyRun) undo(err error) {
	fctx := r.c.RequestCtx()
	r.challenge(&fctx.Response.Header)
	if failed(&fctx.Response, err) {
		r.failure = newFailure(err, fctx, r.ctx, &r.before)
	}
	r.before.restore(fctx, r.ctx)
}

// answer returns the error to answer a request with that every handler refused, the last one with err. The response is
// the last one's, or that of the last one that failed, and has the challenges of all of them: each names credentials
// that may let the client in (RFC 9110 Section 11.6.1).
func (r *anyRun) answer(err error) error {
	fctx := r.c.RequestCtx()
	h := &fctx.Response.Header
	r.challenge(h)
	if r.failure != nil && !failed(&fctx.Response, err) {
		r.failure.restore(fctx, r.ctx)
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
	r.passed = true
	return r.proceed(r)
}

func (r *anyRun) end() {
	if r.leave(r) {
		r.run, r.failure, r.passed = run{}, nil, false
		r.before.drop()
		r.challenges.Reset()
		anyRuns.Put(r)
	}
}
