// Package requesthold keeps the fasthttp.RequestCtx of a request out of reuse for as long as the net/http
// handler adapted for it runs.
//
// fasthttpadaptor runs the handler in a goroutine, and once the handler flushes the response it returns, without waiting
// for the handler. When the client leaves, the server closes the response stream, takes the RequestCtx back and the next
// request overwrites its buffers while the handler still runs. The *http.Request is made for that: its strings are
// copies, and its body is one from the flush on. What the Fiber handlers left in c.Locals is not: a string of theirs,
// such as one c.Get returned, is a view of those buffers and would read as a part of another request, and an io.Closer
// would be closed under the handler. A net/http server never does that to a handler. The adaptor is in fasthttp and
// cannot be changed from here.
//
// The handler returned by NewFastHTTPHandler registers a hold in the user values of the RequestCtx. fasthttp
// closes the user values of a request when it resets it for the next one, which happens after the
// response was written and before the buffers are reused, and the hold's Close waits for the handler.
// A handler that returns before the adaptor does, which is nearly all of them, leaves nothing to wait for.
//
// On a hijack, fasthttpadaptor takes the io.Closer values off the RequestCtx, the hold among them, and closes them
// once the handler returns. NewFastHTTPHandler puts the hold back on the RequestCtx before the server can reset it,
// so a handler that hijacked the connection is waited for as well.
//
// The hold covers the call of the handler. A goroutine the handler leaves running after it returned, such as the
// one http.TimeoutHandler runs the wrapped handler in once it has answered 503, is not waited for: its read of the
// body fails, and a view it reads out of c.Locals may be a part of the next request by then.
//
// The handler's request does not have fasthttpadaptor's context either, but a Context: the user values of the
// request as they were when the handler started, then the values of c.Context(), which the caller hands over with
// Offer together with the path values and the pattern of the route. It ends when the handler returns, or before that
// once the handler flushed a response without a body (see NewFastHTTPHandler).
package requesthold

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/byterange"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

const (
	// maxHeld is how much of a response body is held in memory until the handler returns. A larger one is streamed, as
	// if the handler had flushed it there. Its length is not known then, which is what some middleware need to work on
	// a stream, so it is a size few responses have.
	maxHeld = 1 << 20
	// maxHeldDeclared is maxHeld for a response whose length the handler declared, which the stream keeps.
	maxHeldDeclared = 64 << 10
)

// Whole is how much of the response body a middleware needs in memory, to store it or to make a tag of it. A net/http
// handler behind one that asked for it has no response of that size streamed.
type Whole int64

// Everything is the Whole of a middleware that needs a response of any size.
var Everything Whole = math.MaxInt64

type wholeKey struct{}

// Ask asks for w of the response to ctx. The most that is asked for counts.
func (w *Whole) Ask(ctx *fasthttp.RequestCtx) {
	if wholeOf(ctx) < *w {
		wiretarget.SetBeforeAnswer(ctx, wholeKey{}, w)
	}
}

// wholeOf returns what was asked for of the response to ctx.
func wholeOf(ctx *fasthttp.RequestCtx) Whole {
	w, ok := ctx.UserValue(wholeKey{}).(*Whole)
	if !ok {
		return 0
	}
	return *w
}

// goOnKey is the user value that tells whether a shutdown is not to stop a net/http handler either, see GoOn and Finish.
type goOnKey struct{}

// GoOn has a net/http handler of ctx go on after its client has left over HTTP/2, as over HTTP/1.1, for a middleware that
// stores the response or counts the request by it. One that was stopped answers with an error, or with half a response.
func GoOn(ctx *fasthttp.RequestCtx) {
	if ClientLeft(ctx) != nil && ctx.UserValue(goOnKey{}) == nil {
		wiretarget.SetBeforeAnswer(ctx, goOnKey{}, false)
	}
}

// Finish has a net/http handler of ctx go on as GoOn does, and when the server shuts down, which waits for it as for a Fiber
// handler. It is for a middleware that has only this response to give to the retries of the request.
func Finish(ctx *fasthttp.RequestCtx) {
	wiretarget.SetBeforeAnswer(ctx, goOnKey{}, true)
}

