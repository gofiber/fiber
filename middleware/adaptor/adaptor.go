package adaptor

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/answer"
	"github.com/gofiber/fiber/v3/internal/appconfig"
	"github.com/gofiber/fiber/v3/internal/bodystream"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/finish"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

// disableLogger implements the fasthttp Logger interface and discards log output.
type disableLogger struct{}

// Printf implements the fasthttp Logger interface and discards log output.
func (*disableLogger) Printf(string, ...any) {
}

// noopConn is the net.Conn handed to fasthttp's RequestCtx for adaptor-served
// requests. Unlike fasthttp's internal fakeAddrer (installed by
// RequestCtx.Init), whose Write panics, it silently discards writes so that
// interim responses written directly to the connection (e.g. a 103 from
// SendEarlyHints) degrade gracefully: the final response is still delivered
// through the http.ResponseWriter copy-back. It records a Close, as c.Drop and
// c.End make, and whether a final response was written before it, as c.End does.
type noopConn struct {
	remoteAddr net.Addr
	localAddr  net.Addr // the address net/http's server took the connection on, nil when it names none
	closed     atomic.Bool
	answered   atomic.Bool
}

func (c *noopConn) reset(remoteAddr, localAddr net.Addr) {
	c.remoteAddr = remoteAddr
	c.localAddr = localAddr
	c.closed.Store(false)
	c.answered.Store(false)
}

// dropped reports whether the handler closed the connection without writing a response to it.
func (c *noopConn) dropped() bool {
	return c.closed.Load() && !c.answered.Load()
}

// tlsNoopConn is the connection handed to fasthttp for a request net/http
// served over TLS; fasthttp detects TLS by a ConnectionState method.
type tlsNoopConn struct {
	noopConn
	state tls.ConnectionState
}

func (c *tlsNoopConn) ConnectionState() tls.ConnectionState {
	return c.state
}

// Handshake is a no-op; net/http already performed the real one.
func (*tlsNoopConn) Handshake() error {
	return nil
}

func (*noopConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c *noopConn) Write(p []byte) (int, error) {
	if !c.closed.Load() && isFinalResponse(p) {
		c.answered.Store(true)
	}
	return len(p), nil
}

func (c *noopConn) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *noopConn) LocalAddr() net.Addr {
	if c.localAddr == nil {
		return &net.TCPAddr{}
	}
	return c.localAddr
}

func (c *noopConn) RemoteAddr() net.Addr {
	if c.remoteAddr == nil {
		return &net.TCPAddr{}
	}
	return c.remoteAddr
}

func (*noopConn) SetDeadline(time.Time) error      { return nil }
func (*noopConn) SetReadDeadline(time.Time) error  { return nil }
func (*noopConn) SetWriteDeadline(time.Time) error { return nil }

// isFinalResponse reports whether p begins with the status line of a response other than an interim one (1xx but 101).
func isFinalResponse(p []byte) bool {
	const prefix = "HTTP/"
	if len(p) < len(prefix) || string(p[:len(prefix)]) != prefix {
		return false
	}
	sp := bytes.IndexByte(p, ' ')
	if sp < 0 || len(p) < sp+4 {
		return false
	}
	status := p[sp+1 : sp+4]
	return status[0] != '1' || string(status) == "101"
}

// tcpAddrBuf co-locates a net.TCPAddr with the storage for its IP so the
// common "ip:port" remote address form costs one allocation instead of two
// (one for the address, one for the IP slice).
//
// The buffer is deliberately not pooled: RemoteAddr()/RemoteIP() hand this
// value to user code, which may legitimately keep it past the handler — an
// async access log, a connection registry — so every request gets its own.
type tcpAddrBuf struct {
	addr net.TCPAddr
	ip   [16]byte
}

// newTCPAddr returns a TCPAddr backed by inline IP storage. The IP slice is
// capped at its length so appending to it allocates instead of writing into
// the rest of the buffer.
func newTCPAddr(ip []byte, port int, zone string) *net.TCPAddr {
	buf := &tcpAddrBuf{}
	n := copy(buf.ip[:], ip)
	buf.addr.IP = buf.ip[:n:n]
	buf.addr.Port = port
	buf.addr.Zone = zone
	return &buf.addr
}

// pooledCtx bundles the RequestCtx with the per-request scratch space it
// needs (the noopConn handed to fasthttp, the io.LimitedReader used to
// bound the request body, the URI the host is checked with), so a single
// pool entry serves them all and the request path stays allocation-free. The
// conn comes first to keep the struct's trailing pointer span minimal (govet
// fieldalignment).
type pooledCtx struct {
	conn     noopConn
	tlsConn  tlsNoopConn
	lr       io.LimitedReader
	fctx     fasthttp.RequestCtx
	received []byte
	uri      fasthttp.URI
	probe    [1]byte // takes the read that reports the end of a body, see readDeclared
}

var ctxPool = sync.Pool{
	New: func() any {
		return new(pooledCtx)
	},
}

// reset resets p once its request was answered, as fasthttp's server resets a ctx then, and not when the pool hands
// it to another request, if it ever does: the values of the request are closed when the request ends, and a ctx that
// waits in the pool holds nothing of the request before, not its values, its bodies or its context, nor its address
// or the state of its TLS connection.
//
// The request first, as fasthttp's server resets them: that closes the values the request left on it, and what a
// value still writes to the response as it is closed must not be in the response of another request.
func (p *pooledCtx) reset() {
	// Set by the Fiber context. Cleared as fasthttp's server clears them, so that the body buffers go back to their pools.
	p.fctx.Request.KeepBodyBuffer = false
	p.fctx.Response.KeepBodyBuffer = false
	p.fctx.Request.Reset()
	p.fctx.Response.Reset()
	// After the values, which may still read the addresses and the TLS state as they are closed.
	p.conn.remoteAddr, p.conn.localAddr = nil, nil
	p.tlsConn.remoteAddr, p.tlsConn.localAddr = nil, nil
	p.tlsConn.state = tls.ConnectionState{}
}

