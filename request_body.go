package fiber

import (
	"mime/multipart"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/memconn"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
)

const (
	// bodyLimitField is the header field that carries the body limit a HeaderReceived callback of the application sets
	// for a request from limitBody to readBody, since fasthttp has no other place for it. limitBody removes one the
	// client sent, and the app never sees it.
	bodyLimitField = "Fiber-Body-Limit"

	// expectContinue is the Expect value that has the server ask its ExpectHandler before it reads a body.
	expectContinue = "100-continue"
)

// hookRequestBody has the server hand over each request body as a stream, which readBody reads into memory before the
// app gets the request. The server's own read reserves the length a client declares, up to BodyLimit, before any of it
// has arrived; readBody takes memory for what has. The rest stays as the server does it: a body over the limit is
// refused before it is read, also one the client asks about with Expect, and the ExpectHandler, ContinueHandler and
// ErrorHandler of the application are kept.
//
// Like hookHeaderReceived, it wraps what is set right before the server serves and leaves its own hooks alone. A server
// that streams already does so for the app, by Config.StreamRequestBody or its own setting. The caller holds app.mutex.
func (app *App) hookRequestBody() {
	server := app.server
	if server == nil || (server.StreamRequestBody && !app.readsBody) {
		return
	}
	if !app.readsBody {
		app.readsBody = true
		server.StreamRequestBody = true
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
			app.takeBodyLimit(&fctx.Request.Header)
			user(fctx, err)
		}
		server.ErrorHandler = app.errorHook
	}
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

// takeBodyLimit is bodyLimit, and removes the field that holds what limitBody has noted.
func (app *App) takeBodyLimit(header *fasthttp.RequestHeader) int {
	limit := app.bodyLimit(header)
	if app.limitsBody {
		header.Del(bodyLimitField)
	}
	return limit
}

// expectBody answers for a request whose client waits for a 100 Continue before it sends the body, and for one whose
// body limitBody has found over the limit. user is the ExpectHandler of the application, or nil.
func (app *App) expectBody(fctx *fasthttp.RequestCtx, user func(*fasthttp.RequestCtx) int) int {
	header := &fctx.Request.Header
	limit := app.takeBodyLimit(header)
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
	if app.limitsBody {
		header.Set(bodyLimitField, utils.FormatInt(int64(limit))) // for readBody
	}
	return StatusContinue
}

// readBody reads the body of a request into memory and reports whether the app gets the request: one whose body cannot
// be read is answered here.
func (app *App) readBody(fctx *fasthttp.RequestCtx) bool {
	limit := app.takeBodyLimit(&fctx.Request.Header)
	if fctx.Request.IsBodyStream() {
		if err := sizedstream.Receive(&fctx.Request, limit); err != nil {
			app.refuseBody(fctx, err)
			return false
		}
	}
	return true
}

// refuseBody answers a request whose body is not read as the server answers one it cannot read: with its error handler,
// and with the last response of the connection, on which the rest of the body may still arrive.
func (app *App) refuseBody(fctx *fasthttp.RequestCtx, err error) {
	handle := app.server.ErrorHandler
	if handle == nil { // taken off by the application
		handle = app.serverErrorHandler
	}
	handle(fctx, err)
	fctx.SetConnectionClose()

	conn := fctx.Conn()
	if tlsConn, ok := conn.(*memconn.TLSConn); ok {
		conn = tlsConn.Conn
	}
	if test, ok := conn.(*testConn); ok {
		test.refuse(err)
	}
}
