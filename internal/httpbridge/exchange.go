// Package httpbridge hands the requests of a net/http server to a fasthttp handler, and its responses back.
package httpbridge

import (
	"io"
	"net"
	"net/http"
	"runtime/debug"
	"sync"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/log"
)

// Exchange is a request that a net/http server has read, and Ctx the ctx a fasthttp handler answers it on. It bundles
// the RequestCtx with the per-request scratch space it needs (the io.LimitedReader used to bound the request body, the URI the
// host is checked with), so a single pool entry serves them all. Of a request that a server has read, only the connection is
// allocated.
type Exchange struct {
	conn     *answerConn // the one that Ctx has: that of stream or of a requestConn
	stream   *StreamConn // of a request that BeginStream has begun
	Ctx      fasthttp.RequestCtx
	lr       io.LimitedReader
	received []byte
	uri      fasthttp.URI
	unnamed  requestConn // used again and again, for the requests that have no address as no server has read them
	probe    [1]byte     // takes the read that reports the end of a body, see readDeclared
}

var pool = sync.Pool{
	New: func() any {
		return new(Exchange)
	},
}

// disableLogger implements the fasthttp Logger interface and discards log output.
type disableLogger struct{}

// Printf implements the fasthttp Logger interface and discards log output.
func (*disableLogger) Printf(string, ...any) {
}

// disabledLogger is shared: it is stateless, and reusing one value keeps
// the logger interface conversion off the per-request path.
var disabledLogger = &disableLogger{}

// Acquire returns an Exchange from the pool. Release it once the exchange is over.
func Acquire() *Exchange {
	x := pool.Get().(*Exchange) //nolint:forcetypeassert,errcheck // not needed
	// The connection is net/http's, so a hijack here sends no response, whatever flag the handler sets: middleware
	// must not store or count one.
	answer.MarkHijack(&x.Ctx)
	return x
}

// Release gives x back to the pool, unless its ctx may still be in use. conn is what the request holds until no net/http
// handler of it runs any more, or nil.
func (x *Exchange) Release(conn interface{ Release() }) {
	fctx, isOver := &x.Ctx, conn != nil
	defer func() {
		if isOver {
			conn.Release()
		}
	}()
	// What produces a body stream, as the compressor of the compress middleware does on a goroutine of its own, can go on
	// once that is closed before its end, and still set a field of the response: it must be none of another request.
	var drained bool
	if x.conn != nil {
		var w http.ResponseWriter
		w, drained = x.conn.detach()
		if x.stream != nil {
			defer x.stream.limitEnd(w) // after the reset, which can wait for a net/http handler
		}
	}
	switch {
	case fctx.LastTimeoutErrorResponse() != nil:
		// As with fasthttp's server, the handler that timed out may still run on the ctx.
		go LogPanic(resetOf, func() { wiretarget.CloseTimedOut(fctx) })
	case fctx.Hijacked() || requesthold.Pending(fctx):
		// A net/http handler flushed and outlived its response, as it does once the client has left, or a handler
		// hijacked the connection, which stays on the ctx whatever is reset. The reset waits for a net/http handler,
		// which Fiber's server does on the goroutine of the connection; net/http's server ends the exchange when this
		// returns, so the reset is left to a goroutine. The ctx is not reused after it: what the handler left running
		// may still read a local of its request that is a view of this ctx.
		//
		// A server of the app waits here once the client has left. That keeps nobody waiting, and the handler counts for
		// the requests that the client can run at once.
		if x.stream != nil && x.stream.request.Context().Err() != nil {
			LogPanic(resetOf, x.reset)
			break
		}
		isOver = false
		go func() {
			if conn != nil {
				defer conn.Release()
			}
			LogPanic(resetOf, x.reset)
		}()
	default:
		x.reset()
		if drained {
			pool.Put(x)
		}
	}
}

// reset resets x once its request was answered, as fasthttp's server resets a ctx then, and not when the pool hands
// it to another request, if it ever does: the values of the request are closed when the request ends, and a ctx that
// waits in the pool holds nothing of the request before but the connection, which is replaced: not its values, its bodies
// or its context.
//
// The request first, as fasthttp's server resets them: that closes the values the request left on it, and what a
// value still writes to the response as it is closed must not be in the response of another request.
func (x *Exchange) reset() {
	// Set by the Fiber context. Cleared as fasthttp's server clears them, so that the body buffers go back to their pools.
	x.Ctx.Request.KeepBodyBuffer = false
	x.Ctx.Response.KeepBodyBuffer = false
	x.Ctx.Request.Reset()
	x.Ctx.Response.Reset()
	// After the values, which may still use the connection as they are closed.
	if x.conn != nil && x.stream == nil { // a StreamConn needs its request until net/http has sent the end of the response
		x.conn.reset()
	}
	x.conn, x.stream = nil, nil
}

const resetOf = "the reset of a request"

// LogPanic runs fn, which closes what a request left behind or calls back once its handlers have returned. Nothing else recovers a
// panic there, where it would end the process, so it is logged with its stack, as one in what, and goes no further.
//
// For the values of a request whose net/http handler outlived the response, fn waits for that handler: the hold is the first value
// of the request, and its Close waits before any other value is closed and before anything of the request is given up.
func LogPanic(what string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Errorw("panic recovered in "+what, "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// rootTarget is the target a host is parsed with; shared and never written.
var rootTarget = []byte{'/'}

// ParsesHost reports whether fasthttp's URI parser takes host. The next SetRequestURI (the proxy middleware, c.SendFile)
// would read a request with one that it rejects as the path "/".
func (x *Exchange) ParsesHost(host string) bool {
	return x.uri.Parse(utils.UnsafeBytes(host), rootTarget) == nil
}

// Begin prepares the ctx of x for r, which Answer or the handler answers with w: its connection, its method, and what server
// sets for its responses.
func (x *Exchange) Begin(w http.ResponseWriter, r *http.Request, server *fasthttp.Server) {
	// The address net/http's server took the connection on, which it leaves in the context of the request.
	localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		localAddr = nil
	}
	c := &x.unnamed
	if r.RemoteAddr != "" || localAddr != nil {
		c = new(requestConn)
	}
	remoteAddr, err := resolveRemoteAddr(r.RemoteAddr, localAddr, &c.addr)
	if err != nil {
		remoteAddr = nil // Fallback to nil
	}
	x.conn = &c.answerConn
	var conn net.Conn = x.conn
	if r.TLS != nil {
		// Carry the TLS state over, so c.Scheme() and c.Secure() describe the connection.
		c.state = r.TLS
		conn = &c.tlsAnswerConn
	}
	x.conn.open(w, r, server, remoteAddr, localAddr)

	// Init2 mirrors fasthttp's RequestCtx.Init, but with a connection
	// that leads to the ResponseWriter, see answerConn. Init2 only
	// touches connection metadata and buffer-retention flags, so the
	// request is built directly into x.Ctx.Request afterwards — the same
	// order fasthttp's Init uses, minus its full request copy.
	x.Ctx.Init2(conn, disabledLogger, true)
	x.Ctx.Request.Header.SetMethod(r.Method)
	x.Ctx.Response.Header.SetNoDefaultContentType(server.NoDefaultContentType)
	if server.DisableHeaderNamesNormalizing {
		x.Ctx.Response.Header.DisableNormalizing() // net/http has spelled the names of the request already
	}
}
