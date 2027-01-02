package combine

import (
	"bytes"
	"errors"
	"slices"
	"sync"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/filestream"
)

// allRun is a run of All for a request, and the context that its handlers get.
type allRun struct {
	member
	handlers []fiber.Handler
	index    int // of the handler that is running
}

func serveAll(c fiber.Ctx, handlers []fiber.Handler) error {
	r := &allRun{handlers: handlers}
	r.wrap(c, r)
	return handlers[0](r)
}

// Next runs the handler after the one that called c.Next(). If that was the last one, it runs what comes after the
// group.
func (r *allRun) Next() error {
	if r.givenUp() {
		return errGivenUp
	}
	if r.index == len(r.handlers)-1 {
		return r.Ctx.Next()
	}
	r.index++
	defer r.back()
	return r.handlers[r.index](r)
}

// back returns to the handler that called c.Next(), which may call it again.
func (r *allRun) back() {
	if !r.givenUp() {
		r.index--
	}
}

// anyRun is a run of Any for a request, and the context that its handlers get.
type anyRun struct {
	member
	passed bool // whether a handler let the request through
}

func serveAny(c fiber.Ctx, handlers []fiber.Handler) error {
	r, s := new(anyRun), acquireRefusals()
	r.wrap(c, r)
	defer s.release()

	s.before.take(c)
	if c.RequestCtx().Response.IsBodyStream() {
		// fasthttp cannot set the stream aside, so after a refusal the next handler gets a response without a body.
		filestream.DropBodyFields(&s.before.resp.Header)
	}
	last := len(handlers) - 1
	for _, handler := range handlers[:last] {
		err := handler(r)
		if r.settled() || !s.undo(r, err) {
			return err
		}
	}
	err := handlers[last](r)
	if r.settled() {
		return err
	}
	return s.answer(r, err)
}

// Next lets the request through.
func (r *anyRun) Next() error {
	if r.givenUp() {
		return errGivenUp
	}
	r.passed = true
	return r.Ctx.Next()
}

// settled reports whether the group ends with the handler that just returned: either it let the request through, or the
// request is already dealt with, so no other handler may let it through.
func (r *anyRun) settled() bool {
	// givenUp goes first, since a handler that still runs may be writing the other fields. If a handler restarted the
	// routing, the result of that is the answer.
	if r.givenUp() || r.passed || r.restarted || r.ended {
		return true
	}
	// The connection was closed or taken over, or a timeout answers.
	return answer.Of(false, r.RequestCtx()).Unsent() || r.timedOut()
}

// refusals is what Any knows about the handlers that refused a request. No handler can get hold of it, so it goes back
// into the pool with the group.
type refusals struct {
	before     snapshot                    // the request as it was before the first handler ran
	failure    *failure                    // the answer of the last handler that failed, nil for none
	challenges [len(challengeFields)]lines // the challenges of the handlers, for each field
}

var refusalsPool sync.Pool

func acquireRefusals() *refusals {
	if s, ok := refusalsPool.Get().(*refusals); ok {
		return s
	}
	return new(refusals)
}

func (s *refusals) release() {
	s.before.drop()
	s.failure = nil
	for i := range s.challenges {
		s.challenges[i] = s.challenges[i][:0]
	}
	refusalsPool.Put(s)
}

// undo takes back what a handler of r changed before it refused the request with err, so the next handler finds the
// request as the first one did. It returns false if the group ends here instead, see discard.
func (s *refusals) undo(r *anyRun, err error) bool {
	s.before.putCookiesBack(r.RequestCtx())
	resp := &r.RequestCtx().Response
	s.challenge(&resp.Header)
	if failed(resp, err) {
		s.failure = newFailure(err, r.Ctx, &s.before)
	}
	if !s.discard(r) {
		return false
	}
	s.before.restore(r.Ctx)
	return true
}

// discard drops the body of the answer of the handler that just returned, and has the io.Closer values that it stored
// closed when the request ends. Closing a body stream runs code of the handler, which can also store another value or
// abandon the context. In the latter case, discard returns false and leaves the rest alone.
func (s *refusals) discard(r *anyRun) bool {
	fctx := r.RequestCtx()
	stream := fctx.Response.IsBodyStream()
	fctx.Response.ResetBody()
	if stream && r.settled() {
		return false
	}
	s.before.closeAdded(fctx)
	return true
}

// answer prepares the answer to a request that every handler of r refused, the last one with err, and returns the
// error to go with it. The answer is that of the last handler, or of the last one that failed. It gets the challenges
// of all the handlers, since each one names credentials that may let the client in (RFC 9110 Section 11.6.1).
func (s *refusals) answer(r *anyRun, err error) error {
	resp := &r.RequestCtx().Response
	h := &resp.Header
	s.challenge(h)
	if s.failure != nil && !failed(resp, err) {
		s.before.putCookiesBack(r.RequestCtx())
		if !s.discard(r) {
			return err
		}
		s.failure.restore(r.Ctx)
		err = s.failure.err
	}
	for i, field := range challengeFields {
		if len(s.challenges[i]) == 0 {
			continue // h has none either, since its own would be here too
		}
		fieldname.Del(h, field, fieldname.Canonical(h))
		for _, line := range s.challenges[i] {
			h.AddBytesV(field, line)
		}
	}
	return err
}

// challengeFields are the fields that tell a client how to authenticate.
var challengeFields = [...]string{fiber.HeaderWWWAuthenticate, fiber.HeaderProxyAuthenticate}

// challenge adds the challenges in h, however their fields are spelled, to those of the handlers before, without
// duplicates.
func (s *refusals) challenge(h *fasthttp.ResponseHeader) {
	for name, line := range h.All() {
		for i, field := range challengeFields {
			if utils.EqualFold(utils.UnsafeString(name), field) {
				s.challenges[i].add(line)
			}
		}
	}
}

// lines are lines of a header field.
type lines [][]byte

// add appends a copy of line, unless the same line is there already. It reuses the memory of the lines of an earlier
// request.
func (l *lines) add(line []byte) {
	if slices.ContainsFunc(*l, func(other []byte) bool { return bytes.Equal(other, line) }) {
		return
	}
	n := len(*l)
	*l = slices.Grow(*l, 1)[:n+1]
	(*l)[n] = append((*l)[n][:0], line...)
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
