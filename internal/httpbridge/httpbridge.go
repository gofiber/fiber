// Package httpbridge serves a net/http request with Fiber: it builds the fasthttp.RequestCtx Fiber runs on out of the
// *http.Request, runs it and writes the response back to the http.ResponseWriter. package fiber serves an App through
// it, and middleware/adaptor its FiberHandler, FiberHandlerFunc and FiberApp.
package httpbridge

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
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/unsent"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// App is what Serve reads of a *fiber.App.
type App interface {
	// Handler prepares the app and returns its request handler.
	Handler() fasthttp.RequestHandler
	// Server returns the server the app answers requests with.
	Server() *fasthttp.Server
}

// Runner runs a request in place of the app's request handler.
type Runner interface {
	// Run runs the request on fctx and returns what Release is handed once the response was written back.
	Run(fctx *fasthttp.RequestCtx) (state any)
	// Release ends what Run started, once the response was written back.
	Release(state any)
}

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
// It carries the context of the net/http request as well, which RequestContext
// reads.
type noopConn struct {
	remoteAddr net.Addr
	localAddr  net.Addr        // the address net/http's server took the connection on, nil when it names none
	ctx        context.Context //nolint:containedctx // the net/http request's, for RequestContext
	closed     atomic.Bool
	answered   atomic.Bool
}

func (c *noopConn) reset(ctx context.Context, remoteAddr, localAddr net.Addr) {
	c.remoteAddr = remoteAddr
	c.localAddr = localAddr
	c.ctx = ctx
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
	received []byte
	uri      fasthttp.URI
	fctx     fasthttp.RequestCtx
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
	p.fctx.Request.Reset()
	p.fctx.Response.Reset()
	// After the values, which may still read the context as they are closed.
	p.conn.ctx, p.conn.remoteAddr, p.conn.localAddr = nil, nil, nil
	p.tlsConn.ctx, p.tlsConn.remoteAddr, p.tlsConn.localAddr = nil, nil, nil
	p.tlsConn.state = tls.ConnectionState{}
}

// resetAfterHandler resets p for a request whose net/http handler outlived the response: the hold is the first value
// of the request, and its Close waits for the handler before any other value is closed and before anything of the
// request is given up. It runs on a goroutine of its own, where the panic of a value's Close would end the process
// and not the one exchange net/http's server ends for a panic in Serve, so it is logged with its stack and goes no
// further.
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

