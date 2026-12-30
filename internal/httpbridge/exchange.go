// Package httpbridge hands the requests of a net/http server to a fasthttp handler, and its responses back.
package httpbridge

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"runtime/debug"
	"sync"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/log"
)

// Exchange is a request that a net/http server has read, and Ctx the ctx a fasthttp handler answers it on. It bundles
// the RequestCtx with the per-request scratch space it needs (the noopConn handed to fasthttp, the io.LimitedReader used
// to bound the request body, the URI the host is checked with), so a single pool entry serves them all and the request
// path stays allocation-free.
type Exchange struct {
	used     *noopConn   // the one of the three below that Ctx has
	stream   *StreamConn // of a request that BeginStream has begun
	conn     noopConn
	tlsConn  tlsNoopConn
	lr       io.LimitedReader
	Ctx      fasthttp.RequestCtx
	received []byte
	uri      fasthttp.URI
	probe    [1]byte // takes the read that reports the end of a body, see readDeclared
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

// Release gives x back to the pool, unless its ctx may still be in use.
func (x *Exchange) Release() {
	fctx := &x.Ctx
	if x.stream != nil {
		x.stream.detach()
	}
	switch {
	case fctx.LastTimeoutErrorResponse() != nil || fctx.Hijacked():
		// As fasthttp's server does, a timed-out ctx is left to the handler that may still run on it. A hijack
		// stays on the ctx, which no Reset clears, so a hijacked ctx is not reused either.
	case requesthold.Pending(fctx):
		// A net/http handler flushed and outlived its response, as it does once the client has left. The reset
		// waits for it, which Fiber's server does on the goroutine of the connection; net/http's server ends
		// the exchange when this returns, so the reset is left to a goroutine. The ctx is not reused after it:
		// what the handler left running may still read a local of its request that is a view of this ctx.
		go x.resetAfterHandler()
	default:
		x.reset()
		pool.Put(x)
	}
}

// reset resets x once its request was answered, as fasthttp's server resets a ctx then, and not when the pool hands
// it to another request, if it ever does: the values of the request are closed when the request ends, and a ctx that
// waits in the pool holds nothing of the request before, not its values, its bodies or its context, nor its address
// or the state of its TLS connection.
//
// The request first, as fasthttp's server resets them: that closes the values the request left on it, and what a
// value still writes to the response as it is closed must not be in the response of another request.
func (x *Exchange) reset() {
	// Set by the Fiber context. Cleared as fasthttp's server clears them, so that the body buffers go back to their pools.
	x.Ctx.Request.KeepBodyBuffer = false
	x.Ctx.Response.KeepBodyBuffer = false
	x.Ctx.Request.Reset()
	x.Ctx.Response.Reset()
	// After the values, which may still read the addresses and the TLS state as they are closed.
	x.stream, x.used = nil, nil
	x.conn.remoteAddr, x.conn.localAddr = nil, nil
	x.tlsConn.remoteAddr, x.tlsConn.localAddr = nil, nil
	x.tlsConn.state = tls.ConnectionState{}
}

// resetAfterHandler resets x for a request whose net/http handler outlived the response: the hold is the first value of
// the request, and its Close waits for the handler before any other value is closed and before anything of the request
// is given up. It runs on a goroutine of its own, where the panic of a value's Close would end the process and not the
// one exchange net/http's server ends for a panic in its handler, so it is logged with its stack and goes no further.
func (x *Exchange) resetAfterHandler() {
	defer func() {
		if rec := recover(); rec != nil {
			log.Errorw("panic recovered in the reset of a request", "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	x.reset()
}

// rootTarget is the target a host is parsed with; shared and never written.
var rootTarget = []byte{'/'}

// ParsesHost reports whether fasthttp's URI parser takes host. The next SetRequestURI (the proxy middleware, c.SendFile)
// would read a request with one that it rejects as the path "/".
func (x *Exchange) ParsesHost(host string) bool {
	return x.uri.Parse(utils.UnsafeBytes(host), rootTarget) == nil
}

// Begin prepares the ctx of x for r: its connection and its method.
func (x *Exchange) Begin(r *http.Request) {
	// The address net/http's server took the connection on, which it leaves in the context of the request.
	localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		localAddr = nil
	}
	remoteAddr, err := resolveRemoteAddr(r.RemoteAddr, localAddr)
	if err != nil {
		remoteAddr = nil // Fallback to nil
	}
	noop := &x.conn
	var conn net.Conn = noop
	if r.TLS != nil {
		// Carry the TLS state over, so c.Scheme() and c.Secure() describe the connection.
		noop = &x.tlsConn.noopConn
		x.tlsConn.state = *r.TLS
		conn = &x.tlsConn
	}
	noop.reset(remoteAddr, localAddr)
	x.used = noop

	// Init2 mirrors fasthttp's RequestCtx.Init, but with a no-op
	// connection instead of fasthttp's fakeAddrer, whose Write panics.
	// Interim responses (e.g. SendEarlyHints' 103) are then silently
	// discarded instead of panicking; the final response still reaches
	// the client through the ResponseWriter, see Answer. Init2 only
	// touches connection metadata and buffer-retention flags, so the
	// request is built directly into x.Ctx.Request afterwards — the same
	// order fasthttp's Init uses, minus its full request copy.
	x.Ctx.Init2(conn, disabledLogger, true)
	x.Ctx.Request.Header.SetMethod(r.Method)
}
