// Package finish takes the step that ends a request once nothing writes its response anymore: a 205 goes out without
// content, and a 412 or a 416 that Ctx.SendFile, the static middleware or the etag middleware answered goes out without
// the freshness written to it since.
//
// The request handler takes it once the handlers returned, and Ctx.End before it writes the response itself. The
// adaptor's FiberHandler, which runs a handler without the request handler, takes it as the request handler does.
package finish

import (
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/freshness"
)

// Needed reports whether Response has anything to do for a response of status. It is small enough to inline, so that
// a request whose response has none of these statuses, nearly every one, makes no call.
func Needed(status int) bool {
	return status == fasthttp.StatusResetContent || status == fasthttp.StatusPreconditionFailed ||
		status == fasthttp.StatusRequestedRangeNotSatisfiable
}

// Response leaves the response on ctx as it is to go out, once nothing writes it anymore: a 205 without content, and
// a 412 or a 416 that Ctx.SendFile, the static middleware or the etag middleware answered without the freshness
// written to it since, see freshness.Finish.
func Response(ctx *fasthttp.RequestCtx) {
	switch ctx.Response.StatusCode() {
	case fasthttp.StatusResetContent:
		dropResetContent(&ctx.Response)
	case fasthttp.StatusPreconditionFailed, fasthttp.StatusRequestedRangeNotSatisfiable:
		freshness.Finish(ctx)
	default:
	}
}

// dropResetContent leaves a 205 without content, which a server MUST NOT generate for it (RFC 9110 Section 15.3.6).
// fasthttp leaves the content off a 1xx, 204 or 304 as it writes them, and writes that of a 205. The Content-Length
// or chunked framing of the content dropped goes with it, as SendStatus drops it: the response then goes out with
// Content-Length: 0, the framing that a 205, unlike those, still needs (RFC 9112 Section 6.3), and the answer to HEAD
// announces no length the GET would not send (RFC 9110 Section 8.6). A stream is closed unread.
func dropResetContent(resp *fasthttp.Response) {
	resp.ResetBody()
	resp.Header.Del(fasthttp.HeaderContentLength)
	resp.Header.Del(fasthttp.HeaderTransferEncoding)
}
