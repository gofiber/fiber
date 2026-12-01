// Package filestream tells the response body stream that the file server of Ctx.SendFile or the static
// middleware set from one that a handler or a net/http handler set.
//
// fasthttp marks both alike as a body stream. Code that sets one of its own, such as the callback of
// SendStreamWriter, can run once the handlers returned with whatever they handed it; a file the server
// opened holds nothing of the request.
package filestream

import (
	"io"
	"reflect"

	"github.com/valyala/fasthttp"
)

// key is the user value under which Serve records the stream the file server set.
type key struct{}

// served holds that stream. It is no io.Closer: fasthttp closes such user values when it resets the
// request, and the response closes the stream already.
type served struct {
	stream io.Reader
}

// Serve runs the file server handler on ctx and records the body stream it set, if it set one.
//
// A stream already on the response when the file is missing, or when the server only redirects, is left
// in place by the server and is not recorded: a handler set it. Neither is a stream of a type that cannot
// be compared, which the file server never sets, so that comparing it can never panic.
func Serve(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler) {
	before := ctx.Response.BodyStream()
	handler(ctx)
	stream := ctx.Response.BodyStream()
	if stream == nil || !reflect.TypeOf(stream).Comparable() || stream == before {
		return
	}
	ctx.SetUserValue(key{}, served{stream: stream})
}

// Marked reports whether the response on ctx is streamed from a file the file server opened, as Serve
// recorded it. A stream that replaced that one, or wraps it, is not.
func Marked(ctx *fasthttp.RequestCtx) bool {
	stream := ctx.Response.BodyStream()
	if stream == nil {
		return false
	}
	// The recorded stream is of a comparable type, so this compares without a panic.
	s, ok := ctx.UserValue(key{}).(served)
	return ok && s.stream == stream
}