// GoesOn reports whether GoOn or Finish was called for ctx, so that the response is needed once the client has left, too.
func GoesOn(ctx *fasthttp.RequestCtx) bool { return ctx.UserValue(goOnKey{}) != nil }

type stoppedKey struct{}

// Stopped reports whether a net/http handler of ctx was told to stop as the server shuts down, and may have answered with an
// error for that, or with the part it had until then.
func Stopped(ctx *fasthttp.RequestCtx) bool { return ctx.UserValue(stoppedKey{}) != nil }

type holdKey struct{}

// CombineKeeps makes middleware/combine leave the hold as it is, set or not, when it undoes the changes of a handler
// that refused the request. A net/http handler that flushed its refusal may still be running.
func (holdKey) CombineKeeps() {}

// hold counts the net/http handler of one request that is still running.
type hold struct {
	// resp is the response whose stream Close ends: nil once the handler hijacked the connection, and while the hold
	// is pooled. fasthttpadaptor closes a hijacked handler's hold on that handler's goroutine.
	resp atomic.Pointer[fasthttp.Response]
	// idle is broadcast under mu when running drops to 0. Not a WaitGroup: after a hijack a later handler of the
	// request joins while fasthttpadaptor's Close may still be waiting.
	idle    sync.Cond
	mu      sync.Mutex
	running atomic.Int32
}

func acquire() *hold {
	if hd, ok := holds.Get().(*hold); ok {
		return hd
	}
	hd := new(hold)
	hd.idle.L = &hd.mu
	return hd
}

var holds sync.Pool

// leave counts a handler out and wakes the Close calls that wait once none runs.
func (h *hold) leave() {
	if h.running.Add(-1) == 0 {
		h.mu.Lock()
		h.idle.Broadcast()
		h.mu.Unlock()
	}
}

// Close ends the response stream, so that a handler blocked on a write returns, and waits for the handler.
// fasthttp calls it when it resets the request, after it wrote the response, and fasthttpadaptor once the handler of
// a hijacked request returned (see NewFastHTTPHandler).
func (h *hold) Close() error {
	if resp := h.resp.Load(); resp != nil {
		_ = resp.CloseBodyStream() //nolint:errcheck // nothing to do with it: the response is done
	}
	h.mu.Lock()
	for h.running.Load() > 0 {
		h.idle.Wait()
	}
	h.mu.Unlock()
	return nil
}

// CtxCopyOmits leaves the hold out of a copy of the request (see fiber.CopyCtx): the request does not wait for a
// handler that runs on the copy.
func (*hold) CtxCopyOmits() bool { return true }

// hijacked lets go of the response once the handler took the connection over. fasthttpadaptor takes the io.Closer
// values off the RequestCtx on a hijack, the hold among them, and closes them on the handler's goroutine once the
// handler returned, which is also when the reset that waits for the hold put back on the RequestCtx goes on: the
// server may then already serve the next request of another connection on the RequestCtx, and Close would end the
// body stream of its response. A hijacked response has no stream of its own to end. It runs on the handler's
// goroutine before the handler is given the connection.
func (h *hold) hijacked() {
	h.resp.Store(nil)
}

// first stores hd on ctx as its first user value. fasthttp closes and clears the user values of a request in
// order when it resets it, so a value stored ahead of the hold would be closed while the handler still holds
// it (its request context holds the same values, see Context), and only those after it are kept until it
// returns: the ones stored before, such as the user context adaptor.HTTPHandlerWithContext stores for the
// handler to read, are moved behind it.
func first(ctx *fasthttp.RequestCtx, hd *hold) {
	hd.resp.Store(&ctx.Response)
	ctx.SetUserValue(holdKey{}, hd)
	at, _ := userValueAt(ctx, 0)
	moveLast(ctx, holdKey{}, 0)
	if at == (lentKey{}) {
		moveLast(ctx, lentKey{}, 1)
	}
}

// NewEndpointHandler is NewFastHTTPHandler for an h that answers the request itself, unlike a middleware, which may hand
// it on to a file server of Fiber's: h gets no Range that goes by a date which is no strong validator, see
// byterange.DateIsWeak.
func NewEndpointHandler(h http.Handler) fasthttp.RequestHandler {
	return NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if byterange.DateIsWeak(r.Context()) && byterange.IsDate(r.Header.Get("If-Range")) {
			r.Header.Del("Range")
			r.Header.Del("If-Range")
		}
		h.ServeHTTP(w, r)
	}))
}

