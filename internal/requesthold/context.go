package requesthold

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

type handoffKey struct{}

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

// Context is the context of the request a handler adapted by NewFastHTTPHandler is given, in place of the
// RequestCtx fasthttpadaptor makes it. It answers with the user values of the request (c.Locals) as they were when
// the handler started, then with c.Context(). The RequestCtx answers with its user values as they are when asked,
// and once a handler that flushed lets the goroutine that ran the adaptor go on, that goroutine changes them: a race,
// and values no net/http server would hand a handler.
type Context struct {
	inlineL     [4]local             // backs locals
	user        context.Context      //nolint:containedctx // c.Context() as Offer found it, which this one answers with; nil when nothing was offered
	local       net.Addr             // the address the request arrived at, for http.LocalAddrContextKey
	rctx        *fasthttp.RequestCtx // the request's, which answers Done and Err when user cannot be canceled
	inlineV     [2]string            // backs values
	pattern     string               // the path of the route, for http.Request.Pattern
	locals      []local              // the user values of the request when the handler started
	names       []string             // the names of the route's params, for http.Request.PathValue
	values      []string             // their values, copied out of the Fiber context
	inlineB     [32]byte             // backs the copy of the values when they are short
	unescape    bool                 // the router decoded the values already (UnescapePath)
	readsLocals bool                 // user ends in the user values of the request, which Value reads the copy of instead
}

// Deadline answers as Done does.
func (c *Context) Deadline() (deadline time.Time, ok bool) { //nolint:nonamedreturns // the names document the pair
	return c.canceler().Deadline()
}

// Done is c.Context()'s when that can be canceled, as the one timeout.New sets can, else the RequestCtx's, which is
// closed when the server shuts down. Waiting on both would take a goroutine per request.
func (c *Context) Done() <-chan struct{} {
	return c.canceler().Done()
}

// Err answers as Done does.
func (c *Context) Err() error {
	return c.canceler().Err() //nolint:wrapcheck // compared with context.Canceled and context.DeadlineExceeded as it is
}

// canceler returns the context that answers Deadline, Done and Err.
func (c *Context) canceler() context.Context {
	if c.user != nil && c.user.Done() != nil {
		return c.user
	}
	if c.rctx != nil {
		return c.rctx
	}
	return context.Background()
}

// Value answers from the user values of the request as the handler found them, then from c.Context() unless that
// ends in those user values (see Offer), and for http.LocalAddrContextKey, which net/http's server sets, with the
// address the request arrived at.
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
func Offer(c Ctx, pattern string, names []string, unescape bool) {
	hc := &Context{user: c.Context(), pattern: pattern, unescape: unescape}
	if len(names) > 0 {
		hc.names = names
		hc.values = copyValues(c, names, hc.inlineV[:0], hc.inlineB[:0])
	}
	c.RequestCtx().SetUserValue(handoffKey{}, hc)
	if hc.user != nil {
		found, ok := hc.user.Value(handoffKey{}).(*Context)
		hc.readsLocals = ok && found == hc
	}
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

// handOver gives r the context Offer left on ctx (a bare one if there is none), the path values of the route and
// its pattern. It runs on the handler's goroutine before the handler does, while the goroutine that ran the adaptor
// waits for it, which is why the user values of ctx are read here and nowhere after. r is changed in place rather
// than copied as WithContext copies it: fasthttpadaptor removes the temporary files of a multipart form parsed on the
// request it built once the handler returned, as net/http's server does, which it would not do for a copy, and the
// copy would cost an allocation per request.
func handOver(ctx *fasthttp.RequestCtx, r *http.Request) {
	hc, offered := ctx.UserValue(handoffKey{}).(*Context)
	if offered {
		ctx.RemoveUserValue(handoffKey{})
	} else {
		hc = new(Context)
	}
	hc.rctx = ctx
	hc.local = ctx.LocalAddr()
	hc.locals = hc.inlineL[:0]
	ctx.VisitUserValuesAll(func(key, value any) {
		if _, isHold := key.(holdKey); !isHold {
			hc.locals = append(hc.locals, local{key: key, value: value})
		}
	})

	setContext(hc, r) //nolint:contextcheck // the request gets a context of its own on purpose, see Context
	for i, name := range hc.names {
		value := hc.values[i]
		if !hc.unescape && strings.IndexByte(value, '%') >= 0 {
			// The adaptors refuse a path whose "%" begins no escape, so this only fails for a caller that does not.
			if decoded, err := url.PathUnescape(value); err == nil {
				value = decoded
			}
		}
		r.SetPathValue(name, value)
		// c.Params reads the first wildcard and the first plus parameter under "*" and "+" as well.
		switch name {
		case "*1":
			r.SetPathValue("*", value)
		case "+1":
			r.SetPathValue("+", value)
		default:
		}
	}
	r.Pattern = hc.pattern
}

// setContext makes ctx the context of r in place. It is a frame of its own, gone before handOver goes on to set
// the path values: the copy WithContext makes is on it, and setting the first value runs as deep as allocating the
// map of path values, past the stack the goroutine of the handler starts with, which growing it again for every
// request would cost more than handing the request over does.
//
//go:noinline
func setContext(ctx context.Context, r *http.Request) {
	*r = *r.WithContext(ctx)
}
