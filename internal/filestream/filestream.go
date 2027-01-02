// Package filestream tells the response body stream that the file server of Ctx.SendFile or the static
// middleware set from one that a handler or a net/http handler set.
//
// fasthttp marks both alike as a body stream. Code that sets one of its own, such as the callback of
// SendStreamWriter, can run once the handlers returned with whatever they handed it; a file the server
// opened from the OS file system holds nothing of the request.
//
// It also puts the header fields set ahead of that file server back on its 304, see NotModified.
package filestream

import (
	"io"

	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/wiretarget"
)

// bodyFields are the fields the file server writes with the body it sends, the coding among them when it sends
// the file compressed, and the chunked framing an earlier stream leaves. Found on a response whose body it took away
// to answer 304, they described another body.
var bodyFields = []string{
	fasthttp.HeaderContentLength, fasthttp.HeaderTransferEncoding, fasthttp.HeaderContentRange,
	fasthttp.HeaderContentEncoding, fasthttp.HeaderLastModified,
}

// NotModified puts ahead, the response header as it stood before the file server ran, back on the 304 Not Modified
// that server answered resp with. It reports whether that answer carried the Vary of a compressed file, the one
// field of the file server's own there, which the caller adds to the Vary that is put back.
//
// fasthttp resets the response for a 304, and with it every field set ahead of the file server. A 304 has to say
// what the 200 would (RFC 9110 §15.4.5), and a cache replaces the fields it stored with the ones a 304 carries
// (RFC 9111 §3.2): without a guard's "private, no-store" there, a MaxAge would tell the cache that it may hand out
// the file it holds without asking again.
//
// The length or framing, the range, the coding and the date of a body that was on the response before, as after
// an earlier SendFile, are not put back with the rest. The file server writes those itself with the body it sends,
// and a 304 may name no other length and no other date than the 200 would (RFC 9110 §8.6, §8.8.2), nor have a
// cache label the body it holds with another coding (RFC 9111 §3.2).
func NotModified(resp *fasthttp.Response, ahead *fasthttp.ResponseHeader) bool {
	// Newer fasthttp keeps a Vary set ahead on the 304 (valyala/fasthttp#2617), so look for the file server's token.
	compressed := headerlist.ContainsFold(utils.UnsafeString(resp.Header.Peek(fasthttp.HeaderVary)), fasthttp.HeaderAcceptEncoding)
	ahead.CopyTo(&resp.Header)
	resp.SetStatusCode(fasthttp.StatusNotModified)
	DropBodyFields(&resp.Header)
	return compressed
}

// DropBodyFields removes from h the fields that describe a body the response no longer has, the ones the file
// server writes with the body it sends. They are there when a body was on the response before the file server
// ran, as after an earlier SendFile, and the header set ahead was put back in place of the file server's answer.
func DropBodyFields(h *fasthttp.ResponseHeader) {
	if describesBody(h) {
		fieldname.DelSet(h, bodyFields)
	}
}

// describesBody reports whether h holds one of bodyFields. DelSet allocates even when it finds none, and a 304
// rarely has any: the file server's own has none, so they come only from what was set ahead.
func describesBody(h *fasthttp.ResponseHeader) bool {
	if fieldname.HasTrailers(h) {
		return true // DelSet looks there too
	}
	for k := range h.All() {
		if fieldname.ContainsFold(bodyFields, utils.UnsafeString(k)) {
			return true
		}
	}
	return false
}

type (
	// key is the user value under which Serve records the stream the file server set.
	key struct{}
	// watchKey is the user value that asks Serve to record it.
	watchKey struct{}
	// writerKey marks a request that started a stream writer.
	writerKey struct{}
)

// CombineKeeps makes middleware/combine leave the mark on the request when it undoes the changes of a handler that
// refused it, since the writer that the handler started still runs.
func (writerKey) CombineKeeps() {}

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
	isOS   bool // of the OS file system, and not of a caller's fs.FS
}

// Watch asks Serve to record the streams it sets on ctx. Without it Serve records nothing and costs the
// request no allocation.
func Watch(ctx *fasthttp.RequestCtx) {
	wiretarget.SetBeforeAnswer(ctx, watchKey{}, struct{}{})
}

// Serve runs the file server handler on ctx and, once Watch was called, records the body stream it set.
// Nothing is recorded when a stream other than a recorded one was on the response before: fasthttp already
// started the writer callback of SendStreamWriter, and replacing its stream does not stop it.
//
// isOS tells that handler reads the OS file system. A caller's fs.FS runs code of the caller while the
// response is written.
func Serve(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, isOS bool) { //nolint:revive // flag-parameter: what handler reads
	if ctx.UserValue(watchKey{}) == nil {
		handler(ctx)
		return
	}
	fresh := ctx.Response.BodyStream() == nil || Marked(ctx)
	handler(ctx)
	switch stream := ctx.Response.BodyStream(); {
	case !fresh:
		// fasthttp pools its file readers: the next file can come in the reader recorded before.
		wiretarget.SetBeforeAnswer(ctx, key{}, nil)
	case stream != nil:
		wiretarget.SetBeforeAnswer(ctx, key{}, served{stream: stream, isOS: isOS})
	}
}

// Marked reports whether the response on ctx is streamed from a file the file server opened from the OS file
// system, as Serve recorded it. A stream that replaced that one, or wraps it, is not.
func Marked(ctx *fasthttp.RequestCtx) bool {
	s := recorded(ctx)
	return s.stream != nil && s.isOS
}

// IsFile is Marked for a file of a caller's fs.FS as well.
func IsFile(ctx *fasthttp.RequestCtx) bool { return recorded(ctx).stream != nil }

// recorded returns what Serve has recorded of the stream that is on the response of ctx, if anything.
func recorded(ctx *fasthttp.RequestCtx) served {
	// Only fasthttp's file readers and those of compressed copies are recorded, all pointers, so this compares
	// without a panic.
	if s, ok := ctx.UserValue(key{}).(served); ok && s.stream == ctx.Response.BodyStream() {
		return s
	}
	return served{}
}
