package combine

import (
	"errors"
	"io"
	"slices"

	"github.com/valyala/fasthttp"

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

// snapshot is what a handler can change of a request, as it was at some point.
type snapshot struct {
	settings any // of the Ctx, see nexthook.Ctx
	resp     fasthttp.Response
	locals   []local
	added    []local // scratch of restore
}

// take makes s hold what the request has now.
func (s *snapshot) take(fctx *fasthttp.RequestCtx, ctx nexthook.Ctx) {
	fctx.Response.CopyTo(&s.resp)
	s.resp.ImmediateHeaderFlush = fctx.Response.ImmediateHeaderFlush
	fctx.VisitUserValuesAll(func(key, value any) {
		s.locals = append(s.locals, local{key: key, value: value})
	})
	s.settings = ctx.Settings()
}

// restore puts what s holds back on the request.
func (s *snapshot) restore(fctx *fasthttp.RequestCtx, ctx nexthook.Ctx) {
	// Not CopyTo: it resets the response, which ends the request for a completion callback set on it.
	resp := &fctx.Response
	resp.ResetBody()
	if body := s.resp.Body(); len(body) > 0 {
		resp.SetBody(body)
	}
	s.resp.Header.CopyTo(&resp.Header)
	resp.SkipBody, resp.ImmediateHeaderFlush = s.resp.SkipBody, s.resp.ImmediateHeaderFlush
	ctx.RestoreSettings(s.settings)

	// Collected before they are removed: a walk over the values must not change them.
	fctx.VisitUserValuesAll(func(key, value any) {
		if restores(key) && !s.holds(key) {
			s.added = append(s.added, local{key: key, value: value})
		}
	})
	for _, l := range s.added {
		fctx.RemoveUserValue(l.key)
		if value, ok := l.value.(io.Closer); ok {
			closeLater(fctx, value)
		}
	}
	clear(s.added)
	s.added = s.added[:0]
	for _, l := range s.locals {
		if restores(l.key) {
			fctx.SetUserValue(l.key, l.value)
		}
	}
}

// holds reports whether s holds a value under key, which restores accepts.
func (s *snapshot) holds(key any) bool {
	for i := range s.locals {
		if s.locals[i].key == key {
			return true
		}
	}
	return false
}

// drop lets go of what s holds, for the next request to use s.
func (s *snapshot) drop() {
	clear(s.locals)
	s.locals = s.locals[:0]
	s.settings = nil
	s.resp.Reset()
}

// maxFailureBody is the longest body stream that is kept of a failure. An error page is shorter.
const maxFailureBody = 64 * 1024

// failure is the answer of a handler that failed, kept while the handlers after it run.
type failure struct {
	err error
	snapshot
}

// newFailure returns the answer the request holds now, along with err. before is the request ahead of the handler.
func newFailure(err error, fctx *fasthttp.RequestCtx, ctx nexthook.Ctx, before *snapshot) *failure {
	f := &failure{err: err}
	f.take(fctx, ctx)
	// The values the handler added describe its answer to the middleware outside the group, but for those that restore
	// has closed when the request ends: fasthttp would close them a second time.
	f.locals = slices.DeleteFunc(f.locals, func(l local) bool {
		_, closes := l.value.(io.Closer)
		return closes && restores(l.key) && !before.holds(l.key)
	})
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

// removed holds them. It is one of them itself for an outer group that undoes a refusal in turn.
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