// resetAfterHandler resets p for a request whose net/http handler outlived the response: the hold is the first value of
// the request, and its Close waits for the handler before any other value is closed and before anything of the request
// is given up. It runs on a goroutine of its own, where the panic of a value's Close would end the process and not the
// one exchange net/http's server ends for a panic in handlerFunc, so it is logged with its stack and goes no further.
func (p *pooledCtx) resetAfterHandler() {
	defer func() {
		if rec := recover(); rec != nil {
			log.Errorw("panic recovered in the reset of a request", "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	p.reset()
}

// disabledLogger is shared: it is stateless, and reusing one value keeps
// the logger interface conversion off the per-request path.
var disabledLogger = &disableLogger{}

// LocalContextKey is the key used to store the user's context.Context in the fasthttp request context.
// Adapted http.Handler functions can retrieve this context using r.Context().Value(adaptor.LocalContextKey)
var localContextKey = &struct{}{}

const (
	bufferSize = 32 * 1024

	// maxHeaderScratch bounds the header staging buffers that are returned to
	// the pool.
	maxHeaderScratch = 16 * 1024

	// maxClearedNames is the most names clearCopiedHeaders deletes one by one:
	// each Del scans every line the request still holds.
	maxClearedNames = 64
)

var bufferPool = sync.Pool{
	New: func() any {
		return new([bufferSize]byte)
	},
}

// headerScratchPool holds the staging buffers used to pack response header
// keys and values into a single string per response.
var headerScratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
}

// copyBody streams src into dst using a pooled buffer. io.Copy would
// allocate a fresh 32 KiB buffer on every call because neither an
// io.LimitedReader nor fasthttp's body writer implements the
// WriterTo/ReaderFrom shortcuts it looks for.
func copyBody(dst io.Writer, src io.Reader) (int64, error) {
	bufPtr, ok := bufferPool.Get().(*[bufferSize]byte)
	if !ok {
		panic(fmt.Errorf("failed to type-assert to *[%d]byte", bufferSize))
	}
	defer bufferPool.Put(bufPtr)

	n, err := io.CopyBuffer(dst, src, bufPtr[:])
	return n, err //nolint:wrapcheck // the caller maps this onto a status code
}

// minBodyGrowth is the least capacity growBody gives a buffer, so that a body far longer than declared is not read a
// few bytes at a time.
const minBodyGrowth = 512

// readDeclared reads body, which declares its length, into the buffer of req's body, and returns how many bytes it
// read: no more than limit. It reads straight into that buffer and sizes it by the declared length, where copyBody
// goes through the copy buffer and leaves the growing to append, which for a megabyte allocates five times that in
// buffers it outgrows, unless the pool happens to hold one that large.
//
// The declared length is a hint and no more. A handler in front may have replaced the body and left the length, as
// one that decompresses does, so the body is read to its end, shorter or longer than declared. Nor is the declared
// length allocated up front, which a client could then have the server do for the price of a header: the buffer
// starts no larger than the copy buffer, and doubles as the bytes arrive until it has the declared length.
//
// The buffer is given that length exactly, not a byte more for the read that reports the end: fasthttp's pool drops a
// buffer larger than the bodies it mostly holds, which a body of 4096 bytes in 4097 would be every time. probe, a
// byte of scratch, takes that read instead.
func readDeclared(req *fasthttp.Request, body io.Reader, probe []byte, declared, limit int64) (int64, error) {
	buf := req.SwapBody(nil)[:0] // the buffer of the request's body, which fasthttp pools
	if first := min(declared, bufferSize); int64(cap(buf)) < first {
		buf = make([]byte, 0, first)
	}

	var err error
	for err == nil && int64(len(buf)) < limit {
		if len(buf) == cap(buf) && int64(len(buf)) < declared {
			buf = growBody(buf, declared, limit)
		}
		end := cap(buf)
		if int64(end) > limit {
			end = int(limit)
		}
		// The buffer, or once it is full of a body that has its declared length, and so most likely ends here,
		// the probe: Read is never handed an empty slice, and only a body longer than declared grows the buffer.
		into := buf[len(buf):end]
		if len(into) == 0 {
			into = probe[:1]
		}
		var n int
		n, err = body.Read(into)
		switch {
		case n <= 0:
		case len(buf) < cap(buf):
			buf = buf[:len(buf)+n]
		default:
			buf = append(growBody(buf, declared, limit), probe[:n]...)
		}
	}
	// On an error as well: the buffer taken out above goes back into the request, and with it into the pool.
	req.SwapBody(buf)
	if err == io.EOF { // by identity, as io.Copy tells the end of what it reads from an error
		err = nil
	}
	return int64(len(buf)), err // the caller maps this onto a status code
}

// growBody returns buf, which is full and shorter than limit, with twice its capacity, though no more than declared
// while buf is shorter than that, nor than limit: the buffer ends up with the length the request declared when the
// body has it, and limit is the most that is read.
func growBody(buf []byte, declared, limit int64) []byte {
	size := max(2*int64(cap(buf)), minBodyGrowth)
	if int64(len(buf)) < declared {
		size = min(size, declared)
	}
	grown := make([]byte, len(buf), min(size, limit))
	copy(grown, buf)
	return grown
}

// copyResponseHeaders copies the fasthttp response headers onto the net/http
// header map.
//
// A plain dst.Add(string(k), string(v)) loop allocates a string per key, a
// string per value and a one-element slice per header. Instead every key and
// value is packed into a single string that the map entries re-slice, and the
// single-valued entries share one []string backing array, so the whole
// copy-back costs two allocations no matter how many headers the response
// carries.
//
// What net/http code in front set in dst goes out next to the fields of src, except for a field that holds a single
// value, which src replaces as a net/http handler would: a sender must not send one twice (RFC 9110 Section 5.3).
func copyResponseHeaders(dst http.Header, src *fasthttp.ResponseHeader) {
	if len(dst[fiber.HeaderContentType]) > 0 {
		src.SetNoDefaultContentType(true) // the default is none the app chose, so the type set in front stays
	}

	bufPtr, ok := headerScratchPool.Get().(*[]byte)
	if !ok {
		panic(errors.New("failed to type-assert to *[]byte"))
	}

	buf := (*bufPtr)[:0]
	count := 0
	for k, v := range src.All() {
		buf = append(buf, k...)
		buf = append(buf, v...)
		count++
	}

	var packed string
	if len(buf) > 0 {
		packed = string(buf)
	}

	// Keep oversized scratch out of the pool so one huge response does not
	// pin a large buffer for the lifetime of the process.
	if cap(buf) <= maxHeaderScratch {
		*bufPtr = buf
		headerScratchPool.Put(bufPtr)
	}

	if count == 0 {
		return
	}

	// Backing array for the single-valued entries, allocated on first use so
	// a response whose headers all merge into existing entries pays nothing.
	// Each entry gets a full slice expression so a later Add on it grows into
	// a fresh array instead of overwriting the neighboring entry.
	var vals []string

	off := 0
	for k, v := range src.All() {
		// Defensive: both passes always see the same headers, but never
		// slice out of range if that assumption is ever broken.
		if off+len(k)+len(v) > len(packed) {
			dst.Add(string(k), string(v))
			continue
		}

		key := textproto.CanonicalMIMEHeaderKey(packed[off : off+len(k)])
		off += len(k)
		val := packed[off : off+len(v)]
		off += len(v)

		if existing, found := dst[key]; found && !isSingleValue(key) {
			dst[key] = append(existing, val)
			continue
		}

		if vals == nil {
			vals = make([]string, 0, count)
		} else if len(vals) == cap(vals) {
			dst[key] = []string{val}
			continue
		}

		i := len(vals)
		vals = append(vals, val)
		dst[key] = vals[i : i+1 : i+1]
	}
}

// isSingleValue reports whether the response field key, in canonical spelling, holds one value and is no list.
func isSingleValue(key string) bool {
	switch key {
	case "Etag", // as net/http spells it
		fiber.HeaderAccessControlAllowCredentials, fiber.HeaderAccessControlAllowOrigin,
		fiber.HeaderAccessControlMaxAge, fiber.HeaderAge, fiber.HeaderContentDisposition, fiber.HeaderContentLength,
		fiber.HeaderContentLocation, fiber.HeaderContentRange, fiber.HeaderContentType, fiber.HeaderDate,
		fiber.HeaderExpires, fiber.HeaderLastModified, fiber.HeaderLocation, fiber.HeaderRetryAfter,
		fiber.HeaderServer, fiber.HeaderStrictTransportSecurity:
		return true
	default:
		return false
	}
}

// trailersNeedChunks reports whether resp, whose body it holds whole, has to go out without the length a handler set
// for it: it announces trailer fields, which follow a chunked body, and a Content-Length leaves net/http no chunks to
// write on HTTP/1.1, so that it sends none of them. fasthttp's server decides it the same way, and likewise keeps
// the length where no chunk is written: for a HEAD request, and for a request that is not HTTP/1.1, as HTTP/1.0 has
// no chunks and HTTP/2 carries both. With a status that has no body, net/http sends no length either way.
func trailersNeedChunks(r *http.Request, resp *fasthttp.Response) bool {
	http11 := r.ProtoMajor == 1 && r.ProtoMinor >= 1
	return http11 && r.Method != http.MethodHead && len(resp.Header.PeekTrailerKeys()) > 0
}

// copyResponseTrailers hands dst the trailer fields of src once the body was written to its end, each under
// http.TrailerPrefix, which net/http takes for a trailer field set after the header was written: those the Trailer
// field announced, and those added as the response ends, as a net/http handler the app adapts may add them. fasthttp
// keeps the values of trailer fields apart from the header fields, so All, which the header is copied with, yields the
// announcement and none of them, and Fiber's server writes them after the last chunk.
//
// The values are copied: net/http writes them once the handler has returned, and the response is reset by then.
func copyResponseTrailers(dst http.Header, src *fasthttp.ResponseHeader) {
	for _, key := range src.PeekTrailerKeys() {
		values := src.PeekAllTrailer(utils.UnsafeString(key))
		if len(values) == 0 {
			continue // announced and never set: Fiber's server writes no line for it either
		}
		owned := make([]string, len(values))
		for i, v := range values {
			owned[i] = string(v)
		}
		dst[http.TrailerPrefix+textproto.CanonicalMIMEHeaderKey(string(key))] = owned
	}
}

var (
	ErrRemoteAddrEmpty   = errors.New("remote address cannot be empty")
	ErrRemoteAddrTooLong = errors.New("remote address too long")
)

// HTTPHandlerFunc wraps net/http handler func to fiber handler
func HTTPHandlerFunc(h http.HandlerFunc) fiber.Handler {
	return HTTPHandler(h)
}

// HTTPHandler wraps net/http handler to fiber handler. The handler's request carries the path values of the route
// (r.PathValue), its path as r.Pattern, and a context that answers with c.Locals and the values of c.Context() and ends
// when the handler returns (see requesthold.Context).
func HTTPHandler(h http.Handler) fiber.Handler {
	handler := requesthold.NewEndpointHandler(h)
	return func(c fiber.Ctx) error {
		return serveRouted(c, handler)
	}
}

// HTTPHandlerWithContext is like HTTPHandler, but additionally stores Fiber’s user context in the request context,
// so that LocalContextFromHTTPRequest returns it. Its values are in r.Context() with any of the adaptors.
func HTTPHandlerWithContext(h http.Handler) fiber.Handler {
	handler := requesthold.NewEndpointHandler(h)
	return func(c fiber.Ctx) error {
		// Store the Fiber user context (c.Context()) in the fasthttp request context
		// so adapted net/http handlers can retrieve it via adaptor.LocalContextFromHTTPRequest(r)
		c.RequestCtx().SetUserValue(localContextKey, c.Context())

		return serveRouted(c, handler)
	}
}

// serveRouted runs handler on the routed request line (see wiretarget.Serve).
func serveRouted(c fiber.Ctx, handler fasthttp.RequestHandler) error {
	if err := bufferBodyStream(c); err != nil {
		return err
	}
	offer := offerRoute(c)
	outcome := wiretarget.Serve(c, handler)
	requesthold.Withdraw(c.RequestCtx())
	if err := offer.Failure(); err != nil { // the handler panicked
		return err
	}
	switch outcome {
	case wiretarget.BadRequest: // as net/http's server answers a "%" that begins no escape
		return fiber.ErrBadRequest
	case wiretarget.NotFound:
		return fiber.ErrNotFound
	default:
		return nil
	}
}

// offerRoute leaves c.Context() and the route c runs, its path as the pattern and its params as the path values, for
// the net/http handler about to run on the request (see requesthold.Offer), and returns the offer.
func offerRoute(c fiber.Ctx) *requesthold.Context {
	var (
		pattern string
		names   []string
	)
	if route := currentRoute(c); route != nil {
		pattern, names = route.Path, route.Params
	}
	return requesthold.Offer(c, c.App(), pattern, names, appconfig.Of(c.App()).UnescapePath)
}

// offerParams is offerRoute for a middleware, which is given no pattern: the route that serves the request is not
// chosen yet, as for a middleware in front of a ServeMux.
func offerParams(c fiber.Ctx) *requesthold.Context {
	var names []string
	if route := currentRoute(c); route != nil {
		names = route.Params
	}
	return requesthold.Offer(c, c.App(), "", names, appconfig.Of(c.App()).UnescapePath)
}

// currentRoute returns the route c runs, or nil for a context that runs none, for which Route would build one out of
// the request path.
func currentRoute(c fiber.Ctx) *fiber.Route {
	if c.Matched() || c.IsMiddleware() {
		return c.Route()
	}
	return nil
}

// bufferBodyStream applies BodyLimit to a streamed body, which fasthttpadaptor would read whatever its size.
func bufferBodyStream(c fiber.Ctx) error {
	req := c.Request()
	if !req.IsBodyStream() {
		return nil
	}
	// The server's limit is BodyLimit; Config() would copy the whole struct per request.
	if err := bodystream.Buffer(req, c.App().Server().MaxRequestBodySize); err != nil {
		var fe *fiber.Error
		switch {
		case errors.Is(err, fasthttp.ErrBodyTooLarge):
			return fiber.ErrRequestEntityTooLarge
		case errors.As(err, &fe): // a stream that fails with a status keeps it
			return fe
		}
		return fiber.ErrBadRequest
	}
	return nil
}

// LocalContextFromHTTPRequest extracts the Fiber user context previously stored into r.Context() by the adaptor.
func LocalContextFromHTTPRequest(r *http.Request) (context.Context, bool) {
	if r == nil {
		return nil, false
	}

	ctx, err := r.Context().Value(localContextKey).(context.Context)
	return ctx, err
}

// ConvertRequest converts a fiber.Ctx to a http.Request.
// forServer should be set to true when the http.Request is going to be passed to a http.Handler.
//
// The request is built from the path the router matched (see
// wiretarget.Routed), which the request line is set to; the returned request's
// URL and RequestURI alias that line's storage, as they do in fasthttpadaptor,
// so it is left in place. A routed path fasthttp would read as an authority
// rather than a path (see wiretarget.ParsesAsPath) is answered with
// fiber.ErrBadRequest instead of being set, since the request's host would
// then be read out of it; so is one holding a forged escape (see
// wiretarget.HasForgedEscape), which URL.Path would decode into a segment the
// router never matched, and one holding a "%" that begins no escape (see
// wiretarget.HasStrayPercent), as net/http's server answers it: URL.Path
// would be the same for "/100%" and "/100%25", which the router keeps apart.
// A streamed body over the app's BodyLimit returns
// fiber.ErrRequestEntityTooLarge. The lines of a repeated header are in the
// order they were received. The request is given what the request of an
// adapted handler is: the params of the route as path values, its path as
// the pattern unless c runs a middleware, and a context that answers with
// c.Locals as they are now, then with c.Context(), and that never ends.
func ConvertRequest(c fiber.Ctx, forServer bool) (*http.Request, error) {
	if wiretarget.StrayPercent(c) {
		return nil, fiber.ErrBadRequest
	}
	target := wiretarget.Routed(c)
	if !wiretarget.ParsesAsPath(target, c.Request().Header.Host()) || wiretarget.HasForgedEscape(target) {
		return nil, fiber.ErrBadRequest
	}
	if err := bufferBodyStream(c); err != nil {
		return nil, err
	}
	wiretarget.SetTarget(c, target)
	var req http.Request
	if err := fasthttpadaptor.ConvertRequest(c.RequestCtx(), &req, forServer); err != nil {
		return nil, err //nolint:wrapcheck // This must not be wrapped
	}
	fieldname.OrderValues(fieldname.Received(c.Request()), req.Header)
	attachRoute(c, &req)
	return &req, nil
}

// attachRoute gives r, which ConvertRequest built of the request on c, what offerRoute and offerParams leave the
// request of an adapted handler (see requesthold.Attach): the params of the route c runs as path values, its path as
// the pattern unless c runs a middleware, and a context of c.Locals and c.Context().
func attachRoute(c fiber.Ctx, r *http.Request) {
	var (
		pattern string
		names   []string
	)
	if route := currentRoute(c); route != nil {
		names = route.Params
		if !c.IsMiddleware() {
			pattern = route.Path
		}
	}
	requesthold.Attach(c, r, pattern, names, appconfig.Of(c.App()).UnescapePath)
}

// CopyContextToFiberContext copies the values of context.Context to a fasthttp.RequestCtx.
// This function safely handles struct fields, using unsafe operations only when necessary for unexported fields.
//
// Deprecated: This function uses reflection and unsafe pointers; consider using explicit context passing.
func CopyContextToFiberContext(src any, requestContext *fasthttp.RequestCtx) {
	copyContextValues(src, requestContext, make(map[visitedContext]struct{}))
}

// visitedContext identifies a context already walked. The address alone would
// not: an embedded first field shares the address of the struct holding it, and
// context's own types nest that way.
type visitedContext struct {
	typ reflect.Type
	ptr uintptr
}

// copyContextValues walks the chain to its end, stopping only where it would
// repeat itself. A chain that points back at a context already walked is a
// cycle; depth cannot tell one from a legitimately deep middleware stack, whose
// outermost values a bound would silently drop. Every cycle runs through a
// pointer — a struct cannot contain itself by value — so remembering those is
// enough.
func copyContextValues(src any, requestContext *fasthttp.RequestCtx, seen map[visitedContext]struct{}) {
	if requestContext == nil {
		return
	}
	// The context the adaptor gave the request holds the locals the walk would copy back onto themselves, and
	// c.Context(), whose values are no locals.
	if requesthold.IsContext(src) {
		return
	}

	v := reflect.ValueOf(src)
	if !v.IsValid() {
		return
	}
	// Deref pointer chains
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		visited := visitedContext{typ: v.Type(), ptr: v.Pointer()}
		if _, walked := seen[visited]; walked {
			return
		}
		seen[visited] = struct{}{}
		v = v.Elem()
	}
	t := v.Type()
	if t.Kind() != reflect.Struct {
		return
	}
	// Ensure addressable for safe unsafe-access of unexported fields
	if !v.CanAddr() {
		tmp := reflect.New(t)
		tmp.Elem().Set(v)
		v = tmp.Elem()
	}
	contextValues := v
	contextKeys := t

	var lastKey any
	for i := 0; i < contextValues.NumField(); i++ {
		reflectValue := contextValues.Field(i)
		reflectField := contextKeys.Field(i)

		if reflectField.Name == "noCopy" {
			break
		}

		// Avoid unsafe access for unexported fields; use safe reflection where possible
		if !reflectValue.CanInterface() {
			/* #nosec */
			reflectValue = reflect.NewAt(reflectValue.Type(), unsafe.Pointer(reflectValue.UnsafeAddr())).Elem()
		}

		switch reflectField.Name {
		case "key":
			lastKey = reflectValue.Interface()
			continue
		case "val":
			if lastKey != nil {
				requestContext.SetUserValue(lastKey, reflectValue.Interface())
				lastKey = nil
			}
			continue
		}

		// Any other context-typed field carries the parent chain; parents are
		// copied first, so a child's value for the same key wins.
		if parent, ok := contextOf(reflectValue); ok {
			copyContextValues(parent, requestContext, seen)
		}
	}
}

// contextOf returns the context a struct field holds, as an interface, a pointer or an embedded struct.
func contextOf(v reflect.Value) (context.Context, bool) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil, false
		}
		if ctx, ok := reflect.TypeAssert[context.Context](v); ok {
			return ctx, true
		}
	case reflect.Struct:
		// A pointer's method set contains the value's, so the addressable form
		// answers for both receiver kinds; a value this walk cannot address
		// still answers for value receivers.
		val := v
		if v.CanAddr() {
			val = v.Addr()
		}
		if ctx, ok := reflect.TypeAssert[context.Context](val); ok {
			return ctx, true
		}
	default:
	}
	return nil, false
}

