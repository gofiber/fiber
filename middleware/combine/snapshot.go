package combine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/contextvalue"
	"github.com/gofiber/fiber/v3/internal/cookielayer"
	"github.com/gofiber/fiber/v3/internal/ctxsettings"
	"github.com/gofiber/fiber/v3/internal/filecompress"
	"github.com/gofiber/fiber/v3/internal/filestream"
	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// local is a user value of a request. The Locals and the context of c.Context() are stored as user values.
type local struct {
	key, value any
}

// is reports whether l and other are the same value under the same key.
func (l local) is(other local) bool {
	return contextvalue.Same(l.key, other.key) && contextvalue.Same(l.value, other.value)
}

// keeper is implemented by the keys of user values that restore leaves alone. What such a value says is still true
// after the handler that stored it refused the request, for example that a goroutine it started is still running.
type keeper interface {
	CombineKeeps()
}

// restores reports whether restore changes the user value under key. If a key cannot be looked up again, its value can
// be neither read nor removed.
func restores(key any) bool {
	_, kept := key.(keeper)
	return !kept && contextvalue.IsKey(key)
}

// ownsContext reports whether c is a custom Ctx, which may keep the context of c.Context() outside the user values,
// such as in a field.
func ownsContext(c fiber.Ctx) bool {
	_, isDefault := c.(*fiber.DefaultCtx)
	return !isDefault
}

// snapshot records everything on a request that Any undoes when a handler refuses it.
type snapshot struct {
	settings any                // of the Ctx, see ctxsettings
	context  context.Context    //nolint:containedctx // of c.Context(), see ownsContext
	layers   *cookielayer.State // of the encryption that is off the cookies of the request
	resp     fasthttp.Response
	locals   []local
	added    []local // scratch space for closeAdded and restore
}

// take records the current state of the request of c.
func (s *snapshot) take(c fiber.Ctx) {
	fctx := c.RequestCtx()
	resp := &fctx.Response
	resp.Header.CopyTo(&s.resp.Header) // Response.CopyTo does more than restore needs
	s.resp.SkipBody, s.resp.ImmediateHeaderFlush = resp.SkipBody, resp.ImmediateHeaderFlush
	if !resp.IsBodyStream() && len(resp.Body()) > 0 {
		s.resp.SetBody(resp.Body())
	}
	fctx.VisitUserValuesAll(func(key, value any) {
		s.locals = append(s.locals, local{key: key, value: value})
	})
	s.settings, s.layers = ctxsettings.Save(c), cookielayer.Of(fctx)
	if ownsContext(c) {
		s.context = c.Context()
	}
}

// restore puts the request of c back into the state that s recorded, after closeAdded.
func (s *snapshot) restore(c fiber.Ctx) {
	fctx := c.RequestCtx()
	// CopyTo would reset the response, which a completion callback set on it takes for the end of the request.
	resp := &fctx.Response
	if body := s.resp.Body(); len(body) > 0 {
		resp.SetBody(body)
	}
	s.resp.Header.CopyTo(&resp.Header)
	resp.SkipBody, resp.ImmediateHeaderFlush = s.resp.SkipBody, s.resp.ImmediateHeaderFlush
	ctxsettings.Restore(c, s.settings)
	if ownsContext(c) { // before the user values, in case the Ctx keeps it there after all
		c.SetContext(s.context)
	}

	unchanged := s.each(fctx, func(l local) bool { return restores(l.key) && s.index(l.key) < 0 }, func(l local) {
		fctx.RemoveUserValue(l.key)
	})
	if unchanged { // as usual, since a handler that refuses a request has little reason to store something
		return
	}
	for _, l := range s.locals {
		if restores(l.key) {
			fctx.SetUserValue(l.key, l.value)
		}
	}
}

// putCookiesBack puts back the layers of encryption that an encryptcookie has taken off the cookies of the request since s
// was taken. This goes before restore, and before the answer of a failure is kept, as that holds the State of cookielayer.
func (s *snapshot) putCookiesBack(fctx *fasthttp.RequestCtx) {
	if layers := cookielayer.Of(fctx); layers != nil && layers != s.layers {
		cookielayer.BeginAgain(fctx)
	}
}

// closeAdded makes sure that the io.Closer values a handler stored since s was taken are closed when the request ends.
// fasthttp only closes the ones that are still on the request by then, and the caller is about to remove these. Those that a net/http
// middleware has in its context are not the request's to close.
func (s *snapshot) closeAdded(fctx *fasthttp.RequestCtx) {
	s.each(fctx, s.closes, func(l local) {
		if value, ok := l.value.(io.Closer); ok && !requesthold.IsLent(fctx, l.key, l.value) {
			closeLater(fctx, value)
		}
	})
}

// closes reports whether closeAdded closes l, a value that is on the request now. It does not if l replaced another
// io.Closer. Closing l may close the replaced one as well, as it does with the list of session IDs that the session
// stores keep. fasthttp would then close that one a second time, since restore puts it back on the request.
func (s *snapshot) closes(l local) bool {
	if _, ok := l.value.(io.Closer); !ok || !restores(l.key) {
		return false
	}
	i := s.index(l.key)
	if i < 0 {
		return true
	}
	_, replaced := s.locals[i].value.(io.Closer)
	return !replaced
}