// NewFastHTTPHandler is fasthttpadaptor.NewFastHTTPHandler(h) that does not let the RequestCtx be reused while h
// still runs, hands h the lines of a repeated header in the order they were received, and gives h's request the
// context, the path values and the pattern Offer left for it (see Context). The header h writes to holds what the
// Fiber handlers in front of it set on the response (see carriedHeader). A panic of h that has not flushed is
// answered for with an error the offer's Failure returns, rather than going on, and one of an h that hijacked the
// connection ends with h (see Context.recordPanic).
//
// Once an h flushed a response without a body, as to a HEAD request, its context ends and what it writes or flushes from
// then on fails. fasthttpadaptor has the server wait for h before it reads the next request of the connection, but drops
// the writes to a HEAD without an error, as net/http does, and cancels its own context alone, which h does not have: an
// h that streams would hold the connection for good.
func NewFastHTTPHandler(h http.Handler) fasthttp.RequestHandler {
	adapted := fasthttpadaptor.NewFastHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// fasthttpadaptor hands the RequestCtx over under RequestCtxKey in the request's context.
		ctx, ok := r.Context().Value(fasthttpadaptor.RequestCtxKey).(*fasthttp.RequestCtx)
		if !ok {
			h.ServeHTTP(w, r)
			return
		}
		hd, held := ctx.UserValue(holdKey{}).(*hold)
		if held {
			hd.running.Add(1)
			defer hd.leave()
		}
		fieldname.OrderValues(&ctx.Request, r.Header)
		hc := handOver(ctx, r)
		hc.writer.ResponseWriter = w
		hc.writer.ctx = ctx
		hc.writer.hold = hd
		hc.writer.whole, hc.writer.unsized = int64(wholeOf(ctx)), maxHeld
		_, hc.writer.isHTTP2 = ctx.Conn().(streamConn)
		hc.writer.isHead = ctx.IsHead()
		switch string(ctx.Request.Header.Protocol()) {
		case "HTTP/1.1":
		case "HTTP/2", "HTTP/3": // as httpbridge names them
			hc.writer.carried.hasBoth = !ctx.IsHead()
		default:
			hc.writer.unsized = math.MaxInt64 // the client reads no chunks
		}
		defer hc.Release()
		hc.writer.carried.carry(&ctx.Response.Header)
		defer func() {
			rec := recover()
			// After a hijack the connection is the handler's, and the RequestCtx may serve another request.
			if rec == nil && !hc.writer.tookOver() {
				hc.writer.ended.Store(true)
				if hc.writer.carried.returned(w.Header()) && hc.writer.isShort() {
					rec = http.ErrAbortHandler // which ends the stream with an error
				}
				hc.stopped = hc.own.Load() != nil && isClosed(hc.shutdown)
			}
			hc.recordPanic(rec)
		}()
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
		if offered {
			hc.writer.answered.Add(1)
		}
		defer func() {
			if offered {
				defer hc.writer.release()
			}
			if ctx.Hijacked() && ctx.HijackNoResponse() {
				// fasthttpadaptor took the hold off the RequestCtx with the connection, or ended the exchange without a
				// response. Put it back before the server can reset the request, so that the reset waits for the
				// handler. A stream here, of a handler adapted before the hijack or after it, is never sent: end it,
				// so that a handler blocked on a write to it returns.
				if offered && hc.aborted.Load() {
					answer.MarkDropped(ctx) // the client gets nothing, as after Drop
				}
				hd.resp.Store(nil)
				ctx.SetUserValue(holdKey{}, hd)
				if offered {
					if !hc.writer.tookOver() { // the client of a handler that still runs is gone
						hc.writer.bodiless.Store(true)
						hc.end()
					}
					hc.writer.release() // a handler that flushes waits for it, and the stream of a response without a body for the handler
				}
				_ = ctx.Response.CloseBodyStream() //nolint:errcheck // the connection is the handler's
				return
			}
			if offered && ctx.Response.IsBodyStream() && SendsNoBody(ctx) {
				hc.writer.bodiless.Store(true)
				hc.end()
			}
			// A streamed response leaves the handler running: the hold stays until fasthttp closes it. Otherwise the
			// handler returned before the adaptor did, or never started. A hold this call found registered belongs
			// to an earlier adaptation of the request, whose handler may still run whatever this one answered: only
			// the call that took the hold gives it back.
			if registered || ctx.Response.IsBodyStream() {
				return
			}
			ctx.SetUserValue(holdKey{}, nil) // the slot stays, see moveLast
			hd.resp.Store(nil)
			holds.Put(hd)
		}()
		if offered {
			defer func() { hc.contain(recover()) }()
		}
		inherited := ctx.Response.IsBodyStream()
		adapted(ctx)
		if offered {
			hc.writer.frame(ctx, inherited)
			if !hc.writer.carried.flushed && hc.stopped {
				wiretarget.SetBeforeAnswer(ctx, stoppedKey{}, true)
			}
		}
	}
}