// framingHeaders delimit and address the message rather than describe what it
// carries, and are excluded from the snapshot and the clear: the wrapped
// middleware sees a copy, so clearing one corrupts the body still being read.
//
// Connection is not among them. It frames the hop rather than the body, and
// naming which fields are hop-by-hop is something middleware rewrites — dropping
// that edit left the handler reading the client's own list. fasthttp re-derives
// its close flag when the line is written back, so the round trip keeps it.
var framingHeaders = [...]string{
	fiber.HeaderHost,
	fiber.HeaderContentLength,
	fiber.HeaderTransferEncoding,
}

// headerPair is one owned copy of a header line taken from the converted
// net/http request.
type headerPair struct {
	key   string
	value string
}

// snapshotHeaders copies the non-framing headers of the converted request into
// owned strings. fasthttpadaptor builds r.Header with b2s, so its keys and values
// alias buffers the fiber header owns — writing back in place corrupted them.
func snapshotHeaders(h http.Header) []headerPair {
	// One entry per field line, not per name: len(h) regrows the slice for
	// every multi-valued header, which is what these tend to be.
	lines := 0
	for _, vals := range h {
		lines += len(vals)
	}

	pairs := make([]headerPair, 0, lines)
	for key, vals := range h {
		if isFramingHeader(key) {
			continue
		}
		ownedKey := strings.Clone(key)
		for _, v := range vals {
			pairs = append(pairs, headerPair{key: ownedKey, value: strings.Clone(v)})
		}
	}
	return pairs
}

