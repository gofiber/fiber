package fiber

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/clientip"
	"github.com/gofiber/fiber/v3/internal/contextvalue"
	"github.com/gofiber/fiber/v3/internal/ctxcopy"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// CtxCopy is what a request held when CopyCtx copied its Ctx: the
// method, the target, the headers, the addresses and the TLS state of its
// connection, the Locals and the context of Ctx.Context. Ctx builds a Ctx of
// it, for work that reads the request once its handler returned, or on another
// goroutine, when the request's own Ctx is no longer to be read: Fiber reuses
// that one for the next request.
//
// The body, the response and the params of the route are not copied, and a
// Ctx built of a copy is in no chain of handlers: Ctx.Next is not for it. The
// Locals are the values the request held, not copies of them, so one a
// middleware changes or releases as the request ends is seen changed. A string
// Local is copied, and so are a string key and the params DomainParam returns,
// since one read of the request, as Ctx.Get returns it, points into memory the
// next request reuses; a string inside another value or of a type of its own,
// or a []byte, is not. A *session.Session in a Local or in the context is left
// out, as is what a middleware pools with the request.
//
// The context of Ctx.Context is the request's too, so it is canceled when that
// is, as timeout.New does once its handler returned: give work that goes on
// context.WithoutCancel of it. One derived from the Ctx itself, as
// context.WithValue(c, key, value) is, still reads the Locals of that Ctx, by
// then those of another request: derive it from Ctx.Context instead.
type CtxCopy struct {
	app    *App
	ctx    context.Context //nolint:containedctx // c.Context() of a custom Ctx, which may keep it outside the Locals; nil for the default Ctx
	remote net.Addr
	local  net.Addr
	tls    *tls.ConnectionState // nil for a request that did not come over TLS
	locals []copiedLocal
	header fasthttp.RequestHeader
	uri    fasthttp.URI
}

// copiedLocal is a Local of a request, as a CtxCopy keeps it.
type copiedLocal struct {
	key   any
	value any
}

// ctxCopyPool holds the copies that were released. It has no New: CopyCtx makes one when it is empty.
var ctxCopyPool sync.Pool

// CopyCtx copies what the request of c holds at this point, for a Ctx that
// outlives the request's handler or is read on another goroutine (see
// CtxCopy). Call it while c is the handler's to read, and Release on the
// copy once every Ctx built of it was given back.
func CopyCtx(c Ctx) *CtxCopy {
	k, ok := ctxCopyPool.Get().(*CtxCopy)
	if !ok {
		k = new(CtxCopy)
	}
	fctx := c.RequestCtx()
	k.app = c.App()
	k.remote, k.local, k.tls = clientip.RemoteAddr(fctx), fctx.LocalAddr(), fctx.TLSConnectionState()
	fctx.Request.Header.CopyTo(&k.header)
	fctx.Request.URI().CopyTo(&k.uri)
	fctx.VisitUserValuesAll(func(key, value any) {
		if ctxcopy.Omits(value) {
			return
		}
		if ctx, ok := value.(context.Context); ok && key == userContextKey {
			value = ctxcopy.Context{Context: ctx}
		}
		// A string read of the request, as c.Get returns one, points into memory the next request reuses.
		if s, ok := key.(string); ok {
			key = strings.Clone(s)
		}
		switch v := value.(type) {
		case *fieldname.Block:
			value = v.Clone()
		default:
			value = ctxcopy.Own(value)
		}
		k.locals = append(k.locals, copiedLocal{key: key, value: value})
	})
	// The default Ctx keeps the context of c.Context() among the Locals, which were just copied. A custom Ctx may
	// keep it elsewhere, such as in a field of its own.
	if _, isDefault := c.(*DefaultCtx); !isDefault {
		k.ctx = ctxcopy.Context{Context: c.Context()}
	}
	return k
}

