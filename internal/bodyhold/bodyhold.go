// Package bodyhold keeps the buffer that a response body was in until the request ends, for a middleware that puts
// another body in its place. A handler may still hold what c.Response().Body() returned from the buffer, and must not
// see there what another request writes.
package bodyhold

import (
	"github.com/valyala/fasthttp"
)

// Release is fasthttp.ReleaseResponse for resp, which has the buffer now, once the request of ctx is reset, as fasthttp's
// server resets it when it ends. Until then resp is a user value of the request under key, the caller's own. One already
// there is left to the garbage collector.
func Release(ctx *fasthttp.RequestCtx, key any, resp *fasthttp.Response) {
	ctx.SetUserValue(key, (*held)(resp))
}

// held is a response that is released when fasthttp resets the request, which closes its user values.
type held fasthttp.Response

func (h *held) Close() error {
	fasthttp.ReleaseResponse((*fasthttp.Response)(h))
	return nil
}

// CtxCopyOmits leaves the response out of a copy of the request (see fiber.CopyCtx): it is the request's to release.
func (*held) CtxCopyOmits() bool { return true }