// clearCopiedHeaders deletes every non-framing header from the fiber request so
// the copy that follows rebuilds the set as the wrapped middleware left it.
// Set-then-Add cannot: Set replaces only the first entry, and removals never did.
func clearCopiedHeaders(req *fasthttp.Request) {
	fhdr := &req.Header
	// Not sized from fhdr.Len(): that counts by walking every header, so
	// pre-sizing would traverse them twice — and the walk also joins the
	// cookies into one line, on a per-request path.
	var (
		removed []string
		over    bool
	)
	// Trailer fields first: All never names them, and deleting Trailer would move
	// them into the header section, where r.Header.Del never reached them.
	for _, key := range fhdr.PeekTrailerKeys() {
		removed = append(removed, string(key))
	}
	for key := range fhdr.All() {
		name := utils.UnsafeString(key)
		if isFramingHeader(name) {
			continue
		}
		// A client chooses how many names there are, and n Dels cost n*n/2 comparisons.
		if over = len(removed) >= maxClearedNames; over {
			break
		}
		// Repeated names are Del'd repeatedly; Del removes every line at once, so
		// the second finds nothing. Skipping it costs more — a slices.Contains scan
		// measured 17% slower at twenty headers and 61% at a hundred.
		removed = append(removed, string(key))
	}

	if over {
		resetCopiedHeaders(req)
		return
	}
	for _, name := range removed {
		fhdr.Del(name)
	}
}

// resetCopiedHeaders is clearCopiedHeaders in one pass, as fieldname.ClearTrailers is for a trailer section: the
// header is reset, and the request line and the framing headers are put back.
func resetCopiedHeaders(req *fasthttp.Request) {
	h := &req.Header
	tmp := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(tmp)
	saved := &tmp.Header
	h.CopyTo(saved)
	// Reset empties the received block, which the forwarding order is read from.
	if raw := h.RawHeaders(); len(raw) > 0 {
		block := slices.Clone(raw)
		fieldname.SetReceived(req, &block)
	}

	// Reset clears the setting.
	disabled := h.NormalizingDisabled()
	h.Reset()
	if disabled {
		h.DisableNormalizing()
	}
	h.SetMethodBytes(saved.Method())
	h.SetRequestURIBytes(saved.RequestURI())
	h.SetProtocolBytes(saved.Protocol())
	if length := saved.ContentLength(); length < 0 {
		// The Transfer-Encoding line this adds is not the stored one, which follows.
		h.SetContentLength(length)
		h.Del(fiber.HeaderTransferEncoding)
	}
	for k, v := range saved.All() {
		switch name := utils.UnsafeString(k); {
		case !isFramingHeader(name):
			// Cleared: the copy that follows rebuilds it.
		case utils.EqualFold(name, fiber.HeaderTransferEncoding):
			// As stored: Add drops the framing field.
			h.DisableSpecialHeader()
			h.AddBytesKV(k, v)
			h.EnableSpecialHeader()
		default:
			h.AddBytesKV(k, v)
		}
	}
}

// announcesTooMany reports whether the values of a Trailer field name more than fieldname.MaxTrailers fields,
// counted by their commas, which is never fewer than the names.
func announcesTooMany(vals []string) bool {
	n := 0
	for _, v := range vals {
		if n += strings.Count(v, ",") + 1; n > fieldname.MaxTrailers {
			return true
		}
	}
	return false
}

func isFramingHeader(name string) bool {
	for _, h := range framingHeaders {
		if utils.EqualFold(name, h) {
			return true
		}
	}
	return false
}

