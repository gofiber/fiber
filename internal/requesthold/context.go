package requesthold

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/ctxsettings"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

type handoffKey struct{}

// UserContextKey is the user value Ctx.Context returns a context from, which Ctx.SetContext stores. The adaptor
// middleware stores the values of a net/http request's context under it before it runs the request, as the context of
// the Fiber context of that request.
type UserContextKey struct{}

// Ctx is what Offer reads of a fiber.Ctx.
type Ctx interface {
	Context() context.Context
	Params(key string, defaultValue ...string) string
	RequestCtx() *fasthttp.RequestCtx
}

// App is what Offer reads of the fiber.App of the request.
type App interface {
	ShutdownSignal() <-chan struct{}
}

// local is a user value of the RequestCtx as the handler found it.
type local struct {
	key, value any
}

// Context is the context of the request a handler adapted by NewFastHTTPHandler is given, in place of the one
// fasthttpadaptor makes it. It answers with the user values of the request (c.Locals) as they were when the handler
// started, then with the values of c.Context(), and ends when the handler returns, or before that when the server
// shuts down, the client leaves over HTTP/2 or the handler flushed a response without a body (see NewFastHTTPHandler).
//
// fasthttpadaptor's knows no c.Context(), and answers with the user values of the RequestCtx as they are when asked,
// those that are an io.Closer also once the handler flushed. That lets the goroutine that ran the adaptor go on, which
// changes them: a race. It also ends with the handler of a middleware, before the Fiber handlers behind that ran (see
// Share), and is over from the start once a shutdown of the server gave up waiting (see ShutdownOf).
type Context struct {
	inlineL     [4]local                 // backs locals
	user        context.Context          //nolint:containedctx // c.Context() as Offer found it, without its cancellation; nil when nothing was offered
	local       net.Addr                 // the address the request arrived at, for http.LocalAddrContextKey
	shutdown    <-chan struct{}          // closed when the server shuts down, nil when none is to be told of (see ShutdownOf)
	left        <-chan struct{}          // closed when the client leaves, nil when nothing tells or the response is stored
	own         atomic.Pointer[canceler] // what Done and Err answer with, nil until something asks for it (see cancelable)
	panicked    *panicError              // the handler's panic, recorded on its goroutine before fasthttpadaptor panics again
	inlineV     [2]string                // backs values
	pattern     string                   // the path of the route, for http.Request.Pattern
	locals      []local                  // the user values of the request when the handler started
	names       []string                 // the names of the route's params, for http.Request.PathValue
	values      []string                 // their values, copied out of the Fiber context
	writer      watchedWriter            // the writer the handler is given, which tells whether it hijacked the connection
	inlineB     [32]byte                 // backs the copy of the values when they are short
	holders     atomic.Int32             // who has yet to Release the context when it is not the handler alone (see Share)
	aborted     atomic.Bool              // the handler panicked with http.ErrAbortHandler before any hijack, so nothing is sent
	served      atomic.Bool              // a server of the app waits for the rest of the response, see noServer
	overridden  uint32                   // the values that OverrideParam set, by index, if they hold a '%'
	unescape    bool                     // the router decoded the values already (UnescapePath)
	readsLocals bool                     // user ends in the user values of the request, which Value reads the copy of instead
	ends        bool                     // a handler was given the context, which ends with it; any other never ends
	contained   bool                     // panicked was answered for on the goroutine that ran the adaptor (see Failure)
	stopped     bool                     // the handler returned, and had asked for the context, which the shutdown ended (see Stopped)
}

// canceler is a context of the context package and what cancels it.
type canceler struct {
	context.Context //nolint:containedctx // what cancel ends
	cancel          context.CancelFunc
}

func newCanceler() *canceler {
	ctx, cancel := context.WithCancel(context.Background())
	return &canceler{Context: ctx, cancel: cancel}
}

// canceled is the canceler of every Context that nothing asked for its end before it came.
var canceled = func() *canceler {
	c := newCanceler()
	c.cancel()
	return c
}()

// cancelOn cancels c once shutdown or left is closed, or returns when c was canceled before.
func (c *canceler) cancelOn(shutdown, left <-chan struct{}) {
	select {
	case <-shutdown:
	case <-left:
	case <-c.Done():
	}
	c.cancel()
}