// SendsNoBody reports whether the server sends the response on ctx without its body, as fasthttpadaptor asks when a
// handler flushes it.
func SendsNoBody(ctx *fasthttp.RequestCtx) bool {
	status := ctx.Response.StatusCode()
	return ctx.IsHead() || ctx.Response.SkipBody || status < fasthttp.StatusOK ||
		status == fasthttp.StatusNoContent || status == fasthttp.StatusNotModified
}

// watchedWriter is the writer a handler adapted by NewFastHTTPHandler is given: fasthttpadaptor's, which it records a
// hijack of. It has the optional methods of fasthttpadaptor's writer, and no Unwrap, so that the handler takes the
// connection over through its Hijack, whether it asserts http.Hijacker or asks http.ResponseController.
type watchedWriter struct {
	http.ResponseWriter
	next     http.Handler // what SetNext left for nextOf
	nextOf   *Middleware
	hold     *hold                // the hold of the request, nil when there is none
	ctx      *fasthttp.RequestCtx // the server may reuse it once the connection was hijacked or the handler has returned
	carried  carriedHeader        // the header the Fiber handlers in front left on the response
	answered sync.WaitGroup       // done once the adaptor returned and bodiless is set if it has to be, see release
	written  atomic.Int64         // how much of the body the handler wrote
	whole    int64                // how much of it a middleware in front needs at once, see Whole
	unsized  int64                // how much of it is held without a declared length, maxHeld if the client reads chunks
	hijacked atomic.Bool          // the handler took the connection over
	ended    atomic.Bool          // the handler returned or panicked: the response is no longer its to flush
	bodiless atomic.Bool          // the response was flushed and has no body: nothing the handler still writes is sent
	isHead   bool                 // the request is a HEAD
	isHTTP2  bool                 // the request came over HTTP/2, where no handler can have the connection
	released bool                 // release was called
}

// release lets a handler go on that has flushed. Only the goroutine that runs the adaptor calls it.
func (w *watchedWriter) release() {
	if !w.released {
		w.released = true
		w.answered.Done()
	}
}

// frame gives the response that the handler has returned or flushed the length that net/http would give it, and the trailer fields that
// fasthttpadaptor has dropped. inherited tells that the response had a body stream before, which stays if the handler wrote nothing.
func (w *watchedWriter) frame(ctx *fasthttp.RequestCtx, inherited bool) { //nolint:revive // flag-parameter: what the response was
	if ctx.Hijacked() {
		return // the handler may go on to write
	}
	resp, length := &ctx.Response, w.carried.length
	if w.carried.hasBoth && !resp.IsBodyStream() {
		w.carried.addTrailers()
	}
	if length > 0 && (resp.IsBodyStream() || w.carried.hasBoth) {
		resp.Header.SetContentLength(length) // which fasthttpadaptor leaves out, or was not told
	}
	switch {
	case resp.IsBodyStream() && w.whole > 0 && !w.carried.flushed && w.written.Load() >= int64(length) && (!inherited || w.written.Load() > 0):
		resp.Body() // makes it one: it is whole already, and a stream for the trailer fields alone, which follow a body too
	case resp.IsBodyStream():
	case ctx.IsHead():
		if body := resp.Body(); w.written.Load() > w.limit() {
			// A GET is streamed this. As a stream it has its length here too, unless a middleware encodes it.
			resp.SetBodyStream(bytes.NewReader(bytes.Clone(body)), len(body))
		}
	case len(resp.Body()) < length && !SendsNoBody(ctx):
		// The server would correct the length, and the client, or a middleware that stores the response, take the part
		// for the whole.
		resp.SetBodyStream(io.MultiReader(bytes.NewReader(bytes.Clone(resp.Body())), cutOff{}), length)
		resp.ImmediateHeaderFlush = true // fasthttp drops what it has not sent yet when a stream fails
	default:
	}
}

