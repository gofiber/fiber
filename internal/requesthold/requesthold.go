// Package requesthold keeps the fasthttp.RequestCtx of a request out of reuse for as long as the net/http
// handler adapted for it runs.
//
// fasthttpadaptor builds the *http.Request out of views of the buffers of the RequestCtx (method, URL, host,
// every header key and value, the body) and gives it a context that reads the user values of the RequestCtx and
// answers fasthttpadaptor.RequestCtxKey with the RequestCtx until the request is hijacked. It runs the handler in
// a goroutine, and once the handler flushes the response it returns, without waiting for the handler.
// When the client leaves, the server closes the response stream, takes the RequestCtx back and the next
// request overwrites its buffers while the handler still runs: its r.Header.Get, r.URL.Path, r.Host,
// r.Method, the strings it read earlier and r.Context().Value then answer for another request. A net/http
// server never does that to a handler. The adaptor is in fasthttp and cannot be changed from here.
//
// The handler returned by NewFastHTTPHandler registers a hold in the user values of the RequestCtx. fasthttp
// closes the user values of a request when it resets it for the next one, which happens after the
// response was written and before the buffers are reused, and the hold's Close waits for the handler.
// A handler that returns before the adaptor does, which is nearly all of them, leaves nothing to wait for.
// When the handler hijacks the connection, the adaptor moves the io.Closer values of the request, the hold among
// them, to the handler's context and closes them once the handler returns. The adaptor returns on hijack,
// so we put the hold back on the request before the server can reset it (see NewFastHTTPHandler).
//
// The hold covers the call of the handler. A goroutine the handler leaves running after it returned, such as the
// one http.TimeoutHandler runs the wrapped handler in once it has answered 503, is not waited for: it reads a
// RequestCtx that may already serve the next request, as it did before the hold.
//
// The handler's request does not have the adaptor's context either, but a Context: the user values of the
// request as they were when the handler started, then the values of c.Context(), which the caller hands over with
// Offer together with the path values and the pattern of the route.
package requesthold

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

type holdKey struct{}

// hold counts the net/http handler of one request that is still running.
type hold struct {
	// resp is the response whose stream Close ends: nil once a hijack left it unwritten, and while the hold is pooled.
	resp    atomic.Pointer[fasthttp.Response]
	wg      sync.WaitGroup
	running atomic.Int32
}

func acquire() *hold {
	if hd, ok := holds.Get().(*hold); ok {
		return hd
	}
	return new(hold)
}

var holds sync.Pool

// Close ends the response stream, so that a handler blocked on a write returns, and waits for the handler.
// fasthttp calls it when it resets the request, after it wrote the response, and fasthttpadaptor once the handler of
// a hijacked request returned (see NewFastHTTPHandler).
func (h *hold) Close() error {
	if resp := h.resp.Load(); resp != nil {
		_ = resp.CloseBodyStream() //nolint:errcheck // nothing to do with it: the response is done
	}
	h.wg.Wait()
	return nil
}

// first stores hd on ctx as its first user value. fasthttp closes and clears the user values of a request in
// order when it resets it, so a value stored ahead of the hold would be closed while the handler still holds
// it (its request context holds the same values, see Context), and only those after it are kept until it
// returns: the ones stored before, such as the user context adaptor.HTTPHandlerWithContext stores for the
// handler to read, are moved behind it.
func first(ctx *fasthttp.RequestCtx, hd *hold) {
	hd.resp.Store(&ctx.Response)
	ctx.SetUserValue(holdKey{}, hd)
	var key, value any
	ctx.VisitUserValuesAll(func(k, v any) {
		if key == nil {
			key, value = k, v
		}
	})
	if _, isHold := key.(holdKey); !isHold && key != nil {
		// Remove moves the last value, the hold, into the slot of the removed one.
		ctx.RemoveUserValue(key)
		ctx.SetUserValue(key, value)
	}
}

