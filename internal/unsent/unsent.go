// Package unsent marks a request whose connection was closed without a response,
// so middleware that stores or counts responses can tell. It also marks a request whose
// connection was closed after the response, for middleware that would write another one.
package unsent

import (
	"github.com/valyala/fasthttp"
)

type key struct{}

type hijackKey struct{}

type endedKey struct{}

// Mark flags ctx as a request that is sent no response.
func Mark(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(key{}, true)
}

// MarkHijack flags ctx as one a hijack sends no response on, whatever the handler passes to HijackSetNoResponse.
func MarkHijack(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(hijackKey{}, true)
}

// MarkEnded flags ctx as a request whose response is written to a connection that is closed after it, as End does.
func MarkEnded(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(endedKey{}, true)
}

// Ended reports whether MarkEnded flagged ctx.
func Ended(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(endedKey{}) != nil
}

// Marked reports whether Mark flagged ctx, as Drop does: the connection is closed without any response.
func Marked(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(key{}) != nil
}

// Is reports whether ctx may be sent no response: Mark flagged it, or the connection was hijacked, as the
// adaptor also does for an aborted net/http handler. fasthttp sends the response before a hijack handler
// unless HijackSetNoResponse(true) was set, and what the hijack handler writes is not in it, so every hijack counts.
func Is(ctx *fasthttp.RequestCtx) bool {
	return ctx.Hijacked() || ctx.UserValue(key{}) != nil
}

// NoFinal reports whether ctx, answered with status, gets no final response: Mark flagged it, or it was hijacked
// with HijackSetNoResponse(true) or after MarkHijack, after a 1xx such as an upgrade, or after a 2xx to CONNECT.
func NoFinal(ctx *fasthttp.RequestCtx, status int) bool {
	if ctx.Hijacked() && (ctx.HijackNoResponse() || ctx.UserValue(hijackKey{}) != nil || status < fasthttp.StatusOK ||
		(status < fasthttp.StatusMultipleChoices && ctx.IsConnect())) {
		return true
	}
	return ctx.UserValue(key{}) != nil
}
