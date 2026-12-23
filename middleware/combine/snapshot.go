package combine

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/contextvalue"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/nexthook"
)

// local is a user value of a request, which is where its Locals and the context of c.Context() are.
type local struct {
	key, value any
}

// keeper is implemented by the key of a user value that restore leaves as it is, since the value says what is still so
// once the handler that stored it refused the request: that a goroutine it started still runs, for one.
type keeper interface {
	CombineKeeps()
}

// restores reports whether restore changes the user value under key. A value under a key that cannot be found again
// can be neither read nor taken off the request.
func restores(key any) bool {
	_, kept := key.(keeper)
	return !kept && contextvalue.IsKey(key)
}

// ownsContext reports whether c is a custom Ctx, which may keep the context of c.Context() elsewhere than among the
// user values, such as in a field of its own.
func ownsContext(c fiber.Ctx) bool {
	_, isDefault := c.(*fiber.DefaultCtx)
	return !isDefault
}

// snapshot is what a handler can change of a request, as it was at some point.
type snapshot struct {
	settings any             // of the Ctx, see nexthook.Ctx
	context  context.Context //nolint:containedctx // of c.Context(), see ownsContext
	resp     fasthttp.Response
	locals   []local
	added    []local // scratch of discard and restore
}

// take makes s hold what the request of c has now.
func (s *snapshot) take(c fiber.Ctx, ctx nexthook.Ctx) {
	fctx := c.RequestCtx()
	fctx.Response.CopyTo(&s.resp)
	s.resp.ImmediateHeaderFlush = fctx.Response.ImmediateHeaderFlush
	fctx.VisitUserValuesAll(func(key, value any) {
		s.locals = append(s.locals, local{key: key, value: value})
	})
	s.settings = ctx.Settings()
	if ownsContext(c) {
		s.context = c.Context()
	}
}

// restore puts what s holds back on the request of c.
func (s *snapshot) restore(c fiber.Ctx, ctx nexthook.Ctx) {
	fctx := c.RequestCtx()
	// Not CopyTo: it resets the response, which ends the request for a completion callback set on it.
	resp := &fctx.Response
	resp.ResetBody()
	if body := s.resp.Body(); len(body) > 0 {
		resp.SetBody(body)
	}
	s.resp.Header.CopyTo(&resp.Header)
	resp.SkipBody, resp.ImmediateHeaderFlush = s.resp.SkipBody, s.resp.ImmediateHeaderFlush
	ctx.RestoreSettings(s.settings)
	if ownsContext(c) { // before the user values, for a Ctx that keeps it there after all
		c.SetContext(s.context)
	}

	s.each(fctx, func(l local) bool { return restores(l.key) && s.index(l.key) < 0 }, func(l local) {
		fctx.RemoveUserValue(l.key)
	})
	for _, l := range s.locals {
		if restores(l.key) {
			fctx.SetUserValue(l.key, l.value)
		}
	}
}

// discard has the io.Closer values that a handler stored since s was taken closed when the request ends, as fasthttp
// closes those it still finds then. The caller goes on to take them off the request.
func (s *snapshot) discard(fctx *fasthttp.RequestCtx) {
	s.each(fctx, s.discards, func(l local) {
		if value, ok := l.value.(io.Closer); ok {
			closeLater(fctx, value)
		}
	})
}

// discards reports whether discard closes l, a value the request has now. It leaves out one that took the place of
// another io.Closer: it may close that one in turn, as the entry of a list that goes back to a pool does, and fasthttp
// closes that one too once it is back on the request.
func (s *snapshot) discards(l local) bool {
	if _, closes := l.value.(io.Closer); !closes || !restores(l.key) {
		return false
	}
	i := s.index(l.key)
	if i < 0 {
		return true
	}
	_, replaced := s.locals[i].value.(io.Closer)
	return !replaced
}

// each calls do with the user values of fctx that match, which do may change: a walk over them must not.
func (s *snapshot) each(fctx *fasthttp.RequestCtx, match func(local) bool, do func(local)) {
	fctx.VisitUserValuesAll(func(key, value any) {
		if l := (local{key: key, value: value}); match(l) {
			s.added = append(s.added, l)
		}
	})
	for _, l := range s.added {
		do(l)
	}
	clear(s.added)
	s.added = s.added[:0]
}

// index returns where in s.locals the value under key is, -1 for none. restores accepts key.
func (s *snapshot) index(key any) int {
	return slices.IndexFunc(s.locals, func(l local) bool { return l.key == key })
}

// drop lets go of what s holds, for the next request to use s.
func (s *snapshot) drop() {
	clear(s.locals)
	s.locals = s.locals[:0]
	s.settings, s.context = nil, nil
	s.resp.Reset()
}

// maxFailureBody is the longest body stream that is kept of a failure. An error page is shorter.
const maxFailureBody = 64 * 1024

// failure is the answer of a handler that failed, kept while the handlers after it run.
type failure struct {
	err error
	snapshot
}

// newFailure returns the answer the request of c holds now, along with err. before is the request ahead of the handler.
func newFailure(err error, c fiber.Ctx, ctx nexthook.Ctx, before *snapshot) *failure {
	f, fctx := &failure{err: err}, c.RequestCtx()
	f.take(c, ctx)
	// The values the handler stored describe its answer to the middleware outside the group, but for those that discard
	// has closed when the request ends: fasthttp would close them a second time.
	locals := f.locals[:0]
	for _, l := range f.locals {
		if before.discards(l) {
			i := before.index(l.key)
			if i < 0 {
				continue
			}
			l.value = before.locals[i].value
		}
		locals = append(locals, l)
	}
	f.locals = locals
	if stream := fctx.Response.BodyStream(); stream != nil {
		f.buffer(stream, fctx.Response.Header.ContentLength())
	}
	return f
}

// buffer reads the body stream of the answer into memory, since fasthttp has no way to set one aside. A stream that is
// long, or that does not say how long it is and so may go on for as long as the client reads it, is left out, and the
// answer has no content.
func (f *failure) buffer(stream io.Reader, length int) {
	if length >= 0 && length <= maxFailureBody {
		body := make([]byte, length)
		if _, err := io.ReadFull(stream, body); err == nil {
			f.resp.SetBodyRaw(body)
			return
		}
	}
	filestream.DropBodyFields(&f.resp.Header)
}

// removedKey is the user value closeLater keeps the values under that restore took off the request.
type removedKey struct{}

// CombineKeeps leaves them to one owner, also when an outer group undoes a refusal in turn.
func (removedKey) CombineKeeps() {}

// removed holds them.
type removed struct {
	values []io.Closer
}

// closeLater has value closed when the request ends, as fasthttp closes the user values that can be. Until then the
// handler that stored it may have left it in use.
func closeLater(fctx *fasthttp.RequestCtx, value io.Closer) {
	r, ok := fctx.UserValue(removedKey{}).(*removed)
	if !ok {
		r = new(removed)
		fctx.SetUserValue(removedKey{}, r)
	}
	r.values = append(r.values, value)
}

// Close closes them. fasthttp calls it when it resets the request.
func (r *removed) Close() error {
	var err error
	for _, value := range r.values {
		err = errors.Join(err, value.Close())
	}
	return err
}

// CtxCopyOmits leaves them out of a copy of the request (see fiber.CopyCtx), which closes none of its Locals.
func (*removed) CtxCopyOmits() bool { return true }