// cutOff ends a body stream that is not whole.
type cutOff struct{}

func (cutOff) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// tookOver reports whether the handler took the connection over, which is when fasthttpadaptor reads the RequestCtx
// for its panic with nothing to keep the server from having reused it. A handler that flushed cannot have: once its
// response is a stream, fasthttpadaptor's writer refuses the hijack. It is read on the handler's goroutine, and on that of the
// adaptor once fasthttpadaptor has let it go on.
func (w *watchedWriter) tookOver() bool {
	return w.hijacked.Load()
}

// Header returns the header the handler works on, which starts with what was set in front of it.
func (w *watchedWriter) Header() http.Header {
	return w.carried.header(w.ResponseWriter.Header())
}

// WriteHeader writes the status as fasthttpadaptor's writer does, which panics on an invalid one and ignores an
// interim one. A final one starts the response.
func (w *watchedWriter) WriteHeader(code int) {
	switch {
	case code < http.StatusContinue || code > 999:
	case code < http.StatusOK && code != http.StatusSwitchingProtocols:
		w.carried.interim.Store(true)
	default:
		w.carried.started(w.ResponseWriter.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write writes as fasthttpadaptor's writer does, which holds the body in memory until the handler flushes or returns,
// and flushes a body that outgrows maxHeld, or what a middleware in front needs. The first one starts the response. It
// fails once a response without a body was flushed.
func (w *watchedWriter) Write(p []byte) (int, error) {
	if w.bodiless.Load() {
		return 0, http.ErrBodyNotAllowed
	}
	w.carried.started(w.ResponseWriter.Header())
	held := w.limit()
	size := int64(len(p))
	before := w.written.Add(size) - size
	if w.isHead || before > held || size <= held-before {
		return w.ResponseWriter.Write(p) //nolint:wrapcheck // the adaptor's own
	}
	room := held - before // for the part of p that is still held; the rest is written to the stream
	n, err := w.ResponseWriter.Write(p[:room])
	if err != nil {
		return n, err //nolint:wrapcheck // the adaptor's own
	}
	w.Flush()
	if w.bodiless.Load() {
		return n, http.ErrBodyNotAllowed
	}
	rest, err := w.ResponseWriter.Write(p[room:])
	return n + rest, err //nolint:wrapcheck // the adaptor's own
}

// limit returns how much of the body is held in memory for a GET. All of it is for a HEAD: a stream would end where it
// starts, and a middleware that reads the body would send the length of that part.
func (w *watchedWriter) limit() int64 {
	switch length := int64(w.carried.length); {
	case length == 0:
		return max(w.unsized, w.whole)
	case length > w.whole:
		return maxHeldDeclared // the middleware that asked for w.whole has no use for a longer one
	default:
		return w.whole
	}
}

// isShort reports whether a handler that has flushed returned before it wrote the length that it declared.
func (w *watchedWriter) isShort() bool {
	w.answered.Wait() // for bodiless
	return !w.bodiless.Load() && w.written.Load() < int64(w.carried.length)
}

// errorFlusher is how fasthttpadaptor's writer is flushed.
type errorFlusher interface {
	FlushError() error
}

// Flush is FlushError for a handler that asserts http.Flusher, which has no way to tell of an error.
func (w *watchedWriter) Flush() {
	_ = w.FlushError() //nolint:errcheck // see above
}

// FlushError flushes as fasthttpadaptor's writer does, which streams the response from the first flush on. It fails once
// the server has given up the stream, as it does when the client left, or sent the response without a body;
// http.ResponseController hands the error on. Once the handler returned or panicked it does nothing: a first flush there
// races with the close of that writer, and then waits for a stream forever or starts one that never ends. That is asked
// after settle, which waits for a panic, a hijack or a return that came first.
func (w *watchedWriter) FlushError() error {
	if w.bodiless.Load() {
		return http.ErrBodyNotAllowed
	}
	flusher, ok := w.ResponseWriter.(errorFlusher)
	if !ok {
		return http.ErrNotSupported
	}
	if w.carried.settle(w.ResponseWriter.Header(), flusher) {
		w.answered.Wait() // so that the handler does not write ahead of bodiless; the adaptor returns on this flush
	}
	if w.ended.Load() {
		return nil
	}
	return flusher.FlushError() // the adaptor's own; does nothing more when that was the first flush
}

// Hijack hands the connection over as fasthttpadaptor's writer does, and records that it did. A hijack that fails is
// not recorded: the handler's panic is then answered for as that of one that never tried.
//
// The first hijack settles the response, which it leaves as it is: the server may reuse the RequestCtx from then on, so
// a goroutine of the handler that flushes must be done with the response before it, or not touch it at all. It is recorded
// ahead, since fasthttpadaptor lets the adaptor go on from within.
func (w *watchedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok || w.isHTTP2 {
		return nil, nil, http.ErrNotSupported
	}
	var conn net.Conn
	var rw *bufio.ReadWriter
	var err error
	first := false
	w.carried.settled.Do(func() {
		first = true
		if l := lentOf(w.ctx); l != nil {
			_ = l.Close() //nolint:errcheck // always nil. fasthttpadaptor closes what else is there once the handler has returned
		}
		w.hijacked.Store(true)
		if conn, rw, err = hijacker.Hijack(); err != nil {
			w.hijacked.Store(false)
		}
	})
	if !first {
		conn, rw, err = hijacker.Hijack() // refused: the handler flushed or hijacked before
	}
	if err == nil && w.hold != nil {
		w.hold.hijacked()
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

// Wait returns once no net/http handler of the request on ctx runs any more.
func Wait(ctx *fasthttp.RequestCtx) {
	if hd, ok := ctx.UserValue(holdKey{}).(*hold); ok {
		_ = hd.Close() //nolint:errcheck // always nil
	}
}

// Rebind points the hold on ctx, if any, at resp, the response that took over its body stream, so that the stream
// is closed by resp alone. A hold that a hijack emptied stays so: the handler's end, which closes it, has no stream to end.
func Rebind(ctx *fasthttp.RequestCtx, resp *fasthttp.Response) {
	if hd, ok := ctx.UserValue(holdKey{}).(*hold); ok {
		hd.resp.CompareAndSwap(&ctx.Response, resp)
	}
}

// runs marks, in place of a hold, a request that RunsOn was called for.
type runs struct{}

// CtxCopyOmits leaves the mark out of a copy of the request: the handler runs on the request itself.
func (runs) CtxCopyOmits() bool { return true }

// RunsOn records that a handler of the request on ctx runs once those in front of it have returned, as the one of an sse
// stream does.
func RunsOn(ctx *fasthttp.RequestCtx) {
	if !Held(ctx) {
		wiretarget.SetBeforeAnswer(ctx, holdKey{}, runs{})
	}
}

// Held reports whether a handler of the request on ctx may still run once those in front of it have returned: a net/http
// handler that flushed its response, or whose response outgrew what is held, or that hijacked the connection, and one
// that RunsOn was called for. It may use what they left in c.Locals.
func Held(ctx *fasthttp.RequestCtx) bool { return ctx.UserValue(holdKey{}) != nil }

// Pending reports whether the net/http handler of the request on ctx still runs. A caller that owns ctx must not
// reuse it then. Its Reset of the request waits for the handler before it closes any other value of the request, so
// a caller that cannot wait leaves that Reset to a goroutine.
func Pending(ctx *fasthttp.RequestCtx) bool {
	hd, ok := ctx.UserValue(holdKey{}).(*hold)
	return ok && hd.running.Load() > 0
}
