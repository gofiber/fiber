package proxy

import (
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/bodyhold"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/requesthold"
)

// upstreamResponse returns the response the client fills with the upstream's: res, the client's own, or one
// of the proxy's when the body is read as a stream, by a client that streams or into a response whose
// StreamBody is set. Such a body ends with the upstream's trailer section, which fasthttp parses into the
// header of the response it streams into once the body has been read, after sanitizeUpstreamResponse ran:
// read from a response of the proxy's own, the body leaves the section there, see adoptUpstreamResponse.
//
// A handler may still hold the body res has by now. It keeps the buffer of that one: the client would give it to another
// request at once where it takes a second buffer for the upstream's, as for a body that declares no length.
func upstreamResponse(streams bool, res *fasthttp.Response) *fasthttp.Response { //nolint:revive // flag-parameter: streams is the client's setting
	if holdsFields(&res.Header) {
		fieldname.DetachResponse(&res.Header) // the same goes for the header values a handler read
	}
	if !streams && !res.StreamBody {
		if !res.IsBodyStream() && len(res.Body()) > 0 {
			res.SwapBody(nil)
		}
		return res
	}
	upstream := fasthttp.AcquireResponse()
	// The options the server set on res go along, as the client keeps them across its own reset:
	// whether a default Content-Type is added, which has no getter to carry alone.
	res.Header.CopyTo(&upstream.Header)
	upstream.StreamBody, upstream.StreamBodyIf, upstream.SkipBody = res.StreamBody, res.StreamBodyIf, res.SkipBody
	return upstream
}

// defaultContentType is what a header without a Content-Type of its own reports, in bytes that no response overwrites.
var defaultContentType = new(fasthttp.ResponseHeader).ContentType()

// holdsFields reports whether h has a value in its own buffers that a handler can have read.
func holdsFields(h *fasthttp.ResponseHeader) bool {
	for _, value := range h.All() {
		if len(value) == 0 || &value[0] != &defaultContentType[0] {
			return true
		}
	}
	return false
}

// streamPastLimit has upstream stream a body that is not known to fit limit, whatever its StreamBodyIf says. A
// client of the caller's buffers a body within its own bound only, if it has one, while adoptUpstreamResponse
// holds a body that is streamed to limit. Zero is no limit.
func streamPastLimit(upstream *fasthttp.Response, limit int) {
	choose := upstream.StreamBodyIf
	if choose == nil || limit <= 0 {
		return
	}
	upstream.StreamBodyIf = func(header *fasthttp.ResponseHeader) bool {
		size := header.ContentLength()
		return choose(header) || size < 0 || size > limit
	}
}

// adoptUpstreamResponse readies upstream, the response the client filled with err as the outcome, as the response of
// ctx, the client's: sanitized and, when upstream is the proxy's own, its header section copied over and its body read
// from it through an upstreamBody, which releases it once the body has been sent, or moved over without a copy
// when the client buffered the body after all. On an error the response of ctx is emptied and upstream, if the
// proxy's own, released.
// connect says that the request answered is a CONNECT, whose 2xx sanitizeUpstreamResponse refuses.
//
// A body the client streams is held to limit bytes when that is positive, which fasthttp does not do for one:
// it ignores a client's MaxResponseBodySize for a body it hands over as a stream. A length the response declares
// above it is refused before anything is sent, as a body read into memory would be, and a body that passes it
// without declaring one ends with fasthttp.ErrBodyTooLarge, which aborts the response.
//
// bound is the time the exchange had, unless zero, and such a body is held to it too: see upstreamBody.endAfter.
func adoptUpstreamResponse(ctx *fasthttp.RequestCtx, upstream *fasthttp.Response, err error, connect bool, policy SecurityPolicy, limit int, bound time.Duration, except ...string) error { //nolint:revive // argument-limit: the bounds and the method answered are as much the caller's as the policy
	res := &ctx.Response
	if err == nil {
		err = sanitizeUpstreamResponse(upstream, connect, policy, except...)
	} else {
		err = hideUpstreamFields(err)
	}
	if upstream == res {
		if err != nil {
			resetUpstreamResponse(res)
		}
		return err
	}
	if err == nil && limit > 0 && upstream.IsBodyStream() && upstream.Header.ContentLength() > limit {
		err = fasthttp.ErrBodyTooLarge
	}
	if err != nil {
		fasthttp.ReleaseResponse(upstream)
		// fasthttp empties a response it fills before sending, so res ends up empty on an error either way.
		resetUpstreamResponse(res)
		return err
	}
	upstream.Header.CopyTo(&res.Header)
	if !upstream.IsBodyStream() {
		// Buffered: a response without a body, as a HEAD's or a 204, one that StreamBodyIf refused to stream, or
		// any by a client that does not stream.
		res.SkipBody = upstream.SkipBody
		moveBody(res, upstream)
		bodyhold.Keep(ctx, movedKey{}, (*moved)(upstream))
		return nil
	}
	body := &upstreamBody{Reader: upstream.BodyStream(), upstream: upstream, limit: int64(limit)}
	body.endAfter(bound)
	length := upstream.Header.ContentLength()
	if length < 0 || !requesthold.GoesOn(ctx) { // no middleware stores a stream without a length
		body.endWithClient(ctx)
	}
	res.SetBodyStream(body, length)
	return nil
}