// Deadline answers that there is none. The deadline and the cancellation of c.Context() are not handed on: a handler
// that flushed goes on running once the Fiber handlers in front of it returned, and a middleware that cancels its
// context as c.Next() returns, as timeout.New does, would end it there, where a net/http server ends the context of a
// handler that still runs only once its client has left.
func (*Context) Deadline() (deadline time.Time, ok bool) { //nolint:nonamedreturns // the names document the pair
	return time.Time{}, false
}

// Done returns a channel that is closed when the handler returns, as net/http's server ends the context of a request
// then, or before that when the server shuts down, the client leaves over HTTP/2 or the handler flushed a response
// without a body.
func (c *Context) Done() <-chan struct{} {
	return c.cancelable().Done()
}

// Err returns context.Canceled once Done is closed, and goes on to.
func (c *Context) Err() error {
	if c.own.Load() == nil && !c.endsEarly() {
		return nil // the handler runs, and nothing has asked for Done yet
	}
	return c.cancelable().Err() //nolint:wrapcheck // compared with context.Canceled as it is
}

// cancelable returns the context c ends with. It is made when something first asks for it, as most handlers never do,
// and with it, on a server that can shut down, a goroutine that waits for that until the handler returns.
func (c *Context) cancelable() context.Context {
	if !c.ends {
		return context.Background()
	}
	if own := c.own.Load(); own != nil {
		return own
	}
	if c.endsEarly() {
		c.own.CompareAndSwap(nil, canceled)
		return c.own.Load()
	}
	own := newCanceler()
	if !c.own.CompareAndSwap(nil, own) {
		return c.own.Load() // another goroutine asked first, or the handler returned
	}
	if c.shutdown != nil || c.left != nil {
		go own.cancelOn(c.shutdown, c.left)
	}
	return own
}

// endsEarly reports whether c ends before its handler returns, as the server shuts down or the client has left.
func (c *Context) endsEarly() bool {
	return isClosed(c.shutdown) || isClosed(c.left)
}

// Share has c end only once Release was called twice: by the handler as it returns, and by the caller, once what runs
// behind the handler has returned too. A response without a body that the handler flushed ends it before.
func (c *Context) Share() {
	c.holders.Store(2)
}

// Middleware tells a net/http middleware from others: an app can run in that of another app.
type Middleware struct{ _ byte } // without a size, two could have the same address

type nextKey struct{ of *Middleware }

// SetNext leaves next, what mw calls for the request of c, for Next.
func (c *Context) SetNext(mw *Middleware, next http.Handler) {
	c.writer.next, c.writer.nextOf = next, mw
}

// Next returns what SetNext has left for the request that mw calls the handler behind it with, or nil if both w and the context of r
// are of its own. A w that wraps the one it was given has an Unwrap method, as http.ResponseController needs.
func Next(mw *Middleware, w http.ResponseWriter, r *http.Request) http.Handler {
	for {
		switch writer := w.(type) {
		case *watchedWriter:
			if writer.nextOf == mw {
				return writer.next
			}
			w = nil
		case interface{ Unwrap() http.ResponseWriter }:
			w = writer.Unwrap()
		default:
			next, ok := r.Context().Value(nextKey{mw}).(http.Handler)
			if !ok {
				return nil
			}
			return next
		}
	}
}

// Release ends c, or leaves that to the other one who holds it (see Share).
func (c *Context) Release() {
	if c.holders.Add(-1) <= 0 {
		c.end()
	}
}

// end ends c, with the contexts derived from it.
func (c *Context) end() {
	c.served.Store(false)
	if !c.own.CompareAndSwap(nil, canceled) {
		c.own.Load().cancel()
	}
}

