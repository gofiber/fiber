package fiber

import (
	"errors"
	"io"
	"mime/multipart"
	"net"
	"os"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/httpbridge"
	"github.com/gofiber/fiber/v3/internal/memconn"
	"github.com/gofiber/fiber/v3/internal/requesthold"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
)

const (
	// bodyLimitField is the header field that carries the body limit a HeaderReceived callback of the application sets
	// for a request from limitBody to expectBody or readBody, since fasthttp has no other place for it. limitBody removes
	// one the client sent, and the app never sees it.
	bodyLimitField = "Fiber-Body-Limit"

	// expectContinue is the Expect value that has the server ask its ExpectHandler before it reads a body.
	expectContinue = "100-continue"

	// refusedBodyTime and refusedBodyIdle bound how long the server reads on after it has refused a body: in all, and
	// while nothing arrives. nginx has the same defaults for it, lingering_time and lingering_timeout.
	refusedBodyTime = 30 * time.Second
	refusedBodyIdle = 5 * time.Second

	// streamedBodyHead is how much of a streamed body fasthttp reads before it calls the handler, or BodyLimit if that
	// is less. It reads nothing of a chunked body.
	streamedBodyHead = 8 << 10
)

// bodyLimitKey is the user value that carries the limit on from expectBody, whose callbacks would see the field.
type bodyLimitKey struct{}

// refusedBodyKey is the user value that holds the refusedBody of a request.
type refusedBodyKey struct{}

// refusedBody reads on after a body over the limit was refused, or a handler has left some of a streamed one, as the
// client usually still sends it. Closing the connection at once would reset it, and most clients then report the reset
// and not the answer (RFC 9112 Section 9.6).
type refusedBody struct {
	fctx     *fasthttp.RequestCtx
	upload   io.Reader       // the body, if a handler got it
	stop     <-chan struct{} // closed when the server shuts down, which waits for the connection
	limit    time.Duration
	streamed bool // the handler streams its answer, which may read upload on another goroutine
}

// hookRequestBody has the server hand over each request body as a stream, which readBody reads into memory before the
// app gets the request. The server's own read reserves the length a client declares, up to BodyLimit, before any of it
// has arrived; readBody takes memory for what has. The rest stays as the server does it: a body over the limit is
// refused before it is read, also one the client asks about with Expect, and the ExpectHandler, ContinueHandler and
// ErrorHandler of the application are kept.
//
// Like hookHeaderReceived, it wraps what is set right before the server serves and leaves its own hooks alone. A server
// that streams already does so for the app, by Config.StreamRequestBody or its own setting: see hookStreamedBody. The
// caller holds app.mutex.
func (app *App) hookRequestBody() {
	server := app.server
	if server == nil {
		return
	}
	if server.StreamRequestBody && !app.readsBody {
		app.hookStreamedBody()
		return
	}
	if !app.readsBody {
		app.readsBody = true
		server.StreamRequestBody = true
		app.bodyHook = nil // that of hookStreamedBody, if the server streamed for the app at an earlier start
	}
	if !sameFunc(server.Handler, app.bodyHook) {
		handler := server.Handler
		app.bodyHook = func(fctx *fasthttp.RequestCtx) {
			if app.readBody(fctx) {
				handler(fctx)
			}
		}
		server.Handler = app.bodyHook
	}
	if !sameFunc(server.ExpectHandler, app.expectHook) {
		user := server.ExpectHandler
		app.expectHook = func(fctx *fasthttp.RequestCtx) int { return app.expectBody(fctx, user) }
		server.ExpectHandler = app.expectHook
	}
	if user := server.ErrorHandler; user != nil && !sameFunc(user, app.errorHook) {
		app.errorHook = func(fctx *fasthttp.RequestCtx, err error) {
			app.takeBodyLimit(fctx)
			user(fctx, err)
		}
		server.ErrorHandler = app.errorHook
	}
}

