package httpbridge

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"strings"
	"sync"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/headerlist"
)

// headerScratchPool holds the staging buffers used to pack response header
// keys and values into a single string per response.
var headerScratchPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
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
//
// Over HTTP/2 the fields of src about the connection are left out: a client takes a response with one for malformed (RFC 9113
// Section 8.2.2), and for "Connection: close" net/http would end the connection, and with it what else the client sends on it.
// During a shutdown net/http tells the client itself.
//
// White space around a value is left out. net/http leaves it out itself on HTTP/1.1, but not over HTTP/2, where a client
// may take the response for malformed (RFC 9113 Section 8.2.1).
//
// The names are in canonical spelling, or on HTTP/1.1 as they were written if src does not normalize them. HTTP/2 has only
// one spelling, in lower case.
func copyResponseHeaders(dst http.Header, src *fasthttp.ResponseHeader, protoMajor int) {
	if len(dst[fasthttp.HeaderContentType]) > 0 {
		src.SetNoDefaultContentType(true) // the default is none the app chose, so the type set in front stays
	}

	bufPtr, ok := headerScratchPool.Get().(*[]byte)
	if !ok {
		panic(errors.New("failed to type-assert to *[]byte"))
	}

	buf := (*bufPtr)[:0]
	count := 0
	replaces := len(dst) > 0
	for k, v := range src.All() {
		if replaces {
			if key := textproto.CanonicalMIMEHeaderKey(utils.UnsafeString(k)); isSingleValue(key) {
				delete(dst, key)
			}
		}
		buf = append(buf, k...)
		buf = append(buf, textproto.TrimBytes(v)...)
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

	asWritten := protoMajor == 1 && src.NormalizingDisabled()
	off := 0
	for k, v := range src.All() {
		v = textproto.TrimBytes(v)
		// Defensive: both passes always see the same headers, but never
		// slice out of range if that assumption is ever broken.
		if off+len(k)+len(v) > len(packed) {
			dst.Add(string(k), string(v))
			continue
		}

		name := packed[off : off+len(k)]
		key := textproto.CanonicalMIMEHeaderKey(name)
		off += len(k)
		val := packed[off : off+len(v)]
		off += len(v)
		if protoMajor >= 2 && isAboutConnection(key) {
			continue
		}

		existing, found := dst[key]
		if asWritten && !found && key != fasthttp.HeaderDate { // net/http looks for that one, and adds it otherwise
			delete(dst, key)
			key = name
			existing, found = dst[key]
		}
		if found {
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

// isSingleValue reports whether the response field key, in canonical spelling, holds one value and is no list. It knows the
// standard ones and those that the core middlewares set.
func isSingleValue(key string) bool {
	switch key {
	case "Etag", "X-Dns-Prefetch-Control", "X-Xss-Protection", // as net/http spells them
		fasthttp.HeaderAccessControlAllowCredentials, fasthttp.HeaderAccessControlAllowOrigin, "Access-Control-Allow-Private-Network",
		fasthttp.HeaderAccessControlMaxAge, fasthttp.HeaderAge, fasthttp.HeaderContentDisposition, fasthttp.HeaderContentLength,
		fasthttp.HeaderContentLocation, fasthttp.HeaderContentRange, fasthttp.HeaderContentType, "Cross-Origin-Embedder-Policy",
		"Cross-Origin-Embedder-Policy-Report-Only", "Cross-Origin-Opener-Policy", "Cross-Origin-Opener-Policy-Report-Only",
		fasthttp.HeaderCrossOriginResourcePolicy, fasthttp.HeaderDate, "Deprecation", fasthttp.HeaderExpires, fasthttp.HeaderLastModified,
		fasthttp.HeaderLocation, "Origin-Agent-Cluster", fasthttp.HeaderRetryAfter, fasthttp.HeaderServer,
		fasthttp.HeaderStrictTransportSecurity, "Sunset", "X-Cache", fasthttp.HeaderXContentTypeOptions, fasthttp.HeaderXDownloadOptions,
		fasthttp.HeaderXFrameOptions, "X-Permitted-Cross-Domain-Policies", "X-Ratelimit-Limit", "X-Ratelimit-Remaining",
		"X-Ratelimit-Reset", "X-Request-Id", "X-Response-Time":
		return true
	default:
		return false
	}
}

// isAboutConnection reports whether the field key, in canonical spelling, is about the connection and not the response.
// net/http leaves out a Transfer-Encoding itself.
func isAboutConnection(key string) bool {
	switch key {
	case fasthttp.HeaderConnection, fasthttp.HeaderKeepAlive, fasthttp.HeaderProxyConnection, fasthttp.HeaderUpgrade:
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
			owned[i] = string(textproto.TrimBytes(v))
		}
		dst[http.TrailerPrefix+textproto.CanonicalMIMEHeaderKey(string(key))] = owned
	}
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

// contentLengthKey is the name a stored Content-Length is read under, spelled as fasthttp files it, so that the reads
// on every exchange skip normalizing it; shared and never written.
var contentLengthKey = []byte(fasthttp.HeaderContentLength)

// Answer sends the response of the ctx, unless End has. It panics with http.ErrAbortHandler to end the exchange without one.
func (x *Exchange) Answer() {
	// Convert fasthttp Ctx -> net/http
	c, fctx := x.conn, &x.Ctx
	resp, isHijacked := &fctx.Response, false
	if timeoutResp := fctx.LastTimeoutErrorResponse(); timeoutResp != nil {
		// The timed-out handler still owns fctx, which it may hijack only now, and its response; send what fasthttp would, and as
		// that does, a copy: a middleware behind the timeout, such as the logger, may be reading it.
		resp = new(fasthttp.Response)
		timeoutResp.CopyTo(resp)
	} else {
		isHijacked = fctx.Hijacked()
	}
	if !c.begin(true) {
		if c.hasEnded() {
			return
		}
		// c.Drop closed the connection, on which fasthttp's server then fails to write the response, or End has failed. A
		// handler that timed out may still be in End: this frees its write, and no other begins.
		_ = c.Close() //nolint:errcheck // it returns none
		abort(resp)
	}
	defer c.writing.Unlock()
	if isHijacked {
		// The connection is net/http's and cannot be handed to the hijack handler, nor announced to the client.
		abort(resp)
	}
	if resp.IsBodyStream() {
		defer func() {
			c.pause()                  // the close can wait for the handler
			defer c.writing.Lock()     // for the Unlock above, also if the close panics
			_ = resp.CloseBodyStream() //nolint:errcheck // not needed
		}()
	}
	drained, err := c.send(resp, nil)
	if err != nil {
		panic(cause(err))
	}
	c.drained = drained
}

// abort has net/http end the exchange without resp: it closes the connection or resets the HTTP/2 stream.
func abort(resp *fasthttp.Response) {
	_ = resp.CloseBodyStream() //nolint:errcheck // not needed
	panic(http.ErrAbortHandler)
}

// cause returns what a body stream that failed with err ends the exchange with. What was written is not all of the response:
// Fiber's server then closes the connection without the end of the body, where net/http would end the body as that of a whole
// response, but for the panic with which its own reverse proxy ends an exchange whose copy fails.
func cause(err error) any {
	// fasthttp compresses a stream on a goroutine of its own, and recovers a panic there. The server is to log it.
	if rec := (*fasthttp.ErrBodyStreamWritePanic)(nil); errors.As(err, &rec) {
		return rec
	}
	return http.ErrAbortHandler
}

// hasNoBody reports whether a response with status has no content by definition.
func hasNoBody(status int) bool {
	return status < http.StatusOK || status == http.StatusNoContent || status == http.StatusNotModified
}

// send writes resp as the server would. It reports false if resp has a body stream that it has not read to the end, and returns
// the error of one that failed before anything was sent. The caller has called begin, may have read the first part of the stream, and
// closes it.
func (c *answerConn) send(resp *fasthttp.Response, first *streamPart) (bool, error) {
	w, r, server, status := c.writer, c.request, c.server, resp.StatusCode()
	if status < http.StatusOK && (r.ProtoMajor >= 2 || r.Proto == "HTTP/1.0") { // which has none (RFC 9110 Section 15.2)
		abort(resp) // an interim status is none to end with: net/http would send it, and a 200 after it
	}
	if server.Name != "" {
		w.Header().Set(fasthttp.HeaderServer, server.Name) // unless resp has one
	}
	if server.NoDefaultDate && len(w.Header()[fasthttp.HeaderDate]) == 0 {
		w.Header()[fasthttp.HeaderDate] = nil // or net/http adds one, unless resp has one
	}
	bodyStream := resp.BodyStream()
	// A Content-Length the response stores is that of the body it was given first: the upstream's, when
	// compress encodes what the proxy read, or a handler's, when a later middleware rewrites the body.
	// fasthttp's server writes the length of the body it sends over it, where net/http takes the field at
	// its word: it writes none of a body longer than that and closes the connection on a shorter one. A
	// sender MUST NOT forward a Content-Length known to be incorrect (RFC 9110 Section 8.6), so a stored one
	// becomes the length of the body written below, and so does the -1 of a stream that this body has replaced. As in
	// fasthttp's writer, it stays where no body is sent by rule: beside the empty body of a HEAD, and with a 1xx, 204 or
	// 304, which SetContentLength leaves alone. A stream declares its own, and a response that stores none is left to
	// net/http, as before, unless the server is the app's own, which sends the length of every body it holds.
	if bodyStream == nil && (c.stream != nil || resp.Header.ContentLength() < 0 || len(resp.Header.PeekCanonical(contentLengthKey)) > 0) {
		if n := len(resp.Body()); n > 0 || r.Method != http.MethodHead {
			resp.Header.SetContentLength(n)
		}
	}
	isBodyless := hasNoBody(status)
	if isBodyless || (resp.Header.ContentLength() == 0 && (bodyStream != nil || len(resp.Body()) == 0)) {
		resp.Header.SetNoDefaultContentType(true) // fasthttp's server sends the default with a body only
	}
	copyResponseHeaders(w.Header(), &resp.Header, r.ProtoMajor)
	if len(w.Header()[fasthttp.HeaderContentType]) == 0 {
		w.Header()[fasthttp.HeaderContentType] = nil // or net/http makes one up from the body, "text/html" too
	}
	// A 204 has none either (RFC 9110 Section 8.6), which net/http sees to on HTTP/1.1 only.
	if status == fasthttp.StatusNoContent || (bodyStream == nil && trailersNeedChunks(r, resp)) {
		w.Header().Del("Content-Length")
	}
	// Nor has a 2xx to CONNECT (RFC 9110 Section 9.3.6). Without an entry, net/http's HTTP/2 server adds one.
	if r.Method == http.MethodConnect && r.ProtoMajor >= 2 && status >= 200 && status < 300 {
		w.Header()["Content-Length"] = nil
	}
	// net/http closes the connection for a first Connection line that is "close" and nothing else, and a server
	// that sends the option has to close it (RFC 9112 Section 9.6).
	if conn := w.Header()[fasthttp.HeaderConnection]; len(conn) > 0 && conn[0] != "close" &&
		headerlist.ContainsFold(strings.Join(conn, ", "), "close") {
		w.Header()[fasthttp.HeaderConnection] = append([]string{"close"}, conn...)
	}

	if bodyStream == nil {
		w.WriteHeader(status)
		_, _ = w.Write(resp.Body()) //nolint:errcheck // not needed
		if !isBodyless {
			copyResponseTrailers(w.Header(), &resp.Header)
		}
		return true, nil
	}
	if r.Method == http.MethodHead || isBodyless {
		w.WriteHeader(status)
		if resp.ImmediateHeaderFlush {
			_ = flush(w) //nolint:errcheck // the close can wait for the net/http handler that has flushed
		}
		return false, nil // net/http discards such a body, so as fasthttp's server does, close the stream unread
	}
	return c.sendStream(resp, first)
}

// streamPart is what was read last of a body stream.
type streamPart struct {
	body io.Reader
	err  error // io.EOF only at the end of a whole stream
	buf  *[bufferSize]byte
	n    int
	left int // of the length that the stream has declared, negative if it has not
}

func (p *streamPart) open(resp *fasthttp.Response) {
	buf, ok := bufferPool.Get().(*[bufferSize]byte)
	if !ok {
		panic(fmt.Errorf("failed to type-assert to *[%d]byte", bufferSize))
	}
	p.body, p.left, p.buf = resp.BodyStream(), resp.Header.ContentLength(), buf
}

func (p *streamPart) release() { bufferPool.Put(p.buf) }

func (p *streamPart) read() {
	p.n, p.err = p.body.Read(p.buf[:])
	if errors.Is(p.err, io.EOF) && p.n < p.left {
		p.err = io.ErrUnexpectedEOF // a client could take the part for the whole (RFC 9113 Section 8.1.1)
	}
}

// hasFailed reports whether the stream has failed without anything to send.
func (p *streamPart) hasFailed() bool { return p.n == 0 && p.err != nil && !errors.Is(p.err, io.EOF) }

// sendStream writes the status and the body stream of resp, whose header the writer has. The caller may have read the first part. It
// returns what send does.
func (c *answerConn) sendStream(resp *fasthttp.Response, p *streamPart) (bool, error) {
	w, canFlush, hasHeader := c.writer, true, resp.ImmediateHeaderFlush
	if hasHeader {
		// As Fiber's server does when a handler asks for it: the header goes out before the stream has its first
		// byte, which a stream that waits for what the client does with the header would never have.
		w.WriteHeader(resp.StatusCode())
		if flushErr := flush(w); errors.Is(flushErr, http.ErrNotSupported) {
			canFlush = false
		} else if flushErr != nil {
			return false, nil // the client is gone; closing the stream tells its writer
		}
	}
	// Stream resp.BodyStream() -> w in parts, whether or not w can flush: resp.Body() would read
	// the stream to its end first, and a stream writer that stops on a failed write never would.
	if p == nil {
		p = new(streamPart)
		p.open(resp)
		defer p.release()
		c.readPart(p)
	}
	for ; ; c.readPart(p) {
		if !hasHeader {
			if p.hasFailed() {
				return false, p.err
			}
			w.WriteHeader(resp.StatusCode())
			hasHeader = true
		}
		if p.n > 0 {
			chunk := p.buf[:p.n]
			if p.left >= 0 {
				chunk = p.buf[:min(p.n, p.left)] // the header has promised no more
				p.left -= len(chunk)
			}
			if _, writeErr := w.Write(chunk); writeErr != nil {
				return false, nil
			}
			if canFlush {
				if flushErr := flush(w); errors.Is(flushErr, http.ErrNotSupported) {
					canFlush = false
				} else if flushErr != nil {
					return false, nil // the client is gone; closing the stream tells its writer
				}
			}
			if len(chunk) < p.n {
				return false, nil
			}
		}

		if errors.Is(p.err, io.EOF) {
			// The stream ended whole, and what set a trailer field as it ended has: the fields follow the body.
			copyResponseTrailers(w.Header(), &resp.Header)
			return true, nil
		}
		if p.err != nil {
			panic(cause(p.err))
		}
	}
}