// isClosed reports whether ch is closed; a nil channel never is.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Value answers from the user values of the request as the handler found them, then with the values of c.Context()
// unless that ends in those user values (see Offer), and for http.LocalAddrContextKey, which net/http's server sets,
// with the address the request arrived at. For http.ServerContextKey it is a noServer until the response is complete.
func (c *Context) Value(key any) any {
	if own := c.own.Load(); own != nil {
		// Holds nothing but itself, under a key of the context package, which attaches a context derived from c to it
		// then, rather than have a goroutine wait for c.
		if value := own.Value(key); value != nil {
			return value
		}
	}
	lookup := key
	if b, ok := key.([]byte); ok {
		// fasthttp files a []byte key under its string
		lookup = utils.UnsafeString(b)
	}
	for i := range c.locals {
		if c.locals[i].key == lookup {
			return c.locals[i].value
		}
	}
	if next, ok := key.(nextKey); ok && next.of == c.writer.nextOf {
		return c.writer.next
	}
	if c.user != nil && !c.readsLocals {
		if value := c.user.Value(key); value != nil {
			return value
		}
	}
	if key == http.LocalAddrContextKey {
		return c.local
	}
	// Not once the response is complete, as what the handler left behind panics on a goroutine that nothing recovers.
	if key == http.ServerContextKey && c.served.Load() {
		return noServer{}
	}
	return nil
}

// noServer stands for the server of a handler, which is no *http.Server. httputil.ReverseProxy panics with
// http.ErrAbortHandler over an upstream body that breaks off only if it finds a value for the server. Without one it
// returns, and the part it copied would go out as a complete response.
type noServer struct{}

// Offer leaves c.Context() and the params of the route c runs on the request, for the handler NewFastHTTPHandler
// adapted to read when it runs next (see Context). pattern is the route's path, "" for none, and names are its
// params. Their values are copied: they point into the Fiber context, which goes back to the pool once its handler
// returns, while a handler that flushed goes on reading its request. unescape reports that the router decoded them
// already (UnescapePath); otherwise the handler is given them decoded, as net/http decodes a path value. app is c's,
// whose shutdown ends the context of a handler that still runs. A caller whose handler did not run takes the offer
// back with Withdraw.
//
// A c.Context() derived from c or from its RequestCtx, as context.WithValue(c, k, v) is, ends in the user values of
// the request, read as they are when asked, and c reads those of another request once it went back to the pool:
// looking the offer up through it tells, and the handler's request context then answers with none of its values.
func Offer(c Ctx, app App, pattern string, names []string, unescape bool) *Context {
	hc := offerValues(c, pattern, names, unescape)
	ctx := c.RequestCtx()
	finishes, goesOn := ctx.UserValue(goOnKey{}).(bool)
	if !finishes {
		hc.shutdown = ShutdownOf(ctx, app)
	}
	if !goesOn && Served(ctx) { // behind FiberApp the context goes on, as c.Context() does
		hc.left = ClientLeft(ctx)
	}
	return hc
}

// ShutdownOf returns the channel that is closed when the server of ctx shuts down, or nil when there is none to wait
// for. A Context keeps the channel, and does not ask ctx when it is asked: ctx answers with the one the server has at
// that time, which it drops once the shutdown is done, and with it the error of ctx. The context package panics over a
// parent that is done and has no error, on a goroutine of its own, where nothing can recover it.
func ShutdownOf(ctx *fasthttp.RequestCtx, app App) <-chan struct{} {
	// Without a server a ctx never ends, or panics when asked.
	if !Served(ctx) {
		return nil
	}
	done := ServerDone(ctx)
	if isClosed(done) {
		// A shutdown runs, or an earlier one gave up waiting, which leaves the channel closed although the app may serve
		// again. The app's signal tells one from the other: it is open again once a shutdown gave up. A shutdown of the
		// server alone goes unnoticed here, as nothing changes when it begins.
		return app.ShutdownSignal()
	}
	return done
}

// bridgeConn is the connection of a request that net/http's server has read (see httpbridge), and streamConn that of one
// which it has read for the app itself, over HTTP/2.
type (
	bridgeConn interface{ ClientLeft() <-chan struct{} }
	streamConn interface {
		bridgeConn
		ServerDone() <-chan struct{}
	}
)

// Served reports whether a server of the app serves ctx, and not a net/http server that the app is mounted into, or
// none. fasthttp's numbers the requests of a connection from one.
func Served(ctx *fasthttp.RequestCtx) bool {
	if ctx.ConnRequestNum() > 0 {
		return true
	}
	_, ok := ctx.Conn().(streamConn)
	return ok
}