// HTTPMiddleware wraps net/http middleware to fiber middleware. The Fiber handlers behind it run after the middleware
// has returned, so what it does around its call to next (a deferred recover, a replaced r.Body, a deadline) misses them.
// The context of its request lasts until they have returned as well.
func HTTPMiddleware(mw func(http.Handler) http.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		var (
			mu              sync.Mutex
			next            bool
			connectionClose bool
			returned        bool
		)
		nextHandler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if returned {
				// The middleware flushed or hijacked before calling next, so the
				// Fiber context is no longer ours.
				return
			}
			next = true

			freq := c.Request()
			fhdr := &freq.Header

			// Snapshot before mutating: fasthttpadaptor fills r.Header with b2s views
			// into fhdr's storage, so every Set, Del or SetHost below rewrites bytes the
			// remaining entries point at. The method/URI/host writes follow for that.
			pairs := snapshotHeaders(r.Header)
			// Rewritten in buffers of its own: a value read before the middleware, keyauth's token say, keeps its bytes.
			fieldname.Detach(fhdr)

			fhdr.SetMethod(r.Method)
			// r.Host is a view of the URI's host, which SetRequestURI makes
			// fasthttp parse again, from the Host header for a target that is
			// a path: copy it first, or the host written back below is the
			// header's rather than the one r carried.
			var hostBuf [64]byte
			host := append(hostBuf[:0], r.Host...)
			// A rewrite of r.URL (http.StripPrefix) leaves RequestURI untouched; route the URL.
			requestURI := r.RequestURI
			newPath := ""
			if r.URL != nil {
				if rewritten := r.URL.RequestURI(); rewritten != "" && rewritten != requestURI {
					requestURI = rewritten
					// Clone now: r.URL aliases the storage SetRequestURI overwrites.
					newPath = strings.Clone(r.URL.EscapedPath())
				}
			}
			// The Host header goes first: a target that begins with "//" is a path read with it, which the
			// rewrite may have left holding "://" (wiretarget.RestoreTarget reads it as one, as Reset does).
			fhdr.SetHostBytes(host)
			wiretarget.RestoreTarget(c.RequestCtx(), requestURI)
			freq.URI().SetHostBytes(host)
			// Only a genuine rewrite re-routes. The decoded path differs from the raw
			// one for every escaped or non-canonical request, and overriding it there
			// re-buckets the tree, resuming the chain past middleware that already ran.
			if newPath != "" && newPath != c.Path() {
				c.Path(newPath)
			}

			// Remove all cookies before setting, see https://github.com/valyala/fasthttp/pull/1864
			fhdr.DelAllCookies()
			clearCopiedHeaders(freq)
			// Connection lives in a slot of its own, so a second Add replaces the
			// first rather than appending: net/http represents a combined value as
			// several entries, and ["keep-alive", "X-Internal"] arrived as
			// "X-Internal" alone — dropping the token that marks a field hop-by-hop,
			// which a proxy downstream would then forward. ["close", …] lost the
			// close signal the same way. A recipient may combine field lines with
			// commas (RFC 9110 §5.3), so they are joined and set once.
			var connection []string
			for _, p := range pairs {
				if utils.EqualFold(p.key, fiber.HeaderConnection) {
					connection = append(connection, p.value)
					continue
				}
				fhdr.Add(p.key, p.value)
			}
			if len(connection) > 0 {
				joined := strings.Join(connection, ", ")
				fhdr.Set(fiber.HeaderConnection, joined)
				// RFC 9110 Section 7.6.1 matches connection options
				// case-insensitively.
				if headerlist.ContainsFold(joined, "close") {
					// Set raises fasthttp's request flag for a close token anywhere
					// in the list and keeps the complete list for Peek, which is how
					// a proxy downstream learns what to strip. The server read that
					// flag before calling the handler, though, so the instruction is
					// carried separately and moved to the response below.
					connectionClose = true
				}
			}
			CopyContextToFiberContext(r.Context(), c.RequestCtx())
		})

		// The middleware reads the path the router matched (see
		// wiretarget.Routed), not the request line as it arrived: a guard on
		// r.URL.Path has to see the "/admin/x" that "/a/../admin/x" was routed
		// as. Escaped slashes are handed on, in r.URL.RawPath, so a Fiber
		// route behind the middleware still receives its "%2F". A path
		// fasthttp would read as an authority rather than a path (see
		// wiretarget.ParsesAsPath) is refused: set as the request line, it
		// would become the host of both the net/http request and the Fiber
		// request behind the middleware. So is a path holding a forged
		// escape (see wiretarget.HasForgedEscape), which URL.Path would
		// decode into a segment the router never matched, and one holding a
		// "%" that begins no escape (see wiretarget.HasStrayPercent), as
		// net/http's server answers it.
		if wiretarget.StrayPercent(c) {
			return fiber.ErrBadRequest
		}
		target := wiretarget.Routed(c)
		if !wiretarget.ParsesAsPath(target, c.Request().Header.Host()) || wiretarget.HasForgedEscape(target) {
			return fiber.ErrBadRequest
		}
		if err := bufferBodyStream(c); err != nil {
			return err
		}
		wiretarget.SetTarget(c, target)
		// Call the adaptor directly: HTTPHandler would wrap it in a second closure that has to be
		// built on every request, and its error result is always nil. A middleware that flushes
		// keeps running after this handler returned, so it is held like the handlers are
		// (see requesthold).
		offer := offerParams(c)
		// As under net/http, what the middleware tied to its context, a transaction say, lasts for what runs behind next.
		offer.Share()
		defer offer.Release()
		requesthold.NewFastHTTPHandler(mw(nextHandler))(c.RequestCtx())
		requesthold.Withdraw(c.RequestCtx())

		mu.Lock()
		returned = true
		ranNext, closeConnection := next, connectionClose
		mu.Unlock()

		if err := offer.Failure(); err != nil { // the middleware panicked: the handlers behind it do not run
			return err
		}

		var err error
		if ranNext {
			err = c.Next()
		}

		// A handler timeout.New gave up on may still write the response, and the timeout response closes the
		// connection by itself.
		if closeConnection && !answer.Of(c.IsAbandoned(), c.RequestCtx()).TimedOut() {
			// The close instruction has to go on the response to have any effect:
			// fasthttp stores the request flag before calling the handler and never
			// reads it again, whereas the response flag is what the server consults
			// once the handler returns.
			//
			// Applied on the way out, because a single flag stands for the whole
			// response and the downstream chain can clear it: a handler resetting
			// the response, or setting a Connection value of its own, left the
			// connection reused despite the rewrite that asked for it to close.
			c.Response().Header.SetConnectionClose()
		}
		return err
	}
}

// FiberHandler wraps fiber handler to net/http handler
func FiberHandler(h fiber.Handler) http.Handler {
	return FiberHandlerFunc(h)
}

// FiberHandlerFunc wraps fiber handler to net/http handler func
func FiberHandlerFunc(h fiber.Handler) http.HandlerFunc {
	return handlerFunc(fiber.New(), h)
}

// FiberApp wraps fiber app to net/http handler func
func FiberApp(app *fiber.App) http.HandlerFunc {
	return handlerFunc(app)
}

func isUnixNetwork(network string) bool {
	return network == "unix" || network == "unixgram" || network == "unixpacket"
}

// parseDecimalPort parses a purely numeric port string. Anything else —
// signs, service names like "http", overflow — reports ok=false so the
// caller falls back to net.ResolveTCPAddr, which handles the long tail.
func parseDecimalPort(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	port := 0
	for i := 0; i < len(s); i++ {
		d := s[i] - '0'
		if d > 9 {
			return 0, false
		}
		port = port*10 + int(d)
	}
	return port, port <= 65535
}