// unreadableFieldsMarker opens the text of fasthttp's errors for a header or trailer section, which quotes the section.
// fasthttp has no sentinel for them, and only its own host clients have a setting that leaves the quote out.
const unreadableFieldsMarker = "error when reading response "

// unreadableFieldsError is such an error without the fields of the upstream in its text.
type unreadableFieldsError struct {
	cause error
}

func (e unreadableFieldsError) Error() string {
	const text = "proxy: cannot read the header fields of the upstream response"
	if _, ok := errors.AsType[*fasthttp.ErrSmallBuffer](e.cause); ok {
		return text + ": small read buffer, increase ReadBufferSize"
	}
	return text
}

func (e unreadableFieldsError) Unwrap() error { return e.cause }

// hideUpstreamFields keeps the fields of a response that was not relayed out of the text of err, which the default error
// handler answers with.
func hideUpstreamFields(err error) error {
	if strings.Contains(err.Error(), unreadableFieldsMarker) {
		return unreadableFieldsError{cause: err}
	}
	return err
}

// resetUpstreamResponse empties a failed upstream response, whose fields were neither stripped nor seen by
// ModifyResponse, keeping the app's choices of no default Content-Type and of what to stream, for a further exchange.
func resetUpstreamResponse(res *fasthttp.Response) {
	// The option has no getter: without a Content-Type, one is reported only where the default is added.
	res.Header.SetContentTypeBytes(nil)
	noDefaultContentType := len(res.Header.ContentType()) == 0
	streamBody, streamBodyIf := res.StreamBody, res.StreamBodyIf
	res.Reset()
	res.StreamBody, res.StreamBodyIf = streamBody, streamBodyIf
	res.Header.SetNoDefaultContentType(noDefaultContentType)
}

type (
	movedKey struct{}
	moved    fasthttp.Response // one that moveBody gave the buffer of the client's
)

// GiveBack releases the response, see bodyhold.
func (m *moved) GiveBack() { fasthttp.ReleaseResponse((*fasthttp.Response)(m)) }

// moveBody gives res the buffered body of upstream without copying it: res takes upstream's buffer and
// upstream the one res had, which a handler may still hold, see bodyhold. A raw body, which a client of the
// caller's may have set in place of the buffer, SwapBody copies into the buffer first.
func moveBody(res, upstream *fasthttp.Response) {
	buffer := upstream.SwapBody(nil)
	res.ResetBody()
	upstream.SwapBody(res.SwapBody(buffer))
}

// upstreamBody is the body of a streamed upstream response, read from the response the client streams into
// and released with it once it has been sent, which closes the stream and so releases its connection. It
// delivers at most limit bytes when that is positive, and then fails with fasthttp.ErrBodyTooLarge instead of
// the byte past it. The failure of a read, that one or the upstream's own, is kept: see failureStands.
type upstreamBody struct {
	io.Reader
	upstream *fasthttp.Response
	timer    *time.Timer   // see endAfter
	closed   chan struct{} // see endWithClient
	err      error         // the failure of a read, a body past its limit included, which the reads after it return too
	limit    int64
	read     int64
	mu       sync.Mutex  // held by a Read: an HTTP client that sends the body on reads it on a goroutine of its own
	timedOut atomic.Bool // timer went off
	released atomic.Bool // see Close
}