// IsEarly reports whether the client has sent the request of ctx as early data, before its TLS handshake was complete: it may be
// replayed then (RFC 8470). Only an HTTP/3 server in front of FiberApp takes it.
func IsEarly(ctx *fasthttp.RequestCtx) bool {
	conn, ok := ctx.Conn().(interface{ IsEarly() bool })
	return ok && conn.IsEarly()
}

// ServerDone returns the channel that the server of the app which serves ctx closes when it begins to shut down. For
// fasthttp's that is ctx.Done(), which nothing closes for a request over HTTP/2.
func ServerDone(ctx *fasthttp.RequestCtx) <-chan struct{} {
	if conn, ok := ctx.Conn().(streamConn); ok {
		return conn.ServerDone()
	}
	return ctx.Done()
}

// ClientLeft returns the channel that is closed when the client of ctx gives up the request or leaves, or nil where nothing
// tells before a write fails: fasthttp's server does not, but net/http's, which has read a request over HTTP/2 or behind
// FiberApp. Over HTTP/2, a handler that goes on for nobody counts for the requests its client can run at once.
func ClientLeft(ctx *fasthttp.RequestCtx) <-chan struct{} {
	if conn, ok := ctx.Conn().(bridgeConn); ok {
		return conn.ClientLeft()
	}
	return nil
}

// IsShared reports whether the request of ctx has its connection together with others, as over HTTP/2.
func IsShared(ctx *fasthttp.RequestCtx) bool {
	conn, ok := ctx.Conn().(interface{ IsShared() bool })
	return ok && conn.IsShared()
}

// Bridged reports whether net/http's server has read the request of ctx, over HTTP/2 or behind FiberApp.
func Bridged(ctx *fasthttp.RequestCtx) bool {
	_, ok := ctx.Conn().(bridgeConn)
	return ok
}

// offerValues is Offer for a Context that no shutdown ends.
func offerValues(c Ctx, pattern string, names []string, unescape bool) *Context {
	user := c.Context()
	if user != nil && user.Done() != nil {
		// context.Cause looks a cancellation up with Value and would report that of c.Context(), which the handler's
		// request context does not end with (see Context.Deadline). One that cannot be canceled holds none.
		user = context.WithoutCancel(user)
	}
	hc := &Context{user: user, pattern: pattern, unescape: unescape}
	if len(names) > 0 {
		hc.names = names
		hc.values = copyValues(c, names, hc.inlineV[:0], hc.inlineB[:0])
		for i, name := range names {
			if strings.IndexByte(hc.values[i], '%') >= 0 && ctxsettings.IsParamOverridden(c, name) {
				hc.overridden |= 1 << i
			}
		}
	}
	c.RequestCtx().SetUserValue(handoffKey{}, hc)
	if hc.user != nil {
		found, ok := hc.user.Value(handoffKey{}).(*Context)
		hc.readsLocals = ok && found == hc
	}
	return hc
}

// Run has handler, one that NewFastHTTPHandler made, answer the request of ctx, which c was offered for, and returns the
// Failure of c.
func (c *Context) Run(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler) error {
	handler(ctx)
	Withdraw(ctx)
	return c.Failure()
}

// Failure returns the error the handler's panic was answered with (see NewFastHTTPHandler), for the caller of the
// adaptor to return in place of the panic, or nil.
func (c *Context) Failure() error {
	if !c.contained {
		return nil
	}
	return c.panicked
}

// panicError is a handler's panic, contained: net/http's server recovers the panic of a handler, logs it with its
// stack and goes on serving, where fasthttpadaptor takes the panic to the goroutine that ran it, and the process
// down with it unless a recover middleware catches it there, without its value.
type panicError struct {
	cause error  // the panic value, as an error
	stack []byte // the stack of the handler's goroutine where it panicked
}

// Error is the message the panic was reported with before it was contained, so a response tells no more than it did.
func (*panicError) Error() string {
	return "net/http handler panicked"
}

// Unwrap returns the panic value: the error the handler panicked with, or one made of the value.
func (e *panicError) Unwrap() error {
	return e.cause
}

