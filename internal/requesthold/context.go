package requesthold

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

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

// local is a user value of the RequestCtx as the handler found it.
type local struct {
	key, value any
}

// Context is the context of the request a handler adapted by NewFastHTTPHandler is given, in place of the one
// fasthttpadaptor makes it. It answers with the user values of the request (c.Locals) as they were when the handler
// started, then with the values of c.Context(), and ends as the RequestCtx does. fasthttpadaptor's answers with the
// user values of the RequestCtx as they are when asked, and once a handler that flushed lets the goroutine that ran
// the adaptor go on, that goroutine changes them: a race, and values no net/http server would hand a handler.
type Context struct {
	inlineL     [4]local             // backs locals
	user        context.Context      //nolint:containedctx // c.Context() as Offer found it, without its cancellation; nil when nothing was offered
	local       net.Addr             // the address the request arrived at, for http.LocalAddrContextKey
	failure     error                // panicked, once contained on the goroutine that ran the adaptor (see Failure)
	rctx        *fasthttp.RequestCtx // the request's, which answers Deadline, Done and Err
	panicked    *panicError          // the handler's panic, recorded on its goroutine before fasthttpadaptor panics again
	writer      watchedWriter        // the writer the handler is given, which tells whether it hijacked the connection
	inlineV     [2]string            // backs values
	pattern     string               // the path of the route, for http.Request.Pattern
	locals      []local              // the user values of the request when the handler started
	names       []string             // the names of the route's params, for http.Request.PathValue
	values      []string             // their values, copied out of the Fiber context
	inlineB     [32]byte             // backs the copy of the values when they are short
	aborted     atomic.Bool          // the handler panicked with http.ErrAbortHandler before any hijack, so nothing is sent
	unescape    bool                 // the router decoded the values already (UnescapePath)
	readsLocals bool                 // user ends in the user values of the request, which Value reads the copy of instead
}

// Deadline answers as the RequestCtx does, whose Done the server closes as it shuts down. The deadline and the
// cancellation of c.Context() are not handed on: a handler that flushed goes on running once the Fiber handlers in
// front of it returned, and a middleware that cancels its context as c.Next() returns, as timeout.New does, would end
// it there, where a net/http server ends the context of a handler that still runs only once its client has left.
func (c *Context) Deadline() (deadline time.Time, ok bool) { //nolint:nonamedreturns // the names document the pair
	return c.request().Deadline()
}

// Done answers as Deadline does.
func (c *Context) Done() <-chan struct{} {
	return c.request().Done()
}

// Err answers as Deadline does.
func (c *Context) Err() error {
	return c.request().Err() //nolint:wrapcheck // compared with context.Canceled as it is
}

// request returns the context that answers Deadline, Done and Err: the RequestCtx, or for a Context nothing was
// handed over to, one that never ends.
func (c *Context) request() context.Context {
	if c.rctx != nil {
		return c.rctx
	}
	return context.Background()
}

// Value answers from the user values of the request as the handler found them, then with the values of c.Context()
// unless that ends in those user values (see Offer), and for http.LocalAddrContextKey, which net/http's server sets,
// with the address the request arrived at.
func (c *Context) Value(key any) any {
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
	if c.user != nil && !c.readsLocals {
		if value := c.user.Value(key); value != nil {
			return value
		}
	}
	if key == http.LocalAddrContextKey {
		return c.local
	}
	return nil
}

// Offer leaves c.Context() and the params of the route c runs on the request, for the handler NewFastHTTPHandler
// adapted to read when it runs next (see Context). pattern is the route's path, "" for none, and names are its
// params. Their values are copied: they point into the Fiber context, which goes back to the pool once its handler
// returns, while a handler that flushed goes on reading its request. unescape reports that the router decoded them
// already (UnescapePath); otherwise the handler is given them decoded, as net/http decodes a path value. A caller
// whose handler did not run takes the offer back with Withdraw.
//
// A c.Context() derived from c or from its RequestCtx, as context.WithValue(c, k, v) is, ends in the user values of
// the request, read as they are when asked, and c reads those of another request once it went back to the pool:
// looking the offer up through it tells, and the handler's request context then answers with none of its values.
func Offer(c Ctx, pattern string, names []string, unescape bool) *Context {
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
	}
	c.RequestCtx().SetUserValue(handoffKey{}, hc)
	if hc.user != nil {
		found, ok := hc.user.Value(handoffKey{}).(*Context)
		hc.readsLocals = ok && found == hc
	}
	return hc
}

// Failure returns the error the handler's panic was answered with (see NewFastHTTPHandler), for the caller of the
// adaptor to return in place of the panic, or nil.
func (c *Context) Failure() error {
	return c.failure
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
// it does not let hijack the connection after, and logs the panic only while the server has not closed that stream. It
// takes the panic of one that did not flush to the goroutine that ran the adaptor, which still waits for the handler,
// where contain answers for it. Either way the RequestCtx is still the request's when fasthttpadaptor reads it.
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
	if abort {
		c.aborted.Store(true)
	} else {
		cause, ok := rec.(error)
		if !ok {
			cause = fmt.Errorf("%v", rec)
		}
		c.panicked = &panicError{cause: cause, stack: stack}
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
	c.failure = c.panicked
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
	hc := Offer(c, pattern, names, unescape)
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
	hc.rctx = ctx
	hc.handTo(ctx, r)
	return hc
}

// handTo copies the user values of ctx into c and makes c the context of r, with the path values and the pattern. r
// is changed in place rather than copied as WithContext copies it: fasthttpadaptor removes the temporary files of a
// multipart form parsed on the request it built once the handler returned, as net/http's server does, which it would
// not do for a copy, and the copy would cost an allocation per request.
func (c *Context) handTo(ctx *fasthttp.RequestCtx, r *http.Request) {
	c.local = ctx.LocalAddr()
	c.locals = c.inlineL[:0]
	ctx.VisitUserValuesAll(func(key, value any) {
		if _, isHold := key.(holdKey); !isHold {
			c.locals = append(c.locals, local{key: key, value: value})
		}
	})

	setContext(c, r) //nolint:contextcheck // the request gets a context of its own on purpose, see Context
	for i, name := range c.names {
		value := c.values[i]
		if !c.unescape && strings.IndexByte(value, '%') >= 0 {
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

// setContext makes ctx the context of r in place. It is a frame of its own, gone before handTo goes on to set
// the path values: the copy WithContext makes is on it, and setting the first value runs as deep as allocating the
// map of path values, past the stack the goroutine of the handler starts with, which growing it again for every
// request would cost more than handing the request over does.
//
//go:noinline
func setContext(ctx context.Context, r *http.Request) {
	*r = *r.WithContext(ctx)
}

// VisitLocals calls visit with each user value of the request as the handler found it (see Context), the values
// its request context answers with first, for code that hands them on to work the handler does past its return.
func (c *Context) VisitLocals(visit func(key, value any)) {
	for i := range c.locals {
		visit(c.locals[i].key, c.locals[i].value)
	}
}

// LocalAddr returns the address the request arrived at, which Value answers http.LocalAddrContextKey with.
func (c *Context) LocalAddr() net.Addr {
	return c.local
}