func resolveRemoteAddr(remoteAddr string, localAddr any) (net.Addr, error) {
	if addr, ok := localAddr.(net.Addr); ok && isUnixNetwork(addr.Network()) {
		return addr, nil
	}

	// Validate input to prevent malformed addresses
	if remoteAddr == "" {
		return nil, ErrRemoteAddrEmpty
	}

	// Fast path: "ip:port" literals — the only form net/http servers set on
	// Request.RemoteAddr — build the TCPAddr directly instead of going
	// through net.ResolveTCPAddr's resolver machinery. Hostnames, service
	// port names, and anything else fall through to the resolver below.
	if host, portStr, hasPort := utils.SplitHostPort(remoteAddr); hasPort {
		if port, ok := parseDecimalPort(portStr); ok {
			if ip, ok := utils.ParseIPv4(host); ok {
				a := ip.As4()
				return newTCPAddr(a[:], port, ""), nil
			}
			if ip, ok := utils.ParseIPv6(host); ok {
				a := ip.As16()
				return newTCPAddr(a[:], port, ip.Zone()), nil
			}
		}
	}

	resolved, err := net.ResolveTCPAddr("tcp", remoteAddr)
	if err == nil {
		return resolved, nil
	}

	var addrErr *net.AddrError
	if errors.As(err, &addrErr) && addrErr != nil && addrErr.Err == "missing port in address" {
		if len(remoteAddr) > 253 { // Max hostname length
			return nil, ErrRemoteAddrTooLong
		}
		remoteAddr = net.JoinHostPort(remoteAddr, "80")
		resolved, err2 := net.ResolveTCPAddr("tcp", remoteAddr)
		if err2 != nil {
			return nil, fmt.Errorf("failed to resolve TCP address after adding port: %w", err2)
		}
		return resolved, nil
	}
	return nil, fmt.Errorf("failed to resolve TCP address: %w", err)
}

// requestTarget is the request line net/http writes for r, as Request.write
// spells it: URL.RequestURI(), except for a CONNECT request whose URL has no
// path. net/http reads and writes such a request in the authority form,
// keeping the target in URL.Host, and URL.RequestURI() reads "/" for it; the
// line is then the authority, from URL.Opaque or the host, so a Fiber CONNECT
// route sees the host the request names rather than "/".
func requestTarget(r *http.Request) string {
	if r.URL == nil {
		return ""
	}
	if r.Method != http.MethodConnect || r.URL.Path != "" {
		target := r.URL.RequestURI()
		// fasthttp reads a path without its leading slash, as http.StripPrefix("/api/", h) leaves one, as an absolute URL.
		if r.URL.Opaque == "" && r.URL.Path != "*" && target[0] != '/' {
			target = "/" + target
		}
		return target
	}
	if r.URL.Opaque != "" {
		return r.URL.Opaque
	}
	if r.Host != "" {
		return r.Host
	}
	return r.URL.Host
}

// routedRequestURI returns the request line Fiber routes for r. It is
// r.RequestURI as net/http received it, so Fiber routes the bytes the client
// sent, a raw "/über" or "/a|b" included, as it would served directly. Only
// when r.URL no longer says what that line says, because a handler in front
// rewrote it as http.StripPrefix does, or when there is no such line, as for a
// request built in code, is it the line net/http would write for r.URL (see
// requestTarget). The comparison decodes the received path, since r.URL holds
// it decoded and re-escapes it its own way.
func routedRequestURI(r *http.Request) string {
	if r.URL == nil {
		return r.RequestURI
	}
	if raw := r.RequestURI; raw != "" && raw[0] == '/' {
		rawPath, rawQuery, _ := strings.Cut(raw, "?")
		if r.URL.RawQuery == rawQuery && decodesTo(rawPath, r.URL.Path) {
			return raw
		}
		return requestTarget(r)
	}
	if fromURL := requestTarget(r); fromURL != "" && fromURL != r.RequestURI {
		return fromURL
	}
	return r.RequestURI
}

// hasAmbiguousDots reports whether net/http may resolve the dot segments of the path of target to another path than Fiber
// does, which decodes them and keeps empty segments. http.ServeMux takes one spelled with an escape for a name, and any
// for a CONNECT request, whose path it does not clean. URL.Path holds an escaped slash as a slash and path.Clean drops
// empty segments first, so a ".." behind either removes another segment there.
func hasAmbiguousDots(target string, connect bool) bool { //nolint:revive // connect is what the request is, no mode
	path, _, _ := strings.Cut(target, "?")
	if strings.IndexByte(path, '%') < 0 && !strings.Contains(path, "/.") {
		return false
	}
	name, dots := 0, 0 // the bytes of the segment, decoded, and how many of them are dots
	spelled := connect // the segment holds an escaped dot, or begins or ends at an escaped slash
	uneven := false    // an empty segment or an escaped slash came before
	for i := 1; i <= len(path); i++ {
		c, escaped := byte('/'), false // the end of path ends the last segment as a slash does
		if i < len(path) {
			c = path[i]
		}
		if c == '%' && i+2 < len(path) && isHex(path[i+1]) && isHex(path[i+2]) {
			c, escaped = fromHex(path[i+1])<<4|fromHex(path[i+2]), true
			i += 2
		}
		spelled = spelled || escaped && (c == '.' || c == '/')
		if c != '/' {
			name++
			if c == '.' {
				dots++
			}
			continue
		}
		if name == dots && (dots == 1 && spelled || dots == 2 && (spelled || uneven)) {
			return true
		}
		uneven = uneven || escaped || name == 0
		name, dots, spelled = 0, 0, escaped || connect
	}
	return false
}

// hasOpaqueTarget reports whether net/http read r's request line as an opaque URL, such as "http:admin/users",
// which leaves URL.Path empty and is no request target (RFC 9112 Section 3.2). CONNECT may carry its authority there.
func hasOpaqueTarget(r *http.Request) bool {
	return r.URL != nil && r.Method != http.MethodConnect && r.URL.Opaque != "" && r.URL.Opaque[0] != '/'
}

// decodesTo reports whether raw, a path whose escapes are well formed as
// net/http requires of a request line, percent-decodes to decoded.
func decodesTo(raw, decoded string) bool {
	j := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '%' && i+2 < len(raw) && isHex(raw[i+1]) && isHex(raw[i+2]) {
			c = fromHex(raw[i+1])<<4 | fromHex(raw[i+2])
			i += 2
		}
		if j >= len(decoded) || decoded[j] != c {
			return false
		}
		j++
	}
	return j == len(decoded)
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// fromHex returns the value of the hex digit c.
func fromHex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	default:
		return c - '0'
	}
}

// appendReceived appends key's lines to dst as a received header block holds them.
func appendReceived(dst []byte, key string, vals []string) []byte {
	for _, v := range vals {
		// CR or LF would not read back as stored, so such a field, only ever set in code, keeps the stored order.
		// Two IndexByte, which the runtime vectorizes, where ContainsAny tests the value byte by byte.
		if strings.IndexByte(v, '\n') >= 0 || strings.IndexByte(v, '\r') >= 0 {
			return dst
		}
	}
	for _, v := range vals {
		dst = append(dst, key...)
		dst = append(dst, ": "...)
		dst = append(dst, v...)
		dst = append(dst, "\r\n"...)
	}
	return dst
}

// flush flushes w as http.ResponseController does; the controller, which can cost an allocation, is made only for a
// middleware's wrapper, whose Flush it finds through Unwrap.
func flush(w http.ResponseWriter) error {
	switch f := w.(type) {
	case interface{ FlushError() error }:
		return f.FlushError()
	case http.Flusher:
		f.Flush()
		return nil
	}
	return http.NewResponseController(w).Flush() //nolint:wrapcheck // the writer's own error, as the cases above
}

// rootTarget is the target a host is parsed with; shared and never written.
var rootTarget = []byte{'/'}

// contentLengthKey is the name a stored Content-Length is read under, spelled as fasthttp files it, so that the read
// on every response skips normalizing it; shared and never written.
var contentLengthKey = []byte(fiber.HeaderContentLength)