// Stack returns the stack of the handler's goroutine where it panicked.
func (e *panicError) Stack() []byte {
	return e.stack
}

// recordPanic, given what recover returned on the handler's goroutine, logs the handler's panic with its stack, as
// net/http's server does. A panic with http.ErrAbortHandler aborts the exchange, as under net/http, and is not logged.
//
// The panic of a handler that hijacked the connection ends here, as net/http's server ends it: the connection is the
// handler's, and the goroutine that ran the adaptor has returned. fasthttpadaptor would log it through the RequestCtx
// once the hold has let go of that, when the server may already have reset it and read the next request of another
// connection into it, which then skipped parsing its target and was routed as "/".
//
// Any other panic is recorded and panicked again. fasthttpadaptor then cuts the stream of a handler that flushed, which
// it does not let hijack the connection after. It takes the panic of one that did not flush to the goroutine that ran
// the adaptor, which still waits for the handler, where contain answers for it.
func (c *Context) recordPanic(rec any) {
	if rec == nil {
		return
	}
	abort := rec == http.ErrAbortHandler //nolint:err113,errorlint // by identity, as fasthttpadaptor and net/http's server compare it
	var stack []byte
	if !abort {
		stack = debug.Stack()
		log.Errorw("panic recovered in net/http handler", "panic", rec, "stack", string(stack))
	}
	if c.writer.tookOver() {
		return
	}
	c.writer.ended.Store(true)
	c.writer.carried.letGo()
	if abort {
		c.aborted.Store(true)
	} else {
		cause, ok := rec.(error)
		if !ok {
			cause = fmt.Errorf("%v", rec)
		}
		c.panicked = &panicError{cause: cause, stack: stack}
	}
	if c.writer.carried.flushed {
		// The one value fasthttpadaptor does not log. Its log builds the URL in the buffers of the request's URI, which
		// the Fiber handlers in front go on to use.
		rec = http.ErrAbortHandler
	}
	panic(rec)
}

// contain, given what recover returned on the goroutine that ran the adaptor, answers for the handler's panic
// fasthttpadaptor took there: Failure returns it and the request goes on. Any other panic goes on as well.
func (c *Context) contain(rec any) {
	if rec == nil {
		return
	}
	if c.panicked == nil {
		panic(rec)
	}
	c.contained = true
}

// copyValues appends the values of the params names of c to values, copied into one string, which is scratch when
// they fit in it.
func copyValues(c Ctx, names, values []string, scratch []byte) []string {
	size := 0
	for _, name := range names {
		value := c.Params(name)
		values = append(values, value)
		size += len(value)
	}
	if size == 0 {
		return values
	}
	buf := scratch[:0]
	if size > cap(scratch) {
		buf = make([]byte, 0, size)
	}
	for _, value := range values {
		buf = append(buf, value...)
	}
	all := utils.UnsafeString(buf)
	for i, value := range values {
		values[i], all = all[:len(value)], all[len(value):]
	}
	return values
}

// Withdraw takes back what Offer left on ctx for a handler that did not run.
func Withdraw(ctx *fasthttp.RequestCtx) {
	ctx.RemoveUserValue(handoffKey{})
}

// IsContext reports whether ctx is the context of a request NewFastHTTPHandler handed a handler.
func IsContext(ctx any) bool {
	_, ok := ctx.(*Context)
	return ok
}

// Attach gives r, a request built of the one on c for net/http code that is no handler NewFastHTTPHandler adapted, as
// adaptor.ConvertRequest builds one, what the request of such a handler is given (see Offer): the params of the route
// as path values and its pattern, and a context that answers with the user values of the request as they are now,
// then with the values of c.Context(). The context never ends: no server serves r, and a RequestCtx built outside a
// server, as a test builds one, has nothing to end with.
func Attach(c Ctx, r *http.Request, pattern string, names []string, unescape bool) {
	hc := offerValues(c, pattern, names, unescape)
	ctx := c.RequestCtx()
	Withdraw(ctx)
	hc.handTo(ctx, r)
}