// Ctx returns a Ctx of its own that holds what k copied, and the function that
// gives it back, after which it must not be used. Any number may be built of
// one copy, at once and on any goroutine; each is one goroutine's, as a
// request's Ctx is.
//
// What a handler writes to the Ctx reaches no client: its response is its own,
// and its connection carries no bytes. A value it stores in a Local is not
// closed when the Ctx is given back, as one of a request is when the request
// ends, nor is one the request held, which is the request's to close: close
// what you store.
func (k *CtxCopy) Ctx() (c Ctx, done func()) { //nolint:nonamedreturns // the names tell the Ctx from what gives it back
	cc, ok := copiedCtxPool.Get().(*copiedCtx)
	if !ok {
		cc = new(copiedCtx)
	}
	cc.conn.remote, cc.conn.local = k.remote, k.local
	var conn net.Conn = &cc.conn
	if k.tls != nil {
		cc.tls.copyConn, cc.tls.state = cc.conn, k.tls
		conn = &cc.tls
	}
	app, fctx := k.app, &cc.fctx
	// What a handler logs through the Ctx goes where the request's does: to the logger of the app's server.
	fctx.Init2(conn, app.Server().Logger, true)
	k.header.CopyTo(&fctx.Request.Header)
	k.uri.CopyTo(fctx.Request.URI())
	for i := range k.locals {
		requesthold.Lend(fctx, k.locals[i].key, k.locals[i].value)
	}
	acquired := app.AcquireCtx(fctx)
	if k.ctx != nil {
		acquired.SetContext(k.ctx)
	}
	given := false // a second call must not give back what a later Ctx call took from the pool
	return acquired, func() {
		if !given {
			given = true
			cc.release(app, acquired)
		}
	}
}

// Release gives k back, once. Neither k nor a Ctx built of it may be used
// after it.
func (k *CtxCopy) Release() {
	if k.app == nil {
		return // released already: putting it back twice would hand it out twice
	}
	k.app, k.ctx, k.remote, k.local, k.tls = nil, nil, nil, nil, nil
	clear(k.locals)
	k.locals = k.locals[:0]
	k.header.Reset()
	k.uri.Reset()
	ctxCopyPool.Put(k)
}

// copiedCtx is what a Ctx of a CtxCopy is built on: a RequestCtx of its own and the connection it reports, which
// has the addresses and the TLS state of the request's.
type copiedCtx struct {
	tls  tlsCopyConn
	conn copyConn
	fctx fasthttp.RequestCtx
	keys []any // scratch of release
}

// copiedCtxPool holds the copiedCtx of the Ctxs that were given back. It has no New: Ctx makes one when it is empty.
var copiedCtxPool sync.Pool

// release gives back c, the Ctx built on cc, and cc.
func (cc *copiedCtx) release(app *App, c CustomCtx) {
	fctx := &cc.fctx
	if !c.IsAbandoned() && goesOn(fctx) {
		cc.leave(app, c)
		return
	}
	switch {
	case !c.IsAbandoned():
		// The response first, while the Ctx is still the handler's: closing its body stream may read the Ctx and its
		// Locals, as the OnDiscard of an sse stream does, and store a Local, which is then taken off with the others.
		fctx.Response.KeepBodyBuffer = false // see DefaultCtx.Reset
		fctx.Response.Reset()
	case fctx.LastTimeoutErrorResponse() == nil:
		// No server sends the response of a copy, so only here is its body stream closed: an sse stream, whose handler
		// abandons the Ctx, waits for that to run its OnDiscard and to end its context. After a timeout response the
		// reclaim closes it (see closeTimedOutResponse), since the handler may still run.
		_ = fctx.Response.CloseBodyStream() //nolint:errcheck // the response is never sent
	default:
	}
	// A handler that abandoned the Ctx goes on with it, as the handler of an sse stream does, and so with what the
	// Ctx was built on: that is neither reset nor built on again, and is left to the garbage collector, or to the
	// reclaim the handler scheduled (see closeTimedOutRequest). Asked only now: closing the body stream may abandon it.
	abandoned := c.IsAbandoned()
	app.ReleaseCtx(c)
	if abandoned {
		return
	}
	if !dropLocals(fctx, &cc.keys) {
		// A value under a key that cannot be found again cannot be taken off, and the reset would close it: what
		// the Ctx was built on is left to the garbage collector, which closes nothing. The temp files of an upload
		// a handler read on the Ctx are removed, as the reset would remove them.
		fctx.Request.RemoveMultipartFormFiles()
		return
	}
	fctx.Request.KeepBodyBuffer = false
	fctx.Request.Reset()
	cc.conn = copyConn{}
	cc.tls = tlsCopyConn{}
	if fctx.Hijacked() {
		return // a hijack stays on a RequestCtx through its reset, so it is not built on again
	}
	copiedCtxPool.Put(cc)
}