func handlerFunc(app *fiber.App, h ...fiber.Handler) http.HandlerFunc {
	// App.Config returns the config by value, so read the body limit once at
	// construction instead of copying the whole 624-byte struct on every
	// request. Fiber only writes app.config in New. The error handler is
	// deliberately not cached: App.ErrorHandler resolves a mounted sub-app's
	// handler from the request path, and that lookup belongs per request.
	maxBodySize := int64(app.Config().BodyLimit)

	return func(w http.ResponseWriter, r *http.Request) {
		// New fasthttp Ctx from pool
		pctx := ctxPool.Get().(*pooledCtx) //nolint:forcetypeassert,errcheck // not needed
		fctx := &pctx.fctx
		// The connection is net/http's, so a hijack here sends no response, whatever flag the handler sets: middleware
		// must not store or count one.
		answer.MarkHijack(fctx)
		defer func() {
			switch {
			case fctx.LastTimeoutErrorResponse() != nil || fctx.Hijacked():
				// As fasthttp's server does, a timed-out ctx is left to the handler that may still run on it. A hijack
				// stays on the ctx, which no Reset clears, so a hijacked ctx is not reused either.
			case requesthold.Pending(fctx):
				// A net/http handler flushed and outlived its response, as it does once the client has left. The reset
				// waits for it, which Fiber's server does on the goroutine of the connection; net/http's server ends
				// the exchange when this returns, so the reset is left to a goroutine. The ctx is not reused after it:
				// what the handler left running may still read a local of its request that is a view of this ctx.
				go pctx.resetAfterHandler()
			default:
				pctx.reset()
				ctxPool.Put(pctx)
			}
		}()

		// Refused as fasthttp's server refuses them: a target without a path, and a host its URI parser rejects,
		// which the next SetRequestURI (the proxy middleware, c.SendFile) would read as the path "/". So is a path whose
		// dot segments a handler in front may have read as another path.
		target := routedRequestURI(r)
		if hasOpaqueTarget(r) || hasAmbiguousDots(target, r.Method == http.MethodConnect) ||
			(r.Host != "" && pctx.uri.Parse(utils.UnsafeBytes(r.Host), rootTarget) != nil) {
			http.Error(w, utils.StatusMessage(fiber.StatusBadRequest), fiber.StatusBadRequest)
			return
		}

		// The address net/http's server took the connection on, which it leaves in the context of the request.
		localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if !ok {
			localAddr = nil
		}
		remoteAddr, err := resolveRemoteAddr(r.RemoteAddr, localAddr)
		if err != nil {
			remoteAddr = nil // Fallback to nil
		}
		noop := &pctx.conn
		var conn net.Conn = noop
		if r.TLS != nil {
			// Carry the TLS state over, so c.Scheme() and c.Secure() describe the connection.
			noop = &pctx.tlsConn.noopConn
			pctx.tlsConn.state = *r.TLS
			conn = &pctx.tlsConn
		}
		noop.reset(remoteAddr, localAddr)

		// Init2 mirrors fasthttp's RequestCtx.Init, but with a no-op
		// connection instead of fasthttp's fakeAddrer, whose Write panics.
		// Interim responses (e.g. SendEarlyHints' 103) are then silently
		// discarded instead of panicking; the final response still reaches
		// the client through the ResponseWriter copy-back below. Init2 only
		// touches connection metadata and buffer-retention flags, so the
		// request is built directly into fctx.Request afterwards — the same
		// order fasthttp's Init uses, minus its full request copy.
		fctx.Init2(conn, disabledLogger, true)
		req := &fctx.Request
		req.Header.SetMethod(r.Method)
		// net/http's server knows no GETOnly; as Fiber's own server does, refuse the method and leave the body unread.
		methodRefused := app.Server().GetOnly && !req.Header.IsGet() && !req.Header.IsHead()

		// Convert net/http -> fasthttp request with size limit
		bodyLength := int64(-1) // of the body once it was read
		if r.Body != nil && !methodRefused {
			if r.ContentLength > maxBodySize {
				http.Error(w, utils.StatusMessage(fiber.StatusRequestEntityTooLarge), fiber.StatusRequestEntityTooLarge)
				return
			}

			var n int64
			// http.NoBody never yields any bytes, so skip the copy machinery
			// entirely for the (very common) bodyless request.
			if r.Body != http.NoBody {
				limit := maxBodySize
				if limit < math.MaxInt64 {
					limit++
				}
				var err error
				if r.ContentLength > 0 {
					// A body that declares its length is read straight into a buffer of that length.
					n, err = readDeclared(req, r.Body, pctx.probe[:], r.ContentLength, limit)
				} else {
					// The LimitedReader lives in the pooled ctx and the copy
					// buffer comes from the shared pool: io.Copy would otherwise
					// allocate a fresh 32 KiB buffer on every single request.
					pctx.lr.R = r.Body
					pctx.lr.N = limit
					n, err = copyBody(req.BodyWriter(), &pctx.lr)
					pctx.lr.R = nil // don't keep the request body alive in the pool
				}
				if err != nil {
					http.Error(w, utils.StatusMessage(fiber.StatusInternalServerError), fiber.StatusInternalServerError)
					return
				}

				if n > maxBodySize {
					http.Error(w, utils.StatusMessage(fiber.StatusRequestEntityTooLarge), fiber.StatusRequestEntityTooLarge)
					return
				}
			}

			bodyLength = n
		}
		// net/http reads no fragment in a request line, where fasthttp would end the path or the query.
		req.SetRequestURI(strings.ReplaceAll(target, "#", "%23"))
		req.SetHost(r.Host)
		req.Header.SetHost(r.Host)
		// Propagate the real protocol version so protocol-dependent behavior
		// (e.g. skipping interim 1xx responses for non-HTTP/1.1 requests,
		// RFC 9110 Section 15.2) sees the truth instead of fasthttp's
		// default HTTP/1.1. net/http reports "HTTP/2.0"/"HTTP/3.0", while
		// Fiber's Protocol() convention is "HTTP/2"/"HTTP/3" — key on
		// ProtoMajor so variant protocol strings normalize too, and fall
		// back to HTTP/1.1 for hand-built requests with an empty Proto.
		proto := r.Proto
		switch {
		case r.ProtoMajor == 2:
			proto = "HTTP/2"
		case r.ProtoMajor == 3:
			proto = "HTTP/3"
		case proto == "":
			proto = "HTTP/1.1"
		}
		req.Header.SetProtocol(proto)

		received := pctx.received[:0]
		if cap(received) > maxHeaderScratch {
			received = nil
		}
		var aliased []string
		for key, vals := range r.Header {
			if len(vals) == 0 {
				continue
			}
			// The host is r.Host, as for net/http: its HTTP/2 server leaves a "host" field here.
			if len(key) == len(fiber.HeaderHost) && utils.EqualFold(key, fiber.HeaderHost) {
				continue
			}
			// net/http keeps the Trailer field of a request that is not chunked. As the router does, refuse more than
			// MaxTrailers names and drop the field: no trailer section follows, and fasthttp would file the names as one.
			if len(key) == len(fiber.HeaderTrailer) && utils.EqualFold(key, fiber.HeaderTrailer) {
				if announcesTooMany(vals) {
					http.Error(w, utils.StatusMessage(fiber.StatusRequestHeaderFieldsTooLarge), fiber.StatusRequestHeaderFieldsTooLarge)
					return
				}
				continue
			}
			// fasthttp files a key that is not in canonical spelling under another spelling than the
			// map does, where a canonical key of the same name may sit: a hand-built map may hold both
			// "x-a" and "X-A", or "content-type" and "Content-Type". Set replaces what that key added,
			// so it goes after every Add, whatever the order of the map.
			if !fieldname.IsCanonical(key) {
				aliased = append(aliased, key)
				continue
			}
			// Add keeps the last Connection line alone, and a proxy behind the app has to remove what each of them
			// names (RFC 9110 Section 7.6.1).
			if len(vals) > 1 && key == fiber.HeaderConnection {
				vals = []string{strings.Join(vals, ", ")}
			}
			// A canonical name is new to the request, so Add appends it without Set's scan of the
			// stored lines. The names fasthttp derives or stores specially (Content-Type, User-Agent,
			// Cookie, ...) reach the same special handling through Add as through Set, and fasthttp's
			// Add keeps its own singleton semantics for them, which can only hold one value by design.
			// Repeated values of the other names survive instead of collapsing to the last value.
			for _, v := range vals {
				req.Header.Add(key, v)
			}
			// A single line as well: only this block tells it from one a handler adds.
			received = appendReceived(received, key, vals)
		}
		// Two non-canonical spellings of one name resolve alike whatever the order of the map.
		slices.Sort(aliased)
		for _, key := range aliased {
			vals := r.Header[key]
			req.Header.Set(key, vals[0])
			for _, v := range vals[1:] {
				req.Header.Add(key, v)
			}
			received = appendReceived(received, key, vals)
		}
		if bodyLength >= 0 {
			// After the fields of the request, which hold a Content-Length: that of the body net/http read, which a
			// handler in front may have replaced without it, as one that decompresses does.
			req.Header.SetContentLength(int(bodyLength))
		}
		pctx.received = received
		if len(received) > 0 {
			// A removed line moves the store's last one into its slot; c.IP() and the proxy read this order instead.
			fieldname.SetReceived(req, &pctx.received)
		}

		// c.Context() holds the values of the net/http request's context, as a context SetContext stored, but not its
		// cancellation: Fiber's handlers and middleware are written for a context that is not canceled while they run,
		// as c.Context() is not under Fiber's own server. timeout.New would take a client that left for a timeout of
		// its own and answer for it, and the storage calls of the limiter and the cache would fail.
		// Wrapped as well when it is an io.Closer: the pooled ctx closes such user values when it is reset. The context
		// of an adapted handler is wrapped without a call of its Done, which would make a channel for nothing.
		reqCtx := r.Context()
		if _, closer := reqCtx.(io.Closer); closer || requesthold.IsContext(reqCtx) || reqCtx.Done() != nil {
			reqCtx = context.WithoutCancel(reqCtx)
		}
		fctx.SetUserValue(requesthold.UserContextKey{}, reqCtx)

		switch {
		case methodRefused:
			// Handler prepares the app first: the error handler of a mounted app is looked up among those it collects.
			app.Handler()
			app.Server().ErrorHandler(fctx, fasthttp.ErrGetOnly)
		case len(h) > 0:
			// New fiber Ctx
			ctx := app.AcquireCtx(fctx)
			defer app.ReleaseCtx(ctx)

			// Execute fiber Ctx
			err := h[0](ctx)
			if err != nil {
				_ = app.ErrorHandler(ctx, err) //nolint:errcheck // not needed
			}
			// As the request handler does once the handlers returned: a 205 goes out without content, and a 412 or 416
			// that SendFile, the static or the etag middleware answered goes out without the freshness written to it
			// since, such as a Cache-Control the handler set once SendFile returned. A handler a timeout gave up on may
			// still write the response, which is not read then, not even its status. net/http frames a 2xx to CONNECT.
			if !ctx.IsAbandoned() && finish.Needed(fctx.Response.StatusCode(), false) {
				finish.Response(fctx, false)
			}
		default:
			// Execute fasthttp Ctx though app.Handler
			app.Handler()(fctx)
		}

		// Convert fasthttp Ctx -> net/http
		resp := &fctx.Response
		// c.Drop closed the connection, on which fasthttp's server then fails to write the response.
		abort := noop.dropped()
		if timeoutResp := fctx.LastTimeoutErrorResponse(); timeoutResp != nil {
			// The timed-out handler still owns fctx.Response; send what fasthttp would.
			resp = timeoutResp
		} else if fctx.Hijacked() {
			// The connection is net/http's and cannot be handed to the hijack handler, nor announced to the client.
			abort = true
		}
		if abort {
			// net/http ends the exchange without a response: it closes the connection or resets the HTTP/2 stream.
			_ = resp.CloseBodyStream() //nolint:errcheck // not needed
			panic(http.ErrAbortHandler)
		}
		bodyStream := resp.BodyStream()
		// A Content-Length the response stores is that of the body it was given first: the upstream's, when
		// compress encodes what the proxy read, or a handler's, when a later middleware rewrites the body.
		// fasthttp's server writes the length of the body it sends over it, where net/http takes the field at
		// its word: it writes none of a body longer than that and closes the connection on a shorter one. A
		// sender MUST NOT forward a Content-Length known to be incorrect (RFC 9110 Section 8.6), so a stored one
		// becomes the length of the body written below. As in fasthttp's writer, it stays where no body is sent by
		// rule: beside the empty body of a HEAD, and with a 1xx, 204 or 304, which SetContentLength leaves alone.
		// A stream declares its own, and a response that stores none is left to net/http, as before.
		if bodyStream == nil && len(resp.Header.PeekCanonical(contentLengthKey)) > 0 {
			if n := len(resp.Body()); n > 0 || r.Method != http.MethodHead {
				resp.Header.SetContentLength(n)
			}
		}
		copyResponseHeaders(w.Header(), &resp.Header)
		// A 204 has none either (RFC 9110 Section 8.6), which net/http sees to on HTTP/1.1 only.
		if resp.StatusCode() == fiber.StatusNoContent || (bodyStream == nil && trailersNeedChunks(r, resp)) {
			w.Header().Del("Content-Length")
		}
		// net/http closes the connection for a first Connection line that is "close" and nothing else, and a server
		// that sends the option has to close it (RFC 9112 Section 9.6).
		if conn := w.Header()[fiber.HeaderConnection]; len(conn) > 0 && conn[0] != "close" &&
			headerlist.ContainsFold(strings.Join(conn, ", "), "close") {
			w.Header()[fiber.HeaderConnection] = append([]string{"close"}, conn...)
		}
		w.WriteHeader(resp.StatusCode())

		if bodyStream != nil && r.Method == http.MethodHead {
			// net/http discards a HEAD body, so as fasthttp's server does, close the stream unread.
			_ = resp.CloseBodyStream() //nolint:errcheck // not needed
			return
		}
		if bodyStream == nil {
			_, _ = w.Write(resp.Body()) //nolint:errcheck // not needed
			copyResponseTrailers(w.Header(), &resp.Header)
			return
		}

		defer func() {
			_ = resp.CloseBodyStream() //nolint:errcheck // not needed
		}()

		// Stream resp.BodyStream() -> w in chunks, whether or not w can flush: resp.Body() would read
		// the stream to its end first, and a stream writer that stops on a failed write never would.
		bufPtr, ok := bufferPool.Get().(*[bufferSize]byte)
		if !ok {
			panic(fmt.Errorf("failed to type-assert to *[%d]byte", bufferSize))
		}
		defer bufferPool.Put(bufPtr)

		canFlush := true
		if resp.ImmediateHeaderFlush {
			// As Fiber's server does when a handler asks for it: the header goes out before the stream has its first
			// byte, which a stream that waits for what the client does with the header would never have.
			if flushErr := flush(w); errors.Is(flushErr, http.ErrNotSupported) {
				canFlush = false
			} else if flushErr != nil {
				return // the client is gone; closing the stream tells its writer
			}
		}
		buf := bufPtr[:]
		for {
			n, err := bodyStream.Read(buf)
			if n > 0 {
				if _, writeErr := w.Write(buf[:n]); writeErr != nil {
					break
				}
				if canFlush {
					if flushErr := flush(w); errors.Is(flushErr, http.ErrNotSupported) {
						canFlush = false
					} else if flushErr != nil {
						break // the client is gone; closing the stream tells its writer
					}
				}
			}

			if err != nil {
				if !errors.Is(err, io.EOF) {
					// The stream failed, and what was written is not all of the response. Fiber's server then closes
					// the connection without the end of the body; net/http would end the body as that of a whole
					// response, so the exchange is ended as its own reverse proxy ends one whose copy fails.
					panic(http.ErrAbortHandler)
				}
				// The stream ended whole, and what set a trailer field as it ended has: the fields follow the body.
				copyResponseTrailers(w.Header(), &resp.Header)
				break
			}
		}
	}
}