// handOver gives r the context Offer left on ctx (a bare one if there is none), the path values of the route and
// its pattern. It runs on the handler's goroutine before the handler does, while the goroutine that ran the adaptor
// waits for it, which is why the user values of ctx are read here and nowhere after.
func handOver(ctx *fasthttp.RequestCtx, r *http.Request) *Context {
	hc, offered := ctx.UserValue(handoffKey{}).(*Context)
	if offered {
		ctx.RemoveUserValue(handoffKey{})
	} else {
		hc = new(Context)
	}
	hc.ends = true
	hc.served.Store(Served(ctx))
	hc.handTo(ctx, r)
	return hc
}

// handTo copies the user values of ctx into c and makes c the context of r, with the path values and the pattern. r
// is changed in place rather than copied as WithContext copies it: fasthttpadaptor removes the temporary files of a
// multipart form parsed on the request it built once the handler returned, as net/http's server does, which it would
// not do for a copy, and the copy would cost an allocation per request. Strings are copied: a handler behind a bridge that gave up on
// it still reads them once the request of ctx is over.
func (c *Context) handTo(ctx *fasthttp.RequestCtx, r *http.Request) {
	if string(ctx.Request.Header.Protocol()) == "HTTP/3" { // as httpbridge names it, which fasthttpadaptor takes for HTTP/1.1
		r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/3.0", 3, 0
	}
	if errorreplay.Active(ctx) {
		failDroppedBody(ctx, r)
	}
	c.local = ctx.LocalAddr()
	c.locals = c.inlineL[:0]
	ctx.VisitUserValuesAll(func(key, value any) {
		if _, isHold := key.(holdKey); !isHold {
			c.locals = append(c.locals, local{key: key, value: ctxcopy.Own(value)})
		}
	})
	ctx.SetUserValue(handedKey{}, true)

	setContext(c, r) //nolint:contextcheck // the request gets a context of its own on purpose, see Context
	for i, name := range c.names {
		value := c.values[i]
		if !c.unescape && c.overridden&(1<<i) == 0 && strings.IndexByte(value, '%') >= 0 {
			// The adaptors refuse a path whose "%" begins no escape, so this only fails for a caller that does not.
			if decoded, err := url.PathUnescape(value); err == nil {
				value = decoded
			}
		}
		r.SetPathValue(name, value)
		// The Fiber context's Params reads the first wildcard and the first plus parameter under "*" and "+" as well.
		switch name {
		case "*1":
			r.SetPathValue("*", value)
		case "+1":
			r.SetPathValue("+", value)
		default:
		}
	}
	r.Pattern = c.pattern
}

// failDroppedBody has the reads of r.Body fail if the server refused the request over its body and dropped that, as
// net/http's server has them for an upload that breaks off. Otherwise r would read as complete, with an empty body.
// The declared length is left out: it may be any number.
func failDroppedBody(ctx *fasthttp.RequestCtx, r *http.Request) {
	declared := ctx.Request.Header.ContentLength()
	if r.ContentLength != 0 || declared == 0 || declared == -2 || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return
	}
	r.Body, r.ContentLength, r.TransferEncoding = droppedBody{}, -1, []string{"chunked"}
	r.Header.Del(fasthttp.HeaderContentLength)
}

type droppedBody struct{}

func (droppedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func (droppedBody) Close() error { return nil }

// handedKey is the user value that marks a request whose user values the context of a net/http request holds.
type handedKey struct{}

// CombineKeeps makes middleware/combine leave the mark on the request when it undoes the changes of a handler that
// refused it, since the context can still be in use.
func (handedKey) CombineKeeps() {}

// Handed reports whether the context of a net/http request holds the user values of the request on ctx. The handler can
// keep it past the end of the request, so a value that went back to a pool then would be found in it once it belongs to
// another request.
func Handed(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(handedKey{}) != nil
}

// setContext makes ctx the context of r in place. It is a frame of its own, gone before handTo goes on to set
// the path values: the copy WithContext makes is on it, and setting the first value runs as deep as allocating the
// map of path values, past the stack the goroutine of the handler starts with, which growing it again for every
// request would cost more than handing the request over does.
//
//go:noinline
func setContext(ctx context.Context, r *http.Request) {
	*r = *r.WithContext(ctx)
}