// hookStreamedBody has the server read on after a handler that has left some of a streamed body unread. fasthttp reads
// the rest itself if that is no more than 256 KiB, and closes the connection otherwise.
func (app *App) hookStreamedBody() {
	handler := app.server.Handler
	if sameFunc(handler, app.bodyHook) {
		return
	}
	app.bodyHook = func(fctx *fasthttp.RequestCtx) {
		upload, size := uploadOf(&fctx.Request)
		handler(fctx)
		if _, ok := fctx.Conn().(*httpbridge.StreamConn); ok {
			return // other requests share the connection, see refuseBody
		}
		if size >= 0 && size <= min(streamedBodyHead, app.server.MaxRequestBodySize) {
			return // nothing is left on the connection
		}
		// fasthttp answers a request that timed out on another RequestCtx, and hands over a hijacked connection.
		if fctx.LastTimeoutErrorResponse() == nil && !fctx.Hijacked() && uploadLeft(fctx, upload, size) {
			app.refuseRest(fctx, upload)
		}
	}
	app.server.Handler = app.bodyHook
}

// limitBody prepares a request whose header has arrived for readBody. config is what the HeaderReceived callback of the
// application has set for it, of which the server applies the body limit only to a body it reads itself.
func (app *App) limitBody(header *fasthttp.RequestHeader, config *fasthttp.RequestConfig) {
	if app.limitsBody {
		header.Del(bodyLimitField)
		if config.MaxRequestBodySize > 0 {
			header.Set(bodyLimitField, utils.FormatInt(int64(config.MaxRequestBodySize)))
		}
	}
	size := header.ContentLength()
	if size <= 0 {
		return // no body, or a chunked one
	}
	tooLarge := size > app.bodyLimit(header)
	if tooLarge && header.IsHTTP11() && !utils.EqualFold(utils.UnsafeString(header.Peek(HeaderExpect)), expectContinue) {
		header.Set(HeaderExpect, expectContinue) // so that expectBody can refuse it before any of it has arrived
	}
	if tooLarge || !readsForm(header) {
		// The server leaves a body over the limit on the stream, but for the first byte.
		config.MaxRequestBodySize = 1
	}
}

// readsForm reports whether the body that header announces is a form the server can parse as it arrives, which it does
// also when it streams. It would read one whose boundary it could not write again as it reads any other body.
func readsForm(header *fasthttp.RequestHeader) bool {
	boundary := header.MultipartFormBoundary()
	return len(boundary) > 0 && new(multipart.Writer).SetBoundary(utils.UnsafeString(boundary)) == nil
}

// bodyLimit returns the body limit of the request that header belongs to.
func (app *App) bodyLimit(header *fasthttp.RequestHeader) int {
	if app.limitsBody {
		if limit, err := utils.ParseInt(utils.UnsafeString(header.Peek(bodyLimitField))); err == nil {
			return int(limit)
		}
	}
	if limit := app.server.MaxRequestBodySize; limit > 0 {
		return limit
	}
	return fasthttp.DefaultMaxRequestBodySize
}

// takeBodyLimit returns the body limit of a request, and removes what limitBody and expectBody have noted of it.
func (app *App) takeBodyLimit(fctx *fasthttp.RequestCtx) int {
	limit := app.bodyLimit(&fctx.Request.Header)
	if app.limitsBody {
		fctx.Request.Header.Del(bodyLimitField)
		if noted, ok := fctx.UserValue(bodyLimitKey{}).(int); ok {
			fctx.RemoveUserValue(bodyLimitKey{})
			return noted
		}
	}
	return limit
}

// expectBody answers for a request whose client waits for a 100 Continue before it sends the body, and for one whose
// body limitBody has found over the limit. user is the ExpectHandler of the application, or nil.
func (app *App) expectBody(fctx *fasthttp.RequestCtx, user func(*fasthttp.RequestCtx) int) int {
	header := &fctx.Request.Header
	limit := app.takeBodyLimit(fctx)
	if app.limitsBody {
		fctx.SetUserValue(bodyLimitKey{}, limit) // for readBody, and for the hook of an earlier start that user calls
	}
	if !hasHeaderField(header.RawHeaders(), HeaderExpect) {
		header.Del(HeaderExpect) // limitBody set it
	} else if user != nil {
		if status := user(fctx); status != StatusContinue {
			return status
		}
	} else if accepts := app.server.ContinueHandler; accepts != nil && !accepts(header) {
		return StatusExpectationFailed
	}
	if header.ContentLength() > limit {
		app.refuseBody(fctx, fasthttp.ErrBodyTooLarge)
		return fctx.Response.StatusCode()
	}
	return StatusContinue
}