// NewFastHTTPHandler is fasthttpadaptor.NewFastHTTPHandler(h) that does not let the RequestCtx be reused
// while h still runs, hands h the lines of a repeated header in the order they were received, and gives h's
// request the context, the path values and the pattern Offer left for it (see Context). A panic of h that
// has not flushed is answered for with an error the offer's Failure returns, rather than going on, and one of
// an h that hijacked the connection ends with h (see Context.recordPanic).
func NewFastHTTPHandler(h http.Handler) fasthttp.RequestHandler {
	adapted := fasthttpadaptor.NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// fasthttpadaptor answers RequestCtxKey with the RequestCtx until the request is hijacked.
		ctx, ok := r.Context().Value(fasthttpadaptor.RequestCtxKey).(*fasthttp.RequestCtx)
		if !ok {
			h.ServeHTTP(w, r)
			return
		}
		hd, held := ctx.UserValue(holdKey{}).(*hold)
		if held {
			hd.wg.Add(1)
			hd.running.Add(1)
			defer func() {
				hd.running.Add(-1)
				hd.wg.Done()
			}()
		}
		// r.Header was filled from the store, where a removed line leaves the last one in its slot.
		fieldname.OrderValues(fieldname.Received(&ctx.Request), r.Header)
		hc := handOver(ctx, r)
		hc.writer.ResponseWriter = w
		hc.writer.hd = hd
		defer func() { hc.recordPanic(recover()) }()
		h.ServeHTTP(&hc.writer, r)
	}))
	return func(ctx *fasthttp.RequestCtx) {
		// What the caller offered, which the handler's goroutine takes, and where its panic is answered for.
		hc, offered := ctx.UserValue(handoffKey{}).(*Context)
		hd, registered := ctx.UserValue(holdKey{}).(*hold)
		if !registered {
			hd = acquire()
			first(ctx, hd)
		}
		defer func() {
			if ctx.Hijacked() && ctx.HijackNoResponse() {
				// The adaptor moved the hold to the handler's context. Restore it before reset.
				// A stream here belongs to an earlier handler: this one cannot hijack after
				// flushing. No response will be sent, so unblock any writer on that stream.
				hd.resp.Store(nil)
				ctx.SetUserValue(holdKey{}, hd)
				_ = ctx.Response.CloseBodyStream() //nolint:errcheck // the connection was hijacked
				return
			}
			// A stream or an earlier adaptation can still have a running handler.
			if registered || ctx.Response.IsBodyStream() {
				return
			}
			ctx.RemoveUserValue(holdKey{})
			hd.resp.Store(nil)
			holds.Put(hd)
		}()
		if offered {
			defer func() { hc.contain(recover()) }()
		}
		adapted(ctx)
	}
}

// watchedWriter records successful hijacks for panic handling. Forward the optional
// methods directly so http.ResponseController cannot bypass Hijack through Unwrap.
type watchedWriter struct {
	http.ResponseWriter
	hd       *hold
	hijacked atomic.Bool
}

// Flush starts streaming. fasthttpadaptor rejects Hijack after Flush.
func (w *watchedWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack records the takeover only if the adaptor handed over the connection.
func (w *watchedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	conn, rw, err := hijacker.Hijack()
	if err == nil {
		// The adaptor can close the detached hold as soon as the handler returns,
		// even before the server goroutine has seen the hijack. Leave the response alone.
		if w.hd != nil {
			w.hd.resp.Store(nil)
		}
		w.hijacked.Store(true)
	}
	return conn, rw, err //nolint:wrapcheck // the adaptor's own, which a handler compares with http.ErrHijacked
}

// SetReadDeadline sets the read deadline as fasthttpadaptor's writer does, for http.ResponseController.
func (w *watchedWriter) SetReadDeadline(deadline time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(deadline) //nolint:wrapcheck // as the adaptor's
}

// SetWriteDeadline sets the write deadline as fasthttpadaptor's writer does, for http.ResponseController.
func (w *watchedWriter) SetWriteDeadline(deadline time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline) //nolint:wrapcheck // as the adaptor's
}

// Rebind points the hold on ctx, if any, at resp, the response that took over its body stream, so that the stream
// is closed by resp alone.
func Rebind(ctx *fasthttp.RequestCtx, resp *fasthttp.Response) {
	if hd, ok := ctx.UserValue(holdKey{}).(*hold); ok {
		hd.resp.Store(resp)
	}
}

// Pending reports whether the net/http handler of the request on ctx still runs. A caller that owns ctx must not
// reuse it then. Its Reset of the request waits for the handler before it closes any other value of the request, so
// a caller that cannot wait leaves that Reset to a goroutine.
func Pending(ctx *fasthttp.RequestCtx) bool {
	hd, ok := ctx.UserValue(holdKey{}).(*hold)
	return ok && hd.running.Load() > 0
}
