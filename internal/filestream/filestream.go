// Package filestream tells the response body stream that the file server of Ctx.SendFile or the static
// middleware set from one that a handler or a net/http handler set.
//
// fasthttp marks both alike as a body stream. Code that sets one of its own, such as the callback of
// SendStreamWriter, can run once the handlers returned with whatever they handed it; a file the server
// opened from the OS file system holds nothing of the request.
package filestream

import (
	"io"

	"github.com/valyala/fasthttp"
)

type (
	// key is the user value under which Serve records the stream the file server set.
	key struct{}
	// watchKey is the user value that asks Serve to record it.
	watchKey struct{}
	// writerKey marks a request that started a stream writer.
	writerKey struct{}
)

// StartWriter records that ctx started a stream writer. fasthttp runs it on its own goroutine until it
// returns, whatever body later replaces its stream.
func StartWriter(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(writerKey{}, struct{}{})
}

// WriterStarted reports whether StartWriter was called on ctx.
func WriterStarted(ctx *fasthttp.RequestCtx) bool {
	return ctx.UserValue(writerKey{}) != nil
}

// served holds that stream. It is no io.Closer: fasthttp closes such user values when it resets the
// request, and the response closes the stream already.
type served struct {
	stream io.Reader
}

// Watch asks Serve to record the streams it sets on ctx. Without it Serve records nothing and costs the
// request no allocation.
func Watch(ctx *fasthttp.RequestCtx) {
	ctx.SetUserValue(watchKey{}, struct{}{})
}

// Serve runs the file server handler on ctx and, once Watch was called, records the body stream it set.
//
// Callers run a handler that reads a caller's fs.FS directly: that file system runs code of the caller
// while the response is written. Nothing is recorded either when a stream other than a recorded one was
// on the response before: fasthttp already started the writer callback of SendStreamWriter, and
// replacing its stream does not stop it.
func Serve(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler) {
	if ctx.UserValue(watchKey{}) == nil {
		handler(ctx)
		return
	}
	fresh := ctx.Response.BodyStream() == nil || Marked(ctx)
	handler(ctx)
	switch stream := ctx.Response.BodyStream(); {
	case !fresh:
		// fasthttp pools its file readers: the next file can come in the reader recorded before.
		ctx.RemoveUserValue(key{})
	case stream != nil:
		ctx.SetUserValue(key{}, served{stream: stream})
	}
}

// Marked reports whether the response on ctx is streamed from a file the file server opened, as Serve
// recorded it. A stream that replaced that one, or wraps it, is not.
func Marked(ctx *fasthttp.RequestCtx) bool {
	stream := ctx.Response.BodyStream()
	if stream == nil {
		return false
	}
	// Only fasthttp's file readers are recorded, all pointers, so this compares without a panic.
	s, ok := ctx.UserValue(key{}).(served)
	return ok && s.stream == stream
}