// each calls do with every user value of fctx that matches, except for those that are still as s recorded them. It
// reports whether that is all of the recorded ones. It collects the values first, since do may change them, which is
// not allowed while walking over them.
func (s *snapshot) each(fctx *fasthttp.RequestCtx, match func(local) bool, do func(local)) bool {
	i, unchanged := 0, 0
	fctx.VisitUserValuesAll(func(key, value any) {
		l := local{key: key, value: value}
		// The user values keep their order, unless one is removed.
		if i < len(s.locals) && s.locals[i].is(l) {
			unchanged++
		} else if match(l) {
			s.added = append(s.added, l)
		}
		i++
	})
	for _, l := range s.added {
		do(l)
	}
	clear(s.added)
	s.added = s.added[:0]
	return unchanged == len(s.locals)
}

// index returns the position in s.locals of the value under key, or -1. The key has to be one that restores accepts.
func (s *snapshot) index(key any) int {
	return slices.IndexFunc(s.locals, func(l local) bool { return l.key == key })
}

// drop clears s, so that another request can use it.
func (s *snapshot) drop() {
	clear(s.locals)
	s.locals = s.locals[:0]
	s.settings, s.context, s.layers = nil, nil, nil
	s.resp.ResetBody() // take overwrites the rest
}

// maxFailureBody is the longest body stream that is kept from a failure. Error pages are shorter than that.
const maxFailureBody = 64 * 1024

// failure is the answer of a handler that failed, kept while the handlers after it run.
type failure struct {
	err error
	snapshot
}

// newFailure records the answer that is on the request of c, along with err. before is the request as it was before the
// handler ran.
func newFailure(err error, c fiber.Ctx, before *snapshot) *failure {
	f, fctx := &failure{err: err}, c.RequestCtx()
	f.take(c)
	// Keep the values that the handler stored, since they describe its answer to the middleware outside the group.
	// Leave out those that closeAdded closes, or fasthttp would close them a second time.
	locals := f.locals[:0]
	for _, l := range f.locals {
		if before.closes(l) {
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

// buffer reads the body stream of the answer into memory, since fasthttp cannot set one aside. The answer is left
// without a body if the stream is too long, does not declare its length, or could make the next handler wait.
func (f *failure) buffer(stream io.Reader, length int) {
	if length >= 0 && length <= maxFailureBody && atHand(bodystream.Sent(stream)) {
		body := make([]byte, length)
		if _, err := io.ReadFull(stream, body); err == nil {
			f.resp.SetBodyRaw(body)
			return
		}
	}
	filestream.DropBodyFields(&f.resp.Header)
}

// atHand reports whether stream is known to read from memory or from a file of c.SendFile(). Any other one may have to
// wait for whoever writes to it, even an *os.File, which can be the end of a pipe.
func atHand(stream io.Reader) bool {
	switch stream.(type) {
	case *bytes.Reader, *strings.Reader, *bytes.Buffer, interface{ UpdateByteRange(start, end int) error }:
		return true
	default:
		return filecompress.SendsCopy(stream)
	}
}

// removedKey is the key under which closeLater keeps the values that restore removes from the request.
type removedKey struct{}

// CombineKeeps leaves the values where they are when an outer group undoes a refusal too, so they have a single owner.
func (removedKey) CombineKeeps() {}

// removed holds the values that restore removed from the request, each one once.
type removed struct {
	fctx   *fasthttp.RequestCtx
	values []io.Closer
}

// closeLater closes value when the request ends, as fasthttp does with user values that are an io.Closer. The handler
// that stored it may have left it in use until then.
func closeLater(fctx *fasthttp.RequestCtx, value io.Closer) {
	r, ok := fctx.UserValue(removedKey{}).(*removed)
	if !ok {
		r = &removed{fctx: fctx}
		r.store()
	}
	r.drop(value)
	r.values = append(r.values, value)
}

// store puts r on the request, in front of the other user values. fasthttp closes them in order and clears each one
// after that, so Close would not see that a value in front of r was closed already. Only the closer that restore leaves
// alone stays in front: it waits for a net/http handler, which may still use the values behind it.
func (r *removed) store() {
	var first *local
	r.fctx.VisitUserValuesAll(func(key, value any) {
		_, kept := key.(keeper)
		_, closes := value.(io.Closer)
		if first == nil && (!kept || !closes) {
			first = &local{key: key, value: value}
		}
	})
	r.fctx.SetUserValue(removedKey{}, r)
	if first != nil && contextvalue.IsKey(first.key) {
		r.fctx.RemoveUserValue(first.key) // the last value, which is r, takes its place
		r.fctx.SetUserValue(first.key, first.value)
	}
}

// drop takes value out again if it is there.
func (r *removed) drop(value any) {
	r.values = slices.DeleteFunc(r.values, func(other io.Closer) bool { return contextvalue.Same(other, value) })
}

// Close closes the values, except for the ones that a later handler stored again. fasthttp closes those itself. It
// calls Close when it resets the request.
func (r *removed) Close() error {
	r.fctx.VisitUserValuesAll(func(_, value any) { r.drop(value) })
	var err error
	for _, value := range r.values {
		err = errors.Join(err, value.Close())
	}
	return err
}

// CtxCopyOmits leaves the values out of a copy of the request (see fiber.CopyCtx), which does not close its Locals.
func (*removed) CtxCopyOmits() bool { return true }
