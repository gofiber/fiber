// Package unsent marks a request whose connection was closed without a response,
// so middleware that stores or counts responses can tell.
package unsent

import (
	"github.com/valyala/fasthttp"
)

type key struct{}

type hijackKey struct{}

// Mark flags ctx as a request that is sent no response.
func Mark(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(key{}, true)
}

// MarkHijack flags ctx as one a hijack sends no response on, whatever the handler passes to HijackSetNoResponse.
func MarkHijack(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(hijackKey{}, true)
}

// Is reports whether ctx may be sent no response: Mark flagged it, or the connection was hijacked, as the
// adaptor also does for an aborted net/http handler. fasthttp sends the response before a hijack handler
// unless HijackSetNoResponse(true) was set, and what the hijack handler writes is not in it, so every hijack counts.
func Is(ctx *fasthttp.RequestCtx) bool {
	return ctx.Hijacked() || ctx.UserValue(key{}) != nil
}

// None reports whether no response is sent because Mark flagged the request
// or because a hijack was configured to skip writing the response.
func None(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(key{}) != nil ||
		ctx.Hijacked() && (ctx.HijackNoResponse() || ctx.UserValue(hijackKey{}) != nil)
}

// NoFinal reports whether ctx, answered with status, gets no final response: Mark flagged it, or it was hijacked
// with HijackSetNoResponse(true) or after MarkHijack, after a 1xx such as an upgrade, or after a 2xx to CONNECT.
func NoFinal(ctx *fasthttp.RequestCtx, status int) bool {
	return None(ctx) || ctx.Hijacked() && (status < fasthttp.StatusOK ||
		(status < fasthttp.StatusMultipleChoices && ctx.IsConnect()))
}