// endAfter closes the connection to the upstream when bound, the time the exchange had, has passed again and the body
// has still not been sent. Without it a client that stops reading holds the connection for as long as it likes: the
// deadline fasthttp's client gave the exchange is on that connection, and nothing reads there while the write to the
// client waits. It has passed before bound does here, for the last hop of DoRedirects too, so a body that still moves
// ended with it already.
func (b *upstreamBody) endAfter(bound time.Duration) {
	// What fasthttp's client streams can be closed at any time, also while it is read.
	if stream, ok := b.Reader.(fasthttp.ReadCloserWithError); ok && bound > 0 {
		b.timer = time.AfterFunc(bound, func() {
			b.timedOut.Store(true)
			_ = stream.CloseWithError(fasthttp.ErrTimeout) //nolint:errcheck // always nil
		})
	}
}

// endWithClient closes the connection to the upstream once the client of ctx has left over HTTP/2, where the request counts
// until then for those that the client can run at once, and an event stream can be quiet for long. Over HTTP/1.x, net/http's
// server takes a client that has closed its own side of the connection for one that has left, though it may still read.
func (b *upstreamBody) endWithClient(ctx *fasthttp.RequestCtx) {
	left := requesthold.ClientLeft(ctx)
	if stream, ok := b.Reader.(fasthttp.ReadCloserWithError); ok && requesthold.IsShared(ctx) {
		b.closed = make(chan struct{})
		go func() {
			select {
			case <-left:
				_ = stream.CloseWithError(io.ErrClosedPipe) //nolint:errcheck // always nil
			case <-b.closed:
			}
		}()
	}
}

func (b *upstreamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil && b.released.Load() {
		b.err = io.ErrClosedPipe // the stream may read from a buffer that is another response's by now
	}
	if b.err != nil {
		return 0, b.err
	}
	// When p holds more than is left, one byte past it is asked for, to tell a body that ends at the
	// limit from one that goes on. Written as room < len(p), which cannot overflow, for a limit near
	// the largest int.
	if room := b.limit - b.read; b.limit > 0 && room < int64(len(p)) {
		p = p[:room+1]
	}
	n, err := b.Reader.Read(p)
	b.read += int64(n)
	if b.limit > 0 && b.read > b.limit {
		b.err = fasthttp.ErrBodyTooLarge
		return n - 1, b.err
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, io.ErrClosedPipe) && b.timedOut.Load() {
			err = fasthttp.ErrTimeout
		}
		err = hideAddresses(hideUpstreamFields(err)) // the trailer section is read with the end of the body
		// Kept with or without a limit: fasthttp's Body hands the caller the error's text, not the error.
		b.err = err
	}
	return n, err // fasthttp expects the reader's own io.EOF
}

// Close releases the upstream's response, once: an HTTP client that sends the body on closes it too, besides fasthttp,
// and a response released twice would serve two requests at a time.
func (b *upstreamBody) Close() error {
	if b.released.Swap(true) {
		return nil
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	if b.closed != nil {
		close(b.closed)
	}
	switch b.Reader.(type) {
	case fasthttp.ReadCloserWithError, io.Closer:
		_ = b.upstream.CloseBodyStream() //nolint:errcheck // ends a Read that waits for the upstream, which holds mu
	default: // a stream of a caller's transport that cannot be closed while it is read
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fasthttp.ReleaseResponse(b.upstream)
	return nil
}

// failureStands reports whether res still carries the failure of a read of b instead of a response the caller
// set after it: the stream itself, which would end the response early once it started, or what fasthttp's Body
// leaves in its place, the error's text as the body, which would go out as the upstream's response. A stream or a body set since is the caller's own and
// stays, as when one reads the stream and sends a fallback for the failure it was handed. A body that is
// exactly the error's text cannot be told from what Body left, so it counts as the failure: a caller that
// wants a status of its own returns an error.
func (b *upstreamBody) failureStands(res *fasthttp.Response) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		return false
	}
	if res.IsBodyStream() {
		return res.BodyStream() == io.Reader(b)
	}
	return string(res.Body()) == b.err.Error()
}
