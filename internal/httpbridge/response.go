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
// White space around a value is left out. net/http leaves it out itself on HTTP/1.1, but not over HTTP/2, where a client
// may take the response for malformed (RFC 9113 Section 8.2.1).
func copyResponseHeaders(dst http.Header, src *fasthttp.ResponseHeader) {
	if len(dst[fasthttp.HeaderContentType]) > 0 {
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

	off := 0
	for k, v := range src.All() {
		v = textproto.TrimBytes(v)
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
		fasthttp.HeaderAccessControlAllowCredentials, fasthttp.HeaderAccessControlAllowOrigin,
		fasthttp.HeaderAccessControlMaxAge, fasthttp.HeaderAge, fasthttp.HeaderContentDisposition, fasthttp.HeaderContentLength,
		fasthttp.HeaderContentLocation, fasthttp.HeaderContentRange, fasthttp.HeaderContentType, fasthttp.HeaderDate,
		fasthttp.HeaderExpires, fasthttp.HeaderLastModified, fasthttp.HeaderLocation, fasthttp.HeaderRetryAfter,
		fasthttp.HeaderServer, fasthttp.HeaderStrictTransportSecurity:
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

// contentLengthKey is the name a stored Content-Length is read under, spelled as fasthttp files it, so that the read
// on every response skips normalizing it; shared and never written.
var contentLengthKey = []byte(fasthttp.HeaderContentLength)

// Answer writes the response of the ctx to w. It panics with http.ErrAbortHandler to end the exchange without one.
func (x *Exchange) Answer(w http.ResponseWriter, r *http.Request) {
	if x.stream != nil {
		x.stream.sending.Lock()
		defer x.stream.sending.Unlock()
		if !x.stream.begin(true) { // End has sent it
			if x.stream.isAborted {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
	// Convert fasthttp Ctx -> net/http
	fctx := &x.Ctx
	resp := &fctx.Response
	// c.Drop closed the connection, on which fasthttp's server then fails to write the response.
	abort := x.used.dropped()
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
	send(w, r, resp, x.stream)
}

// send writes resp to w. stream is that of a request over HTTP/2 which a server of the app itself has read, or nil.
func send(w http.ResponseWriter, r *http.Request, resp *fasthttp.Response, stream *StreamConn) {
	if stream != nil {
		if stream.server.Name != "" {
			w.Header().Set(fasthttp.HeaderServer, stream.server.Name) // unless resp has one
		}
		if stream.server.NoDefaultDate {
			w.Header()[fasthttp.HeaderDate] = nil // unless resp has one
		}
	}
	bodyStream := resp.BodyStream()
	// A Content-Length the response stores is that of the body it was given first: the upstream's, when
	// compress encodes what the proxy read, or a handler's, when a later middleware rewrites the body.
	// fasthttp's server writes the length of the body it sends over it, where net/http takes the field at
	// its word: it writes none of a body longer than that and closes the connection on a shorter one. A
	// sender MUST NOT forward a Content-Length known to be incorrect (RFC 9110 Section 8.6), so a stored one
	// becomes the length of the body written below. As in fasthttp's writer, it stays where no body is sent by
	// rule: beside the empty body of a HEAD, and with a 1xx, 204 or 304, which SetContentLength leaves alone.
	// A stream declares its own, and a response that stores none is left to net/http, as before, unless the server is
	// the app's own, which sends the length of every body it holds.
	if bodyStream == nil && (stream != nil || len(resp.Header.PeekCanonical(contentLengthKey)) > 0) {
		if n := len(resp.Body()); n > 0 || r.Method != http.MethodHead {
			resp.Header.SetContentLength(n)
		}
	}
	if stream != nil && resp.Header.ContentLength() == 0 {
		resp.Header.SetNoDefaultContentType(true) // fasthttp's server sends the default with a body only
	}
	copyResponseHeaders(w.Header(), &resp.Header)
	if stream != nil {
		// A client takes a response with a field about the connection for malformed (RFC 9113 Section 8.2.2). For
		// "Connection: close" net/http would end the connection, and with it what else the client sends on it. That
		// holds during a shutdown, too: net/http tells the client once the server stops.
		for _, name := range []string{fasthttp.HeaderConnection, fasthttp.HeaderKeepAlive, fasthttp.HeaderProxyConnection, fasthttp.HeaderUpgrade} {
			delete(w.Header(), name)
		}
	}
	status := resp.StatusCode()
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
	w.WriteHeader(status)

	if bodyStream != nil && (r.Method == http.MethodHead ||
		status < http.StatusOK || status == http.StatusNoContent || status == http.StatusNotModified) {
		// net/http discards such a body, so as fasthttp's server does, close the stream unread.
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
		stream.writes(false)
		n, err := bodyStream.Read(buf)
		stream.writes(true)
		if stream != nil && stream.dropped() {
			panic(http.ErrAbortHandler) // c.Drop closed the connection, to which fasthttp's server could write no more
		}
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