const (
	bufferSize = 32 * 1024

	// maxHeaderScratch bounds the header staging buffers that are returned to
	// the pool.
	maxHeaderScratch = 16 * 1024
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
func copyResponseHeaders(dst http.Header, src *fasthttp.ResponseHeader) {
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

		if existing, found := dst[key]; found {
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
	// ErrRemoteAddrEmpty is resolveRemoteAddr's error for an empty address.
	ErrRemoteAddrEmpty = errors.New("remote address cannot be empty")
	// ErrRemoteAddrTooLong is resolveRemoteAddr's error for an address too long to be a host name.
	ErrRemoteAddrTooLong = errors.New("remote address too long")
)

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

// RequestContext returns the values of the context of the net/http request Serve built ctx of, but not its
// cancellation, and nil for a ctx Serve did not build. Fiber's handlers and middleware are written for a context that
// is not canceled while they run, as c.Context() is not under Fiber's own server: timeout.New would take a client that
// left for a timeout of its own and answer for it, and the storage calls of the limiter and the cache would fail.
func RequestContext(ctx *fasthttp.RequestCtx) context.Context {
	var reqCtx context.Context
	switch conn := ctx.Conn().(type) {
	case *noopConn:
		reqCtx = conn.ctx
	case *tlsNoopConn:
		reqCtx = conn.ctx
	}
	if reqCtx != nil && reqCtx.Done() != nil {
		return context.WithoutCancel(reqCtx)
	}
	return reqCtx
}

// rootTarget is the target a host is parsed with; shared and never written.
var rootTarget = []byte{'/'}

// contentLengthKey is the name a stored Content-Length is read under, spelled as fasthttp files it, so that the read
// on every response skips normalizing it; shared and never written.
var contentLengthKey = []byte(fasthttp.HeaderContentLength)

// Serve answers r on w as Fiber's own server answers a request: it builds a fasthttp.RequestCtx of r, runs it and
// writes the response back. run runs the request, and returns what is left to do once the response was written back,
// if anything; nil runs the request through app, as its server would. maxBodySize is the app's BodyLimit.
func Serve(w http.ResponseWriter, r *http.Request, app App, maxBodySize int64, run Runner) {
	// New fasthttp Ctx from pool
	pctx := ctxPool.Get().(*pooledCtx) //nolint:forcetypeassert,errcheck // not needed
	fctx := &pctx.fctx
	// The connection is net/http's, so a hijack here sends no response, whatever flag the handler sets: middleware
	// must not store or count one.
	unsent.MarkHijack(fctx)
	defer func() {
		switch {
		case fctx.LastTimeoutErrorResponse() != nil || fctx.Hijacked():
			// As fasthttp's server does, a timed-out ctx is left to the handler that may still run on it. A hijack
			// stays on the ctx, which no Reset clears, so a hijacked ctx is not reused either.
		case requesthold.Pending(fctx):
			// A net/http handler flushed and outlived its response, as it does once the client has left. The reset
			// waits for it, which Fiber's server does on the goroutine of the connection; net/http's server ends the
			// exchange when this returns, so the reset is left to a goroutine. The ctx is not reused after it: what
			// the handler left running still reads the strings of its request, which are views of this ctx.
			go pctx.resetAfterHandler()
		default:
			pctx.reset()
			ctxPool.Put(pctx)
		}
	}()

	// Refused as fasthttp's server refuses them: a target without a path, and a host its URI parser rejects,
	// which the next SetRequestURI (the proxy middleware, c.SendFile) would read as the path "/".
	if hasOpaqueTarget(r) || (r.Host != "" && pctx.uri.Parse(utils.UnsafeBytes(r.Host), rootTarget) != nil) {
		http.Error(w, utils.StatusMessage(http.StatusBadRequest), http.StatusBadRequest)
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
	noop.reset(r.Context(), remoteAddr, localAddr)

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
			http.Error(w, utils.StatusMessage(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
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
				http.Error(w, utils.StatusMessage(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}

			if n > maxBodySize {
				http.Error(w, utils.StatusMessage(http.StatusRequestEntityTooLarge), http.StatusRequestEntityTooLarge)
				return
			}
		}

		bodyLength = n
	}
	// net/http reads no fragment in a request line, where fasthttp would end the path or the query.
	req.SetRequestURI(strings.ReplaceAll(routedRequestURI(r), "#", "%23"))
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
		if len(key) == len(fasthttp.HeaderHost) && utils.EqualFold(key, fasthttp.HeaderHost) {
			continue
		}
		// net/http keeps the Trailer field of a request that is not chunked. As the router does, refuse more than
		// MaxTrailers names and drop the field: no trailer section follows, and fasthttp would file the names as one.
		if len(key) == len(fasthttp.HeaderTrailer) && utils.EqualFold(key, fasthttp.HeaderTrailer) {
			if announcesTooMany(vals) {
				http.Error(w, utils.StatusMessage(http.StatusRequestHeaderFieldsTooLarge), http.StatusRequestHeaderFieldsTooLarge)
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

	switch {
	case methodRefused:
		// Handler prepares the app first: the error handler of a mounted app is looked up among those it collects.
		app.Handler()
		app.Server().ErrorHandler(fctx, fasthttp.ErrGetOnly)
	case run != nil:
		// What Run started is released once the response was written back.
		defer run.Release(run.Run(fctx))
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
	if bodyStream == nil && trailersNeedChunks(r, resp) {
		w.Header().Del("Content-Length")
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
				// The stream failed, and what was written is not all of the response. Fiber's server then closes the
				// connection without the end of the body; net/http would end the body as that of a whole response,
				// so the exchange is ended as its own reverse proxy ends one whose copy fails.
				panic(http.ErrAbortHandler)
			}
			// The stream ended whole, and what set a trailer field as it ended has: the fields follow the body.
			copyResponseTrailers(w.Header(), &resp.Header)
			break
		}
	}
}