// goesOn reports whether a handler may still use fctx, though it has answered: one whose response is a stream, as that of a net/http
// handler which flushed, one of net/http that took the connection over, and one that a timeout response answered for.
func goesOn(fctx *fasthttp.RequestCtx) bool {
	return fctx.LastTimeoutErrorResponse() != nil || fctx.Response.IsBodyStream() || fctx.Hijacked() && requesthold.Held(fctx)
}

// leave gives c back with a handler still on cc: both are left to the garbage collector. Only what that would not give back is closed,
// once a net/http handler is done with it. After a timeout response the reclaim does that, if the handler scheduled one.
func (cc *copiedCtx) leave(app *App, c CustomCtx) {
	fctx := &cc.fctx
	if fctx.LastTimeoutErrorResponse() == nil {
		_ = fctx.Response.CloseBodyStream() //nolint:errcheck // the response is never sent
		if requesthold.Pending(fctx) {
			go func() {
				requesthold.Wait(fctx)
				fctx.Request.RemoveMultipartFormFiles()
			}()
		} else {
			fctx.Request.RemoveMultipartFormFiles()
		}
	}
	c.Abandon()
	app.ReleaseCtx(c)
}

// dropLocals takes the user values off fctx, what a Ctx of a copy was built on, without closing them, as its reset
// would close those that close: none is the Ctx's to close, since those copied are the request's and one a handler
// stored is the handler's. keys is scratch. It reports whether every value could be taken off, which one under a key
// that cannot be found again cannot; none is taken off then.
func dropLocals(fctx *fasthttp.RequestCtx, keys *[]any) bool {
	removable := true
	fctx.VisitUserValuesAll(func(key, _ any) {
		if removable = removable && contextvalue.IsKey(key); removable {
			*keys = append(*keys, key)
		}
	})
	if removable {
		for _, key := range *keys {
			fctx.RemoveUserValue(key)
		}
	}
	clear(*keys)
	*keys = (*keys)[:0]
	return removable
}

// isCopied reports whether fctx is what a Ctx of a copy was built on, which its connection tells.
func isCopied(fctx *fasthttp.RequestCtx) bool {
	switch fctx.Conn().(type) {
	case *copyConn, *tlsCopyConn:
		return true
	default:
		return false
	}
}

// copyConn is the connection the RequestCtx of a copied Ctx reports: the addresses of the request's. It carries no
// bytes, so a handler cannot write into the response of the request it was copied of.
type copyConn struct {
	remote, local net.Addr // a nil one is reported as 0.0.0.0 by fasthttp
}

func (*copyConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (*copyConn) Write(p []byte) (int, error)      { return len(p), nil }
func (*copyConn) Close() error                     { return nil }
func (c *copyConn) LocalAddr() net.Addr            { return c.local }
func (c *copyConn) RemoteAddr() net.Addr           { return c.remote }
func (*copyConn) SetDeadline(time.Time) error      { return nil }
func (*copyConn) SetReadDeadline(time.Time) error  { return nil }
func (*copyConn) SetWriteDeadline(time.Time) error { return nil }

// tlsCopyConn is the copyConn of a request that came over TLS, which fasthttp tells by its ConnectionState method,
// so that c.Secure and c.Scheme of a copied Ctx answer as for the request.
type tlsCopyConn struct {
	state *tls.ConnectionState
	copyConn
}

func (c *tlsCopyConn) ConnectionState() tls.ConnectionState { return *c.state }

// Handshake does nothing: the connection of the request made it.
func (*tlsCopyConn) Handshake() error { return nil }