// readBody reads the body of a request into memory and reports whether the app gets the request: one whose body cannot
// be read is answered here.
func (app *App) readBody(fctx *fasthttp.RequestCtx) bool {
	limit := app.takeBodyLimit(fctx)
	if fctx.Request.IsBodyStream() {
		if err := sizedstream.Receive(&fctx.Request, limit); err != nil {
			app.refuseBody(fctx, err)
			return false
		}
	}
	return true
}

// refuse has the error handler of the server answer a request that the app does not get.
func (app *App) refuse(fctx *fasthttp.RequestCtx, err error) {
	handle := app.server.ErrorHandler
	if handle == nil { // taken off by the application
		handle = app.serverErrorHandler
	}
	handle(fctx, err)
}

// refuseBody answers a request whose body is not read as the server answers one it cannot read: with its error handler,
// and with the last response of the connection, on which the rest of the body may still arrive.
func (app *App) refuseBody(fctx *fasthttp.RequestCtx, err error) {
	app.refuse(fctx, err)

	conn := fctx.Conn()
	if _, ok := conn.(*httpbridge.StreamConn); ok {
		return // net/http stops the upload, and the connection goes on with other requests
	}
	fctx.SetConnectionClose()
	if tlsConn, ok := conn.(*memconn.TLSConn); ok {
		conn = tlsConn.Conn
	}
	if test, ok := conn.(*testConn); ok {
		test.refuse(err)
	} else if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		app.refuseRest(fctx, nil)
	}
}

// refuseRest has what is left of a body dropped once the answer was sent. upload is the body if a handler got it.
func (app *App) refuseRest(fctx *fasthttp.RequestCtx, upload io.Reader) {
	body := &refusedBody{fctx: fctx, upload: upload, stop: requesthold.ShutdownOf(fctx, app), limit: refusedBodyTime}
	body.streamed = upload != nil && fctx.Response.IsBodyStream()
	if timeout := app.server.ReadTimeout; timeout > 0 {
		body.limit = min(body.limit, timeout)
	}
	fctx.SetUserValue(refusedBodyKey{}, body)
}

// Close closes the server's side of the connection, if it can, then drops what arrives until the client closes its own.
// fasthttp calls it when it resets the request, after the answer was sent and before it closes the connection. If that
// stays open, nothing is left to drop: fasthttp has read the rest itself, and taken the body off the request.
func (b *refusedBody) Close() error {
	conn, last := b.fctx.Conn(), b.fctx.Response.ConnectionClose()
	// A streamed answer that says "Connection: close" may have read all of the body, or say it too late for fasthttp.
	if last && b.streamed || !last && !b.fctx.Request.IsBodyStream() {
		return nil
	}
	start := time.Now() // CloseWrite counts too: over TLS, it waits up to five seconds for a client that does not read
	var err error
	var wait time.Duration
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		err = half.CloseWrite()
	} else if _, ok := conn.LocalAddr().(*net.TCPAddr); !ok || !last {
		// Likely in memory, where nothing is reset. TCP in a wrapper, as with MaxConnsPerIP, goes on, but only after an
		// answer with "Connection: close". Without one, the client would send its next request on this connection.
		return nil
	} else {
		wait = min(b.limit, refusedBodyIdle/10) // the client may wait for the end of the connection, as this side does
	}
	conn = underlyingConn(conn) // no need to decrypt what is dropped
	if last && b.upload != nil && conn.SetReadDeadline(start.Add(wait)) == nil {
		// Nothing is left to drop at the end of the body, which only upload knows. The handler may have read all of it,
		// or the rest may be here already. uploadLeft does not ask that, as the read can wait for the client.
		if _, readErr := io.Copy(io.Discard, b.upload); readErr == nil {
			return err
		}
	}
	dropRest(conn, b.limit-time.Since(start), refusedBodyIdle, b.stop)
	return err
}

// dropRest reads conn to its end and drops what it reads, for limit at most and for idle without data. It reads in
// steps, to end soon after stop is closed.
func dropRest(conn net.Conn, limit, idle time.Duration, stop <-chan struct{}) {
	last := time.Now()
	for end := last.Add(limit); ; {
		select {
		case <-stop:
			return
		default:
		}
		now := time.Now()
		wait := min(idle/10, end.Sub(now))
		if wait <= 0 || now.Sub(last) >= idle || conn.SetReadDeadline(now.Add(wait)) != nil {
			return
		}
		n, err := io.Copy(io.Discard, conn)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return // the client has closed the connection
		}
		if n > 0 {
			last = time.Now()
		}
	}
}
