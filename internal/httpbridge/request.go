package httpbridge

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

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

// HasTwoTypes reports whether r has Content-Type lines that differ, which HTTP/1.1 refuses on Fiber's own server: net/http
// reads the first of them, and fasthttp the last.
func HasTwoTypes(r *http.Request) bool {
	types := r.Header[fasthttp.HeaderContentType]
	return slices.ContainsFunc(types, func(other string) bool { return other != types[0] })
}

// ReadBody reads the body of r into the request, up to limit, and returns its length.
func (x *Exchange) ReadBody(r *http.Request, limit int64) (int64, error) {
	var n int64
	var err error
	if r.ContentLength > 0 {
		// A body that declares its length is read straight into a buffer of that length.
		n, err = readDeclared(&x.Ctx.Request, r.Body, x.probe[:], r.ContentLength, limit)
	} else {
		// The LimitedReader lives in the pooled ctx and the copy
		// buffer comes from the shared pool: io.Copy would otherwise
		// allocate a fresh 32 KiB buffer on every single request.
		x.lr.R = r.Body
		x.lr.N = limit
		n, err = copyBody(x.Ctx.Request.BodyWriter(), &x.lr)
		x.lr.R = nil // don't keep the request body alive in the pool
	}
	return n, err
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

// SetHeader fills in the request line, target included, and the header of r. bodyLength is that of the body once it was
// read, or -1. It reports false for a request that is to be refused with a 431.
func (x *Exchange) SetHeader(r *http.Request, target string, bodyLength int64) bool {
	req := &x.Ctx.Request
	if x.Ctx.IsTLS() {
		wiretarget.SetTLS(req)
	}
	// net/http reads no fragment in a request line, where fasthttp would end the path or the query.
	req.SetRequestURI(strings.ReplaceAll(target, "#", "%23"))
	req.Header.SetHost(r.Host) // first: without one, fasthttp takes the host out of a target with two slashes
	req.SetHost(r.Host)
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

	received := x.received[:0]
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
				return false
			}
			continue
		}
		// fasthttp files a key that is not in canonical spelling under another spelling than the
		// map does, where a canonical key of the same name may sit: a hand-built map may hold both
		// "x-a" and "X-A", or "content-type" and "Content-Type". Set replaces what that key added,
		// so it goes after every Add, whatever the order of the map.
		if !fieldname.IsCanonical(key) {
			if !utils.EqualFold(key, fasthttp.HeaderCookie) {
				aliased = append(aliased, key)
				continue
			}
			key = fasthttp.HeaderCookie // which Set would take apart as well
		}
		// Add keeps the last Connection line alone, and a proxy behind the app has to remove what each of them
		// names (RFC 9110 Section 7.6.1).
		if len(vals) > 1 && key == fasthttp.HeaderConnection {
			vals = []string{strings.Join(vals, ", ")}
		}
		if key == fasthttp.HeaderCookie {
			// fasthttp's parser stores a Cookie line as it is. Add would take it apart, which loses quotes, and every cookie
			// fasthttp does not read, such as one with JSON in it, for c.Get and for a proxy.
			req.Header.DisableSpecialHeader()
		} else if req.Header.NormalizingDisabled() {
			key = utilsstrings.ToLower(key) // as the client has sent it (RFC 9113 Section 8.2), but net/http has not kept it
		}
		// A canonical name is new to the request, so Add appends it without Set's scan of the
		// stored lines. The names fasthttp derives or stores specially (Content-Type, User-Agent,
		// ...) reach the same special handling through Add as through Set, and fasthttp's
		// Add keeps its own singleton semantics for them, which can only hold one value by design.
		// Repeated values of the other names survive instead of collapsing to the last value.
		for _, v := range vals {
			req.Header.Add(key, textproto.TrimString(v)) // as every HTTP/1.1 parser does, and net/http's for HTTP/2 does not
		}
		req.Header.EnableSpecialHeader()
		// A single line as well: only this block tells it from one a handler adds.
		received = appendReceived(received, key, vals)
	}
	if len(aliased) > 1 { // two non-canonical spellings of one name resolve alike whatever the order of the map
		slices.Sort(aliased)
	}
	for _, key := range aliased {
		vals := r.Header[key]
		req.Header.Set(key, vals[0])
		for _, v := range vals[1:] {
			req.Header.Add(key, v)
		}
		received = appendReceived(received, key, vals)
	}
	switch {
	case bodyLength < 0:
		// The stream of the body notes this as well, but a request refused over its body has none. For a CONNECT
		// over HTTP/2 that stream is the tunnel.
		if r.ContentLength < 0 && (r.Method != http.MethodConnect || r.ProtoMajor < 2) {
			req.Header.SetContentLength(-1)
		}
	case bodyLength == 0 && (r.Method == http.MethodGet || r.Method == http.MethodHead) && len(req.Header.PeekCanonical(contentLengthKey)) == 0:
		// As fasthttp's parser notes a length that a request without content does not declare. Setting it adds the field.
		req.Header.SetContentLength(-2)
		req.Header.Del(fasthttp.HeaderTransferEncoding)
	default:
		// After the fields of the request, which hold a Content-Length: that of the body net/http read, which a
		// handler in front may have replaced without it, as one that decompresses does.
		req.Header.SetContentLength(int(bodyLength))
	}
	x.received = received
	if len(received) > 0 {
		// A removed line moves the store's last one into its slot; c.IP() and the proxy read this order instead.
		fieldname.SetReceived(req, &x.received)
	}
	return true
}

// DropHeader takes the fields of r off the request again, for one that is refused because they are too large: over HTTP/1.1,
// the middleware sees none of them.
func (x *Exchange) DropHeader(r *http.Request, target string, bodyLength int64) {
	header := &x.Ctx.Request.Header
	isRaw := header.NormalizingDisabled()
	header.Reset()
	if isRaw {
		header.DisableNormalizing()
	}
	header.SetMethod(r.Method)
	r.Header = nil
	x.SetHeader(r, target, bodyLength)
}

// SetContext has c.Context() hold the values of the context of r.
func (x *Exchange) SetContext(r *http.Request) {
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
	x.Ctx.SetUserValue(requesthold.UserContextKey{}, reqCtx)
}
