// Package finish takes the step that ends a request once nothing writes its response anymore: a 205 goes out without
// content, and the refusal of one request that Fiber or its middleware answered, such as a 412 or a 403, goes out without
// the freshness of the page it stands for. A 2xx that answers a CONNECT request goes out without content and its framing.
//
// The request handler takes it once the handlers returned, and Ctx.End before it writes the response itself. The
// adaptor's FiberHandler, which runs a handler without the request handler, takes it as the request handler does.
package finish

import (
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/freshness"
)

// Needed reports whether Response has anything to do for a response of status. connect says that the client sent a
// CONNECT request. It is small enough to inline, so that nearly every request makes no call.
func Needed(status int, connect bool) bool {
	return (connect && isSuccess(status)) || status == fasthttp.StatusResetContent || status >= fasthttp.StatusBadRequest
}

// Response leaves the response on ctx as it is to go out, once nothing writes it anymore: a 205 without content, and
// a refusal that freshness.Mark was called for without its freshness, see freshness.Finish. A 2xx to CONNECT has neither content nor framing: what follows its header
// section belongs to the tunnel, and a server MUST NOT send Content-Length or Transfer-Encoding in it (RFC 9110
// Section 9.3.6). Unless a handler hijacked the connection to serve that tunnel, it is closed: nothing sent on it is a
// request, and a client that waits for content sees its end.
func Response(ctx *fasthttp.RequestCtx, connect bool) {
	switch status := ctx.Response.StatusCode(); {
	case connect && isSuccess(status):
		dropContent(&ctx.Response)
		ctx.Response.SkipBody = true // or fasthttp writes Content-Length: 0
		if !ctx.Hijacked() {
			ctx.Response.SetConnectionClose()
		}
	case status == fasthttp.StatusResetContent:
		dropContent(&ctx.Response)
	case refuses(status):
		freshness.Finish(ctx)
	default:
	}
}

// refuses reports whether status is one that freshness.Mark is called for. No cache stores any of them without explicit
// freshness, which one such as 404 could be kept for longer without.
func refuses(status int) bool {
	switch status {
	case fasthttp.StatusBadRequest, fasthttp.StatusUnauthorized, fasthttp.StatusForbidden, fasthttp.StatusProxyAuthRequired,
		fasthttp.StatusPreconditionFailed, fasthttp.StatusRequestedRangeNotSatisfiable,
		fasthttp.StatusTooManyRequests, fasthttp.StatusRequestHeaderFieldsTooLarge,
		fasthttp.StatusServiceUnavailable:
		return true
	default:
		return false
	}
}

func isSuccess(status int) bool { return status >= 200 && status < 300 }

// dropContent leaves a 205 without content, which a server MUST NOT generate for it (RFC 9110 Section 15.3.6).
// fasthttp leaves the content off a 1xx, 204 or 304 as it writes them, and writes that of a 205. The Content-Length
// or chunked framing of the content dropped goes with it, as SendStatus drops it: the response then goes out with
// Content-Length: 0, the framing that a 205, unlike those, still needs (RFC 9112 Section 6.3), and the answer to HEAD
// announces no length the GET would not send (RFC 9110 Section 8.6). A stream is closed unread.
func dropContent(resp *fasthttp.Response) {
	resp.ResetBody()
	resp.Header.Del(fasthttp.HeaderContentLength)
	resp.Header.Del(fasthttp.HeaderTransferEncoding)
}
