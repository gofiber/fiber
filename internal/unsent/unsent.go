// Package unsent marks a request whose connection was closed without a response,
// so middleware that stores or counts responses can tell.
package unsent

import (
	"github.com/valyala/fasthttp"
)

type key struct{}

// Mark flags ctx as a request that is sent no response.
func Mark(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(key{}, true)
}

// Is reports whether ctx is sent no final response: Mark flagged it, or the connection was hijacked with
// HijackSetNoResponse(true), as the adaptor does for an aborted net/http handler, or after a 1xx such as an upgrade.
func Is(ctx *fasthttp.RequestCtx) bool {
	if ctx.Hijacked() && (ctx.HijackNoResponse() || ctx.Response.StatusCode() < fasthttp.StatusOK) {
		return true
	}
	return ctx.UserValue(key{}) != nil
}
